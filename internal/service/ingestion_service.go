package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pgvector/pgvector-go"
	"go.uber.org/zap"

	"gexue/internal/embedding"
	"gexue/internal/model"
	"gexue/internal/pkg/document"
	"gexue/internal/pkg/mineru"
	"gexue/internal/repo"
)

// IngestionService 文档异步入库流水线：
// 上传 → task(pending) → [txt/md 直读 | pdf/docx/图走 MinerU] → 大模型拆题 → 组装 chunk + embedding → done
type IngestionService struct {
	repo      *repo.KnowledgeRepo
	emb       embedding.Embedder
	ossUpload func(objectKey, filePath string) (string, error) // 图片搬永久 OSS
	mineru    *mineru.Client
	llmBase   string // 结构化提取 LLM（OpenAI 兼容）
	llmKey    string
	llmModel  string
	logger    *zap.Logger
	maxChunk  int
	overlap   int
	qaEnabled bool // 入库质检开关（LLM 对照 + 抽样视觉复核）

	queue chan uint // task_id 队列（原型：内存队列）
}

// NewIngestionService 创建并启动入库 Worker。
// mineruCfg 为 nil 时走直读/OCR 兜底（无 MinerU）。qaEnabled 控制质检（额外 LLM 调用）。
func NewIngestionService(r *repo.KnowledgeRepo, e embedding.Embedder, maxChunk, overlap int, mineruCfg *mineru.Config, llmBase, llmKey, llmModel string, qaEnabled bool) *IngestionService {
	if maxChunk <= 0 {
		maxChunk = 500
	}
	if overlap <= 0 {
		overlap = 60
	}
	logger, _ := zap.NewProduction()
	s := &IngestionService{
		repo: r, emb: e, maxChunk: maxChunk, overlap: overlap, logger: logger,
		llmBase: llmBase, llmKey: llmKey, llmModel: llmModel, qaEnabled: qaEnabled,
		queue: make(chan uint, 100),
	}
	if mineruCfg != nil && mineruCfg.Token != "" {
		s.mineru = mineru.New(*mineruCfg)
	}
	go s.runWorker()
	go s.reconcileOnStartup() // 启动对账：重新入队上次中断的非终态任务（防孤儿 pending）
	return s
}

// reconcileOnStartup 服务重启后把 pending/parsing/extracting/embedding 任务重新入队处理。
// 流水线在最后一次性 SaveChunks，重跑重复落库风险低。
func (s *IngestionService) reconcileOnStartup() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ts, err := s.repo.ListNonTerminalIngestionTasks(ctx)
	if err != nil {
		s.logger.Warn("reconcile tasks failed", zap.Error(err))
		return
	}
	for _, t := range ts {
		s.logger.Info("re-enqueue interrupted task on startup", zap.Uint("task", t.ID), zap.String("file", t.FileName))
		s.queue <- t.ID
	}
}

// SetOSSUpload 注入图片搬 OSS 函数。
func (s *IngestionService) SetOSSUpload(fn func(objectKey, filePath string) (string, error)) {
	s.ossUpload = fn
}

// SubmitIngestion 提交入库任务（异步）：落盘 OSS → 建 task → 入队，立即返回 task_id。
// localPath 为 Worker 读取的本地临时文件。
func (s *IngestionService) SubmitIngestion(ctx context.Context, userID, kbID uint, fileName, ossURL, localPath string) (uint, error) {
	t := &model.IngestionTask{UserID: userID, KbID: kbID, FileName: fileName, OSSUrl: ossURL, Status: "pending"}
	if err := s.repo.CreateIngestionTask(ctx, t); err != nil {
		return 0, err
	}
	s.queue <- t.ID
	return t.ID, nil
}

// GetTask 查询任务进度（前端轮询用）。
func (s *IngestionService) GetTask(ctx context.Context, id uint) (*model.IngestionTask, error) {
	return s.repo.GetIngestionTask(ctx, id)
}

// ListTasksByKb 某知识库的任务列表。
func (s *IngestionService) ListTasksByKb(ctx context.Context, kbID uint) ([]*model.IngestionTask, error) {
	return s.repo.ListIngestionTasksByKb(ctx, kbID)
}

// ListAllTasks 后台仪表盘：全量入库任务（join 知识库名 + 用户手机号）。
func (s *IngestionService) ListAllTasks(ctx context.Context, limit int) ([]model.AdminIngestionTask, error) {
	return s.repo.ListAllIngestionTasks(ctx, limit)
}

// ManualChunkInput 后台人工补录 chunk 的入参（漏项补录 / 内容修正）。
type ManualChunkInput struct {
	ContentType    string   `json:"content_type"` // question / knowledge / text
	KnowledgePoint string   `json:"knowledge_point"`
	Stem           string   `json:"stem"`
	Options        []string `json:"options"`
	Answer         string   `json:"answer"`
	Analysis       string   `json:"analysis"`
	Difficulty     int      `json:"difficulty"`
	ImageURL       string   `json:"image_url"`
}

// AddManualChunk 后台人工补录：把一条缺失内容作为 chunk 写入知识库（embed + 落库）。
// 挂到任务对应的 KB 与文件名下，便于溯源；seq 用 0（人工新增置顶）。
func (s *IngestionService) AddManualChunk(ctx context.Context, taskID uint, in ManualChunkInput) (uint, error) {
	task, err := s.repo.GetIngestionTask(ctx, taskID)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(in.Stem)
	if text == "" {
		return 0, fmt.Errorf("内容不能为空")
	}
	ct := in.ContentType
	if ct != "question" && ct != "text" {
		ct = "knowledge"
	}
	var contentText string
	switch ct {
	case "question":
		contentText = questionToText(&llmQuestion{Stem: in.Stem, Options: in.Options, Answer: in.Answer, Analysis: in.Analysis})
	case "text":
		contentText = text
	default:
		if in.KnowledgePoint != "" {
			contentText = in.KnowledgePoint + "：" + text
		} else {
			contentText = text
		}
	}
	chunk := model.KnowledgeChunk{
		KbID: task.KbID, Seq: 0, ContentText: contentText, Source: "manual",
		FileName: task.FileName, ContentType: ct,
		ImageURL: in.ImageURL, OSSUrl: task.OSSUrl,
	}
	vecs, err := s.emb.Embed(ctx, []string{contentText})
	if err != nil {
		return 0, fmt.Errorf("embed: %w", err)
	}
	chunk.ContentVec = pgvector.NewVector(vecs[0])
	if err := s.repo.SaveChunks(ctx, []model.KnowledgeChunk{chunk}); err != nil {
		return 0, err
	}
	return chunk.ID, nil
}

// DeleteManualChunk 后台删除单个 chunk（如质检发现的幻觉内容）。
func (s *IngestionService) DeleteManualChunk(ctx context.Context, chunkID uint) error {
	return s.repo.DeleteChunkByID(ctx, chunkID)
}

// ---- Worker ----

// taskTimeout 单个入库任务的总超时。含质检（逐段审计+修复+重审+视觉复核+经验蒸馏）后任务可达 5-10 分钟。
const taskTimeout = 15 * time.Minute

// qaMinCoverage 质检合格覆盖率阈值（0-1）。低于此值或存在漏拆/错误/视觉未过即标 done_warn。
// 不用 100%：LLM 的 coverage 是估计值，多数文档会落在 0.9x，卡 1.0 会大面积误报。
const qaMinCoverage = 0.85

// needsWarn 判断质检报告是否触发 done_warn：空拆解 / 覆盖率不足 / 有漏拆 / 有内容错误 / 有视觉复核未过。
func needsWarn(qa *model.QaReport) bool {
	if qa == nil {
		return false
	}
	if qa.EmptyExtraction {
		return true
	}
	if qa.Coverage < qaMinCoverage {
		return true
	}
	if len(qa.MissingQuestions) > 0 || len(qa.MissingKps) > 0 || len(qa.ContentErrors) > 0 {
		return true
	}
	for _, v := range qa.VisualChecks {
		if !v.Pass {
			return true
		}
	}
	return false
}

func (s *IngestionService) runWorker() {
	for taskID := range s.queue {
		ctx, cancel := context.WithTimeout(context.Background(), taskTimeout)
		err := s.processTask(ctx, taskID)
		cancel()
		if err != nil {
			msg := err.Error()
			now := time.Now()
			_ = s.repo.UpdateIngestionProgress(context.Background(), taskID, "failed", &msg, "", "", "", nil, &now)
			s.logger.Error("ingestion task failed", zap.Uint("task", taskID), zap.Error(err))
		}
		// 成功时 processTask 已写入 done + detail + finished_at
	}
}

func (s *IngestionService) processTask(ctx context.Context, taskID uint) error {
	task, err := s.repo.GetIngestionTask(ctx, taskID)
	if err != nil {
		return err
	}
	// 状态机：写各阶段状态供后台仪表盘展示进度；started_at 只在开始时设一次（终态/阶段流转不改）
	detail := &model.IngestionDetail{}
	now := time.Now()
	_ = s.repo.UpdateIngestionProgress(ctx, taskID, "parsing", nil, "", "", "", &now, nil) // 记录开始时间
	t0 := time.Now()

	// 下载源文件到本地临时目录（MinerU 兜底/直读都要）
	local, err := s.downloadToTemp(ctx, task.OSSUrl, task.FileName)
	if err != nil {
		return fmt.Errorf("download source: %w", err)
	}
	if local != "" {
		defer os.Remove(local)
	}

	// ① 解析（txt/md 直读；pdf/docx/图走 MinerU，翻车走视觉兜底）→ Markdown + 图片目录
	markdown, imagesDir, err := s.parse(ctx, task, local)
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	if imagesDir != "" {
		defer os.RemoveAll(imagesDir)
	}
	detail.ParsingMs = time.Since(t0).Milliseconds()

	// ② 大模型结构化提取（题目 + 知识块，按学科规则）+ 质检修复循环；进拆题时把解析结果落库供监控查看
	_ = s.repo.UpdateIngestionProgress(ctx, taskID, "extracting", nil, "", markdown, "", nil, nil)
	t1 := time.Now()
	subject := s.subjectName(ctx, task)
	summary, qaReport, err := s.extractStructures(ctx, markdown, subject)
	if err != nil {
		return fmt.Errorf("extract structures: %w", err)
	}
	detail.ExtractingMs = time.Since(t1).Milliseconds()
	detail.Segments = summary.Segments
	detail.Questions = len(summary.Questions)
	detail.KnowledgePoints = len(summary.Knowledge)
	detail.Repairs = summary.Repairs

	// ③ 组装 chunk + embedding 入库（图片搬 OSS，用 imagesDir 解析相对路径）；拆题 LLM 原始 JSON 落库供监控查看
	_ = s.repo.UpdateIngestionProgress(ctx, taskID, "embedding", nil, "", "", summary.ExtractRaw, nil, nil)
	t2 := time.Now()
	chunks, err := s.assembleChunks(ctx, task, summary.Questions, summary.Knowledge, imagesDir)
	if err != nil {
		return fmt.Errorf("assemble chunks: %w", err)
	}
	detail.EmbeddingMs = time.Since(t2).Milliseconds()
	detail.Chunks = len(chunks)
	for _, c := range chunks {
		if c.ContentType == "image" {
			detail.Images++
		}
	}
	detailJSON, _ := json.Marshal(detail)

	// ④ 质检：第3层 PDF 抽样视觉复核（deepseek-flash 视觉模型），合并进第2层报告；质检失败不阻塞入库
	// 空拆解检测：题目+知识点全为 0 视为拆解失败（确定性信号，不依赖质检 LLM 的覆盖率估计，质检开不开都判）
	emptyExtract := len(summary.Questions) == 0 && len(summary.Knowledge) == 0
	var qaJSON string
	if s.qaEnabled {
		if qaReport == nil {
			qaReport = &model.QaReport{}
		}
		qaReport.EmptyExtraction = emptyExtract
		s.runQAAudit(ctx, task, local, markdown, qaReport)
		qaReport.Verified = true
		if b, err := json.Marshal(qaReport); err == nil {
			qaJSON = string(b)
		}
		// 质检发现的问题蒸馏成经验教训入库，注入下次拆题提示词（跨文档学习）
		s.distillQaLessons(ctx, task, subject, qaReport)
	}

	// 终态：done / done_warn + 细节 + 结束时间。拆解为空必然告警；质检开启时再叠加覆盖率/漏拆/错误/视觉判定
	status := "done"
	if emptyExtract || (s.qaEnabled && qaReport != nil && needsWarn(qaReport)) {
		status = "done_warn"
	}
	now = time.Now()
	_ = s.repo.UpdateIngestionProgress(ctx, taskID, status, nil, string(detailJSON), "", "", nil, &now) // 只记完成时间，保留开始时间
	if qaJSON != "" {
		_ = s.repo.UpdateIngestionQa(ctx, taskID, qaJSON)
	}
	return nil
}

// parse 按格式解析为 Markdown（供大模型拆题）+ 图片所在目录。
// txt/md 直读（无图）；pdf/docx/图走 MinerU，失败/过短则视觉兜底。
func (s *IngestionService) parse(ctx context.Context, task *model.IngestionTask, localPath string) (string, string, error) {
	ext := strings.ToLower(filepath.Ext(task.FileName))
	switch ext {
	case ".txt", ".md", ".markdown":
		text, err := document.ExtractText(ctx, localPath)
		if err != nil {
			return "", "", err
		}
		return text, "", nil
	default:
		md, imagesDir, err := s.parseViaMinerU(ctx, task)
		if err != nil || strings.TrimSpace(md) == "" || len([]rune(strings.TrimSpace(md))) < 20 {
			// S8 置信度兜底：MinerU 失败 / 输出过短 → 视觉模型单页/整图兜底解析
			s.logger.Warn("mineru parse weak, vision fallback", zap.String("file", task.FileName), zap.Error(err))
			return s.parseViaVisionFallback(ctx, task, localPath)
		}
		return md, imagesDir, nil
	}
}

// parseViaMinerU 调 MinerU 精准 API：提交 → 轮询 → 下载 zip → 解压 → 读 full.md。
// 返回 Markdown + 解压目录（images/ 图片所在，供 migrateImage 搬 OSS）。
func (s *IngestionService) parseViaMinerU(ctx context.Context, task *model.IngestionTask) (string, string, error) {
	if s.mineru == nil {
		return "", "", fmt.Errorf("mineru not configured")
	}
	taskID, err := s.mineru.Submit(ctx, task.OSSUrl, fmt.Sprintf("kb%d_f%d", task.KbID, task.ID))
	if err != nil {
		return "", "", err
	}
	st, err := s.mineru.Poll(ctx, taskID)
	if err != nil {
		return "", "", err
	}
	if st.State != "done" || st.FullZipURL == "" {
		return "", "", fmt.Errorf("mineru parse failed: %s", st.ErrMsg)
	}
	zipPath, err := s.mineru.DownloadZip(ctx, st.FullZipURL, os.TempDir())
	if err != nil {
		return "", "", err
	}
	defer os.Remove(zipPath)
	dir, err := s.unzip(zipPath)
	if err != nil {
		return "", "", err
	}
	// 读 full.md（正文 Markdown，公式 LaTeX + ![] 嵌图，相对路径指向 dir/images/）
	full, err := findFile(dir, "full.md")
	if err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	b, err := os.ReadFile(full)
	if err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	return string(b), dir, nil
}

// parseViaVisionFallback S8：MinerU 翻车时，用视觉模型逐页/整图兜底解析。
// PDF → pdftoppm 转页图；图片 → 直接用。视觉模型返回 Markdown 文本。
func (s *IngestionService) parseViaVisionFallback(ctx context.Context, task *model.IngestionTask, localPath string) (string, string, error) {
	if s.llmKey == "" || localPath == "" {
		return "", "", fmt.Errorf("vision fallback unavailable (no llm key or local file)")
	}
	ext := strings.ToLower(filepath.Ext(task.FileName))
	switch ext {
	case ".pdf":
		imgs, dir, err := pdfToPageImages(ctx, localPath)
		if err != nil {
			return "", "", fmt.Errorf("vision fallback pdf to images: %w", err)
		}
		defer os.RemoveAll(dir)
		var sb strings.Builder
		for _, img := range imgs {
			text, err := s.visionExtractPage(ctx, img)
			if err != nil {
				continue
			}
			sb.WriteString(text)
			sb.WriteString("\n")
		}
		return sb.String(), dir, nil
	default:
		// 图片文件：直接视觉解析
		text, err := s.visionExtractPage(ctx, localPath)
		if err != nil {
			return "", "", err
		}
		return text, "", nil
	}
}

// visionExtractPage 视觉模型单页/单图 → 文本。
func (s *IngestionService) visionExtractPage(ctx context.Context, imagePath string) (string, error) {
	imageURL := imagePath
	// 上传到 OSS 得到公网 URL（视觉模型要 URL）
	if s.ossUpload != nil {
		if u, err := s.ossUpload("ingest-fallback/"+filepath.Base(imagePath), imagePath); err == nil {
			imageURL = u
		}
	}
	body, _ := json.Marshal(map[string]any{
		"model": s.llmModel,
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": "把这张图/页里的文本内容提取成 Markdown，公式用 $...$，图片引用保留 ![](图片URL)。只输出内容。"},
				{"type": "image_url", "image_url": map[string]string{"url": imageURL}},
			},
		}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.llmBase+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.llmKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("vision fallback http %d: %s", resp.StatusCode, truncate(string(b), 200))
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return "", err
	}
	if len(r.Choices) == 0 {
		return "", fmt.Errorf("vision fallback empty choices")
	}
	return r.Choices[0].Message.Content, nil
}

// subjectName 任务对应的学科名（拆题规则按学科）。
func (s *IngestionService) subjectName(ctx context.Context, task *model.IngestionTask) string {
	kb, err := s.repo.GetBaseWithMeta(ctx, task.UserID, task.KbID)
	if err != nil || kb.Subject == nil {
		return ""
	}
	return kb.Subject.Name
}

// extractStructures 大模型双元提取（题目 + 知识块；文本模型，json_object 模式，按学科规则）。按 # 分段喂防公式截断。
// 拆解后跑质检修复循环（QA 发现漏拆则补充拆解），返回汇总 + 第2层质检报告。
func (s *IngestionService) extractStructures(ctx context.Context, markdown, subject string) (*extractionSummary, *model.QaReport, error) {
	if s.llmKey == "" {
		// 无 LLM key：把整段 Markdown 作为一个"原始题"兜底（原型）
		return &extractionSummary{Questions: []*llmQuestion{{Stem: markdown}}}, nil, nil
	}
	// 历史质检经验（跨文档积累的易错点），注入本次拆解提示词
	lessons := s.qaLessonsForPrompt(ctx, subject)
	// 按 # 标题分段
	segs := splitByHeading(markdown, 2000)
	summary := &extractionSummary{Segments: len(segs)}
	var rawSB strings.Builder
	for i, seg := range segs {
		qs, kps, detected, repairs, rawContent, err := s.extractSegment(ctx, seg, subject, lessons)
		summary.Repairs += repairs
		rawSB.WriteString(fmt.Sprintf("\n\n===== 分段 %d =====\n%s\n", i+1, rawContent))
		if err != nil {
			// 降级兜底：自修复仍失败也不丢内容——整段作为"原始内容"知识块入库，任务继续
			s.logger.Warn("segment extraction failed, fallback to raw knowledge chunk",
				zap.String("subject", subject), zap.Error(err))
			qs, kps, detected = nil, []*knowledgePoint{{Name: headingName(seg), Content: seg}}, ""
		}
		// 学科校验：内容实际学科与 KB 学科不符时告警（提示用户建库选错学科）
		if detected != "" && detected != subject {
			s.logger.Warn("kb subject mismatch", zap.String("kb_subject", subject), zap.String("detected", detected))
		}
		// source 兜底：LLM 漏填 source 时用段标题
		hn := headingName(seg)
		for _, q := range qs {
			if strings.TrimSpace(q.Source) == "" {
				q.Source = hn
			}
		}
		for _, k := range kps {
			if strings.TrimSpace(k.Source) == "" {
				k.Source = hn
			}
		}
		summary.Questions = append(summary.Questions, qs...)
		summary.Knowledge = append(summary.Knowledge, kps...)
		summary.SegResults = append(summary.SegResults, segmentExtraction{Seg: seg, Questions: qs, Kps: kps})
	}
	summary.ExtractRaw = rawSB.String()

	// 质检修复循环（QA 发现漏拆 → 补充拆解 → 合并 → 重检），产出第2层质检报告
	var qaReport *model.QaReport
	if s.qaEnabled {
		qaReport = s.qaAndRepairSegments(ctx, summary, subject, lessons)
	}
	// 质检补拆的 LLM 原始输出也并入 extract_result，与初始拆解保持同格式（前端按段展示）
	summary.ExtractRaw += summary.RepairRaw
	// 修复可能新增题目/知识点，重聚合汇总
	summary.Questions = nil
	summary.Knowledge = nil
	for _, sr := range summary.SegResults {
		summary.Questions = append(summary.Questions, sr.Questions...)
		summary.Knowledge = append(summary.Knowledge, sr.Kps...)
	}
	return summary, qaReport, nil
}

// headingName 取分段首个标题作为降级知识块的名字（无标题则用"原始内容"）。
func headingName(seg string) string {
	for _, line := range strings.Split(seg, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "#") {
			return strings.TrimSpace(strings.TrimLeft(t, "#"))
		}
	}
	return "原始内容"
}

// structureExtractionPrompt 学科化双元提取规则（题目 + 知识块，按学科约定；鲁棒：未知学科走通用）。
// lessons 为历史质检经验（跨文档积累的易错点），注入提示词让拆题更健壮。
// 输出 JSON：{"doc_type","detected_subject","questions","knowledge_points"}。
func structureExtractionPrompt(subject string, lessons []string) string {
	base := `你是教育内容结构化提取器。输入教材 Markdown 文本，输出 JSON：{"doc_type":"question|knowledge|mixed", "detected_subject":"<内容实际学科>", "questions":[{"qtype","knowledge_point","stem","options","answer","analysis","difficulty","image_url","source"}], "knowledge_points":[{"name","content","image_url","source"}]}。

【doc_type】判断整份内容类型：question=主要是题目 / knowledge=主要是知识 / mixed=题目与知识混合。
【detected_subject】判断内容实际学科（用于校验知识库建错学科）：数学/语文/英语/其他。

【题目 questions】有明确题目结构（题干/选项/答案）的内容：
- **一道完整题 = 一个单元**：题干+选项+答案+解析+知识点完整，不跨题合并、不拆题
- **qtype 规则：最契合的题型先看是否在本学科【题型枚举】内——在则用枚举值；不在（文档特有题型，如涂色/排序/画一画/连词成句）则由你识别并用简洁词命名；禁止空值**
- 题干含图片引用 ![](images/xx.jpg) 时，把图片 URL 原样放入 image_url 字段
- 公式以 $...$ / $$...$$ 原样保留在 stem/analysis

【知识块 knowledge_points】纯知识内容（无题目结构）：公式/概念/定义/课文原文/单词表/语法规则/例题讲解
- **一个语义完整、可独立引用/独立出题的知识点 = 一个单元**
- name = 知识点名，**优先用本学科【知识点体系】里的词**（如"长方形面积公式""一般现在时""《静夜思》原文"）
- content = 该知识点完整内容（公式用 $...$，含图则 image_url 填图）
- 粒度：一段含多个知识点时拆分，一个知识点跨段时合并；避免过碎或过大

- **source 字段**：每个 question/knowledge_point 必须带，值为该内容所属的章节标题（所在 # 标题；无标题写"无标题"），用于定位与人工核对
- 目录/说明/无实质内容跳过
- 只输出 JSON，不要多余文字

【JSON 格式硬性要求】（违反将被要求重试）
- difficulty 必须是 1-5 的整数（1最简单 5最难）；不确定就写 3。禁止输出"容易/中等/难"、带引号的字符串、null
- options 必须是字符串数组（如 ["A. 4","B. 5"]）；没有选项就省略该字段，禁止输出成字符串
- 所有值只允许：字符串、字符串数组、整数。禁止嵌套对象/布尔/null
- LaTeX 公式（$...$ / $$...$$）里的反斜杠，在 JSON 字符串中必须双写：\frac 写成 \\frac，\times 写成 \\times，\sqrt 写成 \\sqrt
- 输出必须是单个合法 JSON 对象，不要用代码块围栏包裹，不要任何额外文字

【字段格式示例】
{"doc_type":"question","detected_subject":"数学","questions":[{"stem":"2+3=？","options":["A. 4","B. 5","C. 6"],"answer":"B","analysis":"2+3=5","difficulty":2,"knowledge_point":"加法","qtype":"select"}],"knowledge_points":[]}`
	prompt := base
	switch subject {
	case "数学":
		prompt = base + `
【数学约定】
- 题型枚举 qtype：select（选择）/ fill（填空）/ judge（判断）/ calc（计算：口算·竖式·脱式·简便运算）/ apply（应用·解决问题）/ match（连线·搭配）/ geometry（几何·图形：求周长面积体积角）/ unit（单位换算）/ pattern（找规律）
- 知识点体系 knowledge_point：数与代数（整数·加减乘除·分数·小数·百分数·倍数因数·四则混合·方程·估算）、图形与几何（长方形·正方形·三角形·圆·周长·面积·体积·角·对称·平移旋转·方向位置）、量的计量（长度·质量·时间·人民币·单位换算）、统计与概率（统计表·平均数·可能性）、解决问题（路程·工程·鸡兔同笼·和差倍·植树·归一归总）、探索规律（数字规律·图形规律）
- 图形题题干写"如图…"，image_url 填对应的图；几何公式 $S=πr^2$ 等原样保留
- 判定：纯计算归 calc，几何求周长/面积/体积归 geometry，日常生活情境题归 apply，找规律归 pattern`
	case "语文":
		prompt = base + `
【语文约定】
- 题型枚举 qtype：select（选择）/ fill（填空·默写）/ judge（判断）/ match（连线）/ dictation（看拼音写词语·听写）/ correct（病句修改）/ transform（句式转换·仿写·扩缩句）/ reading（阅读理解）/ recite（古诗默写·背诵）/ essay（作文·看图写话）
- 知识点体系 knowledge_point：拼音（声母·韵母·整体认读音节·拼写规则）、汉字（笔画笔顺·偏旁部首·查字典·多音字·形近字·同音字）、词语（近义词·反义词·成语·量词·叠词·关联词）、句子（句式转换·病句·修辞·标点符号）、古诗文（古诗·文言文·名言警句·默写）、阅读（记叙文·说明文·童话寓言·非连续性文本）、写作（看图写话·写人记事·写景状物·日记·书信）、文学常识（课文内容·作者·名著）
- 看图写话题 essay，古诗背诵默写 recite；古诗原文/赏析入知识块或题目原样保留`
	case "英语":
		prompt = base + `
【英语约定】
- 题型枚举 qtype：select（选择）/ fill（填空·根据首字母或图片填词）/ judge（判断正误）/ match（连线）/ listen（听力）/ arrange（连词成句·排序）/ read（阅读理解）/ correct（改错）/ translate（翻译·中英互译）/ write（写作·看图写话·仿写）
- 知识点体系 knowledge_point：语音（字母·音标·自然拼读·字母组合）、词汇（话题词族：家庭·学校·食物·动物·颜色·数字·时间·季节·天气·职业·交通工具·水果·身体）、语法（名词单复数·名词所有格·代词·冠词·形容词·副词·介词·情态动词·be动词·一般现在时·现在进行时·一般过去时·there be·陈述句·疑问句·感叹句）、句型（日常交际·情景对话·购物·问路·问候）、阅读（短文理解·信息匹配）、写作（仿写·看图写话）
- 看图说词/配图题 image_url 填图，题干给单词线索；单词表整体作为一个知识块（词汇类）`
	}
	// 注入历史质检经验（跨文档积累的易错点）
	if len(lessons) > 0 {
		var lb strings.Builder
		lb.WriteString("\n\n【历史质检经验】（之前文档质检发现的易错点，本次拆解务必遵守）\n")
		for _, l := range lessons {
			lb.WriteString("- " + l + "\n")
		}
		prompt += lb.String()
	}
	return prompt
}

// maxExtractRepairs 拆题 JSON 解析失败时的自修复重试次数。
const maxExtractRepairs = 2

// extractSegment 双元提取：题目 + 知识块。
// JSON 解析失败时自修复重试：把「具体错误 + 上次有误输出 + 原分段」回传 LLM 让其修正，
// 最多 maxExtractRepairs 次；仍失败返回错误（由 extractStructures 降级兜底，不丢内容）。
// 返回（题目、知识块、实际学科、自修复重试次数、LLM 原始输出、错误）。
func (s *IngestionService) extractSegment(ctx context.Context, seg, subject string, lessons []string) ([]*llmQuestion, []*knowledgePoint, string, int, string, error) {
	system := structureExtractionPrompt(subject, lessons)
	user := seg
	var lastErr error
	var lastContent string
	for attempt := 0; attempt <= maxExtractRepairs; attempt++ {
		content, err := s.callExtractLLM(ctx, system, user)
		if err != nil {
			return nil, nil, "", attempt, content, err
		}
		lastContent = content
		out, err := parseExtraction(content)
		if err == nil {
			if attempt > 0 {
				s.logger.Info("extract repaired after retry", zap.Int("attempt", attempt))
			}
			return out.Questions, out.KnowledgePoints, out.DetectedSubject, attempt, content, nil
		}
		lastErr = err
		if attempt < maxExtractRepairs {
			s.logger.Warn("extract json parse failed, repair retry",
				zap.Int("attempt", attempt+1), zap.Error(err))
			user = fmt.Sprintf(
				"你上次输出的 JSON 解析失败，错误：%s。\n\n【原始待处理内容】\n%s\n\n【你上次有误的输出】\n%s\n\n请只输出修正后的合法 JSON（字段类型必须符合系统提示的硬性要求），不要任何解释。",
				err, truncate(seg, 1200), truncate(content, 1200))
		}
	}
	return nil, nil, "", maxExtractRepairs, lastContent, fmt.Errorf("extract llm json parse (after %d repairs): %w", maxExtractRepairs, lastErr)
}

// callExtractLLM 调用拆题 LLM（OpenAI 兼容，json_object 模式），返回模型纯内容字符串。
func (s *IngestionService) callExtractLLM(ctx context.Context, system, user string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model": s.llmModel,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"response_format": map[string]string{"type": "json_object"},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.llmBase+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.llmKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("extract llm http %d: %s", resp.StatusCode, truncate(string(b), 200))
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return "", err
	}
	if len(r.Choices) == 0 {
		return "", fmt.Errorf("extract llm empty choices")
	}
	return r.Choices[0].Message.Content, nil
}

// extractionResult 拆题 LLM 输出。
type extractionResult struct {
	DocType         string            `json:"doc_type"`
	DetectedSubject string            `json:"detected_subject"`
	Questions       []*llmQuestion    `json:"questions"`
	KnowledgePoints []*knowledgePoint `json:"knowledge_points"`
}

// parseExtraction 解析拆题 JSON（结构体字段已做类型容错）。
func parseExtraction(content string) (*extractionResult, error) {
	var out extractionResult
	if err := json.Unmarshal([]byte(content), &out); err != nil {
		return nil, fmt.Errorf("extract llm json parse: %w", err)
	}
	return &out, nil
}

// knowledgePoint 知识块（纯知识内容，供"基于知识出题"）。
// 自定义 UnmarshalJSON：字段缺失/类型异常用默认值，不中断入库流水线。
type knowledgePoint struct {
	Name     string `json:"name"`
	Content  string `json:"content"`
	ImageURL string `json:"image_url,omitempty"`
	Source   string `json:"source,omitempty"` // 所属章节标题（LLM 附，定位/人工核对用）
}

func (k *knowledgePoint) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	k.Name = jsonString(raw, "name")
	k.Content = jsonString(raw, "content")
	k.ImageURL = jsonString(raw, "image_url")
	k.Source = jsonString(raw, "source")
	return nil
}

// llmQuestion 拆题结构（对齐 agent 工具 save_questions 参数）。
// 自定义 UnmarshalJSON：LLM 输出的 JSON 字段类型不固定（数字可能变字符串、数组可能变文本、
// 难度可能是"容易/中等/难"定性词），逐字段容错解析，解析失败用默认值，不中断入库流水线。
type llmQuestion struct {
	Stem           string   `json:"stem"`
	Options        []string `json:"options,omitempty"`
	Answer         string   `json:"answer"`
	Analysis       string   `json:"analysis,omitempty"`
	Difficulty     int      `json:"difficulty,omitempty"`
	KnowledgePoint string   `json:"knowledge_point,omitempty"`
	QType          string   `json:"qtype,omitempty"`
	ImageURL       string   `json:"image_url,omitempty"`
	Source         string   `json:"source,omitempty"` // 所属章节标题（LLM 附，定位/人工核对用）
}

func (q *llmQuestion) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	q.Stem = jsonString(raw, "stem")
	q.Answer = jsonString(raw, "answer")
	q.Analysis = jsonString(raw, "analysis")
	q.KnowledgePoint = jsonString(raw, "knowledge_point")
	q.QType = jsonString(raw, "qtype")
	q.ImageURL = jsonString(raw, "image_url")
	q.Source = jsonString(raw, "source")
	if v, ok := raw["options"]; ok {
		if err := json.Unmarshal(v, &q.Options); err != nil {
			// 数组解析失败：LLM 可能把选项输出成一段文本（如 "A. xx B. yy"）
			q.Options = splitOptions(jsonString(raw, "options"))
		}
	}
	if v, ok := raw["difficulty"]; ok {
		s := strings.TrimSpace(strings.Trim(string(v), `"`))
		if n, err := strconv.Atoi(s); err == nil {
			q.Difficulty = n
		} else {
			q.Difficulty = difficultyWordToInt(s) // 定性词容错
		}
	}
	return nil
}

// jsonString 从 raw 中安全取字符串字段（缺失/非字符串返回 ""）。
func jsonString(raw map[string]json.RawMessage, key string) string {
	if v, ok := raw[key]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			return s
		}
	}
	return ""
}

// splitOptions 把 LLM 输出的选项文本切成选项数组（按常见分隔符）。
func splitOptions(s string) []string {
	if s == "" {
		return nil
	}
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == '\n' || r == ';' || r == '、'
	})
}

// difficultyWordToInt 定性难度词 → 1-5 数字；未识别按 3 兜底。
func difficultyWordToInt(s string) int {
	switch {
	case strings.Contains(s, "容易"), strings.Contains(s, "简单"), strings.Contains(s, "易"):
		return 1
	case strings.Contains(s, "难"), strings.Contains(s, "困难"):
		return 5
	case strings.Contains(s, "中等"), strings.Contains(s, "一般"), strings.Contains(s, "适中"):
		return 3
	}
	return 3
}

// questionToText 整题 → chunk 文本（题干+选项+答案+解析，完整语义单元）。
func questionToText(q *llmQuestion) string {
	var sb strings.Builder
	sb.WriteString(q.Stem)
	if len(q.Options) > 0 {
		sb.WriteString(" " + strings.Join(q.Options, " "))
	}
	if q.Answer != "" {
		sb.WriteString(" 答案：" + q.Answer)
	}
	if q.Analysis != "" {
		sb.WriteString(" 解析：" + q.Analysis)
	}
	return strings.TrimSpace(sb.String())
}

// rewriteContentImage 把正文里的相对图片引用重写成迁移后的 OSS URL；迁移失败则剥掉该引用。
// 防止检索内容 / agent 出题时捡到 MinerU 的相对路径 images/xx.jpg（前端无法访问）。
// ref 为 LLM 输出的 image_url（相对 images/xx.jpg 或公网 URL）；oss 为迁移后的 URL（空 = 迁移失败）。
func rewriteContentImage(content, ref, oss string) string {
	if ref != "" && !strings.HasPrefix(ref, "http") && oss != "" {
		content = strings.ReplaceAll(content, ref, oss)
	}
	// 剥掉仍指向 images/ 的相对 markdown 引用（迁移失败 or 正文里多余引用）
	return stripRelativeImageRefs(content)
}

var relativeImageRefRe = regexp.MustCompile(`!\[[^\]]*\]\(images/[^)]*\)`)

// stripRelativeImageRefs 去掉正文里指向本地 images/ 的 markdown 图引用（保留已是公网 URL 的）。
func stripRelativeImageRefs(s string) string {
	return relativeImageRefRe.ReplaceAllString(s, "")
}

// assembleChunks 组装入库：**题目 / 知识块各一个语义单元 chunk**（大模型已结构化，无需再 Split）→ embedding → SaveChunks。
// - questions → content_type=question（供"题库相似出题"）
// - knowledge_points → content_type=knowledge（供"基于知识出题"）
// - 含图 → 额外 image chunk（图搬 OSS，关联文本 chunk）
func (s *IngestionService) assembleChunks(ctx context.Context, task *model.IngestionTask, questions []*llmQuestion, knowledgePoints []*knowledgePoint, imagesDir string) ([]model.KnowledgeChunk, error) {
	var chunks []model.KnowledgeChunk
	seq := 0

	// 题目类
	for _, q := range questions {
		if strings.TrimSpace(q.Stem) == "" {
			continue
		}
		// 如图题：图搬 OSS 得到公网 URL（无图返回 ""）
		imgURL, err := s.migrateChunkImage(ctx, task, q.ImageURL, imagesDir)
		if err != nil {
			s.logger.Warn("migrate image failed", zap.String("img", q.ImageURL), zap.Error(err))
		}
		// 正文里相对图引用重写成 OSS URL（迁移失败则剥掉），避免检索/出题捡到 images/ 坏路径
		qContent := rewriteContentImage(questionToText(q), q.ImageURL, imgURL)
		// 文本 chunk 本身携带 ImageURL：检索命中该题 → 图随文字直接给模型看
		ch := model.KnowledgeChunk{
			KbID: task.KbID, Seq: seq, ContentText: qContent, Source: "mineru",
			FileName: task.FileName, ContentType: "question", ImageURL: imgURL,
			OSSUrl: task.OSSUrl, // 原始文件 URL（供前端"查看文档原内容"）
		}
		seq++
		chunks = append(chunks, ch)
		// 独立 image chunk：图自身也可被检索命中（内容型查询）；父 chunk 关联落库后回填
		if imgURL != "" {
			imgCaption := rewriteContentImage(q.Stem, q.ImageURL, imgURL)
			chunks = append(chunks, model.KnowledgeChunk{
				KbID: task.KbID, Seq: seq, ContentText: imgCaption, Source: "mineru",
				FileName: task.FileName, ContentType: "image",
				ImageURL: imgURL, Caption: imgCaption, OSSUrl: task.OSSUrl,
			})
			seq++
		}
	}

	// 知识块类
	for _, kp := range knowledgePoints {
		if strings.TrimSpace(kp.Name) == "" && strings.TrimSpace(kp.Content) == "" {
			continue
		}
		imgURL, err := s.migrateChunkImage(ctx, task, kp.ImageURL, imagesDir)
		if err != nil {
			s.logger.Warn("migrate image failed", zap.String("img", kp.ImageURL), zap.Error(err))
		}
		content := rewriteContentImage(kp.Name+"："+kp.Content, kp.ImageURL, imgURL)
		ch := model.KnowledgeChunk{
			KbID: task.KbID, Seq: seq, ContentText: content, Source: "mineru",
			FileName: task.FileName, ContentType: "knowledge", ImageURL: imgURL,
			OSSUrl: task.OSSUrl,
		}
		seq++
		chunks = append(chunks, ch)
		if imgURL != "" {
			kpCaption := rewriteContentImage(kp.Name, kp.ImageURL, imgURL)
			chunks = append(chunks, model.KnowledgeChunk{
				KbID: task.KbID, Seq: seq, ContentText: kpCaption, Source: "mineru",
				FileName: task.FileName, ContentType: "image",
				ImageURL: imgURL, Caption: kpCaption, OSSUrl: task.OSSUrl,
			})
			seq++
		}
	}

	// embedding + 落库：批量（每次 ≤10 条，减少调用次数）+ 失败重试（DashScope 偶发超时）
	const embedBatch = 10
	for start := 0; start < len(chunks); start += embedBatch {
		end := start + embedBatch
		if end > len(chunks) {
			end = len(chunks)
		}
		batch := chunks[start:end]
		texts := make([]string, len(batch))
		for i := range batch {
			texts[i] = batch[i].ContentText
		}
		vecs, err := embedWithRetry(ctx, s.emb, texts, 3)
		if err != nil {
			return nil, fmt.Errorf("embed chunks %d-%d: %w", start, end-1, err)
		}
		for i, v := range vecs {
			batch[i].ContentVec = pgvector.NewVector(v)
		}
	}
	if err := s.repo.SaveChunks(ctx, chunks); err != nil {
		return nil, err
	}
	// Create 后 GORM 回填真实 ID：给 image chunk 补 parent_chunk_id（指向紧随其后的文本父 chunk）
	s.backfillImageParents(ctx, chunks)
	return chunks, nil
}

// embedWithRetry 批量向量化 + 失败重试（指数退避，针对 DashScope 偶发超时/限流）。
func embedWithRetry(ctx context.Context, emb embedding.Embedder, texts []string, attempts int) ([][]float32, error) {
	var lastErr error
	for i := 0; i < attempts; i++ {
		vecs, err := emb.Embed(ctx, texts)
		if err == nil {
			return vecs, nil
		}
		lastErr = err
		if i < attempts-1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(i+1) * time.Second):
			}
		}
	}
	return nil, lastErr
}

// migrateChunkImage 搬图到 OSS 返回公网 URL；无图返回 ""。
func (s *IngestionService) migrateChunkImage(ctx context.Context, task *model.IngestionTask, ref, imagesDir string) (string, error) {
	if ref == "" {
		return "", nil
	}
	return s.migrateImage(ctx, task, ref, imagesDir)
}

// backfillImageParents 修正 image chunk 的 parent_chunk_id：图 chunk 紧随其文本父 chunk，
// Create 回填 ID 后，用父 chunk 的真实 ID 更新。
func (s *IngestionService) backfillImageParents(ctx context.Context, chunks []model.KnowledgeChunk) {
	for i := range chunks {
		if chunks[i].ContentType != "image" || i == 0 {
			continue
		}
		parent := &chunks[i-1]
		if parent.ContentType == "image" || parent.ID == 0 {
			continue
		}
		pid := parent.ID
		chunks[i].ParentChunkID = &pid
		if err := s.repo.UpdateChunkParent(ctx, chunks[i].ID, pid); err != nil {
			s.logger.Warn("update chunk parent failed", zap.Uint("img_chunk", chunks[i].ID), zap.Error(err))
		}
	}
}

// migrateImage 把 MinerU 图片搬到永久 OSS，返回公网 URL。
// ref 是 full.md 里的相对路径（如 images/xx.jpg），imagesDir 是解压目录；也兼容已公网 URL。
// LLM 可能把一题多图空格拼在一个字段里，逐个尝试迁移第一个可用的；迁移失败返回空（不把相对路径存进 image_url）。
func (s *IngestionService) migrateImage(ctx context.Context, task *model.IngestionTask, ref, imagesDir string) (string, error) {
	if strings.HasPrefix(ref, "http") {
		return ref, nil // 已是公网 URL
	}
	if s.ossUpload == nil {
		return "", nil
	}
	for _, part := range strings.Fields(ref) {
		local := part
		if imagesDir != "" {
			local = filepath.Join(imagesDir, filepath.Clean(part))
		}
		if _, err := os.Stat(local); err != nil {
			continue // 本地没有这张图，试下一个
		}
		key := fmt.Sprintf("kb/%d/%s", task.KbID, filepath.Base(local))
		if url, err := s.ossUpload(key, local); err == nil {
			return url, nil
		}
	}
	return "", nil // 全部迁移失败 → 空，前端不显示破损图
}

// ---- 工具 ----

func (s *IngestionService) downloadToTemp(ctx context.Context, ossURL, fileName string) (string, error) {
	if ossURL == "" {
		return "", nil
	}
	ext := filepath.Ext(fileName)
	if ext == "" {
		ext = ".bin"
	}
	resp, err := http.Get(ossURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	f, err := os.CreateTemp("", "ingest-*"+ext)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, resp.Body)
	f.Close()
	return f.Name(), err
}

// pdfToPageImages 用 pdftoppm/convert 把 PDF 转成逐页 PNG（S8 视觉兜底用）。
func pdfToPageImages(ctx context.Context, pdfPath string) ([]string, string, error) {
	dir, err := os.MkdirTemp("", "vision-pdf-*")
	if err != nil {
		return nil, "", err
	}
	pattern := filepath.Join(dir, "page")
	cmd := exec.CommandContext(ctx, "pdftoppm", "-png", pdfPath, pattern)
	if err := cmd.Run(); err != nil {
		// 回退 ImageMagick convert
		os.RemoveAll(dir)
		cmd2 := exec.CommandContext(ctx, "convert", "-density", "150", pdfPath, filepath.Join(dir, "page.png"))
		if err2 := cmd2.Run(); err2 != nil {
			return nil, "", fmt.Errorf("neither pdftoppm nor convert found: %w", err)
		}
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "page*.png"))
	if len(matches) == 0 {
		os.RemoveAll(dir)
		return nil, "", fmt.Errorf("no page images generated")
	}
	return matches, dir, nil
}

func (s *IngestionService) unzip(zipPath string) (string, error) {
	dest, err := os.MkdirTemp("", "mineru-*")
	if err != nil {
		return "", err
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			continue
		}
		// 保留 zip 内目录结构（如 images/xxx.jpg），否则 migrateImage 找不到图、全退回相对引用
		outPath := filepath.Join(dest, filepath.Clean(f.Name))
		if dir := filepath.Dir(outPath); dir != dest {
			_ = os.MkdirAll(dir, 0o755)
		}
		out, _ := os.Create(outPath)
		if out != nil {
			io.Copy(out, rc)
			out.Close()
		}
		rc.Close()
	}
	return dest, nil
}

func findFile(dir, name string) (string, error) {
	var found string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && info.Name() == name && found == "" {
			found = p
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("file %s not found in %s", name, dir)
	}
	return found, nil
}

// splitByHeading 按 Markdown # 标题分段，每段 ≤ maxLen（防大模型截断公式）。
func splitByHeading(md string, maxLen int) []string {
	var segs []string
	for _, line := range strings.Split(md, "\n") {
		if len(segs) > 0 && !strings.HasPrefix(line, "#") && len(segs[len(segs)-1]) < maxLen {
			segs[len(segs)-1] += "\n" + line
		} else {
			segs = append(segs, line)
		}
	}
	return segs
}
