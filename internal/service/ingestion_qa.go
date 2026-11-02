package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"gexue/internal/model"
)

// extractionSummary 拆题汇总（含逐段结果，供质检逐段对照）。
type extractionSummary struct {
	Questions  []*llmQuestion
	Knowledge  []*knowledgePoint
	Repairs    int
	Segments   int
	ExtractRaw string
	SegResults []segmentExtraction
}

// segmentExtraction 单个分段的拆解结果。
type segmentExtraction struct {
	Seg       string
	Questions []*llmQuestion
	Kps       []*knowledgePoint
}

// segmentQA 单个分段的质检结论（LLM 输出 JSON）。
type segmentQA struct {
	MissingQuestions       []string      `json:"missing_questions"`
	MissingKnowledgePoints []string      `json:"missing_knowledge_points"`
	Errors                 []model.QaIssue `json:"errors"`
	Coverage               float64       `json:"coverage"`
}

// qaAndRepairSegments 质检 + 修复循环：逐段质检，发现漏拆则用遗漏项驱动 LLM 补充拆解并合并后重检。
// 返回第2层质检报告（覆盖率 + 漏拆 + 内容错误），反映修复后的拆解质量。
func (s *IngestionService) qaAndRepairSegments(ctx context.Context, summary *extractionSummary, subject string, lessons []string) *model.QaReport {
	report := &model.QaReport{}
	if s.llmKey == "" {
		return report
	}
	var covSum float64
	var covN int
	for i := range summary.SegResults {
		sr := &summary.SegResults[i]
		qa, err := s.auditSegmentLLM(ctx, sr.Seg, sr.Questions, sr.Kps)
		if err != nil {
			s.logger.Warn("qa segment failed", zap.Error(err))
			continue
		}
		// 有遗漏 → 补充拆解 + 合并 + 重检（提高拆题质量）
		if len(qa.MissingQuestions) > 0 || len(qa.MissingKnowledgePoints) > 0 {
			missing := append(append([]string{}, qa.MissingQuestions...), qa.MissingKnowledgePoints...)
			addedQ, addedK, rerr := s.repairExtractionLLM(ctx, sr.Seg, subject, lessons, sr.Questions, sr.Kps, missing)
			if rerr == nil && (len(addedQ) > 0 || len(addedK) > 0) {
				summary.Repairs++ // 计入一次质检修复
				sr.Questions = mergeQuestions(sr.Questions, addedQ)
				sr.Kps = mergeKnowledge(sr.Kps, addedK)
				s.logger.Info("qa repair extraction",
					zap.Int("segment", i), zap.Int("added_questions", len(addedQ)), zap.Int("added_kps", len(addedK)))
				// 重检该段，反映修复后质量
				if qa2, err2 := s.auditSegmentLLM(ctx, sr.Seg, sr.Questions, sr.Kps); err2 == nil {
					qa = qa2
				}
			}
		}
		// 汇总到报告
		report.MissingQuestions = append(report.MissingQuestions, qa.MissingQuestions...)
		report.MissingKps = append(report.MissingKps, qa.MissingKnowledgePoints...)
		report.ContentErrors = append(report.ContentErrors, qa.Errors...)
		if qa.Coverage > 0 {
			covSum += qa.Coverage
			covN++
		}
	}
	if covN > 0 {
		report.Coverage = covSum / float64(covN)
	}
	return report
}

// repairExtractionLLM 基于质检遗漏项，让 LLM 补充拆解遗漏的题目/知识点（输出与拆解一致的 JSON）。
func (s *IngestionService) repairExtractionLLM(ctx context.Context, seg, subject string, lessons []string, existing []*llmQuestion, existingKps []*knowledgePoint, missing []string) ([]*llmQuestion, []*knowledgePoint, error) {
	var b strings.Builder
	b.WriteString("【原文片段】\n" + seg + "\n\n【已拆解结果】\n")
	for _, q := range existing {
		b.WriteString(fmt.Sprintf("- 题目：%s 答案：%s\n", q.Stem, q.Answer))
	}
	for _, kp := range existingKps {
		b.WriteString(fmt.Sprintf("- 知识点：%s：%s\n", kp.Name, kp.Content))
	}
	b.WriteString("\n【质检发现的遗漏项，请只补充拆解这些项，不要重复已有内容】\n")
	for _, m := range missing {
		b.WriteString("- " + m + "\n")
	}
	system := structureExtractionPrompt(subject, lessons) + "\n\n本次为【补充拆解】：只输出遗漏项对应的题目/知识点，questions 和 knowledge_points 可只含新增项，字段格式同前。"
	content, err := s.callExtractLLM(ctx, system, b.String())
	if err != nil {
		return nil, nil, err
	}
	out, err := parseExtraction(content)
	if err != nil {
		return nil, nil, err
	}
	return out.Questions, out.KnowledgePoints, nil
}

// qaLessonsForPrompt 取该学科（含通用）的历史质检经验，注入拆题提示词。
func (s *IngestionService) qaLessonsForPrompt(ctx context.Context, subject string) []string {
	if s.llmKey == "" {
		return nil
	}
	lessons, err := s.repo.ListQaLessonsBySubject(ctx, subject, 30)
	if err != nil || len(lessons) == 0 {
		return nil
	}
	// 倒序（最新在前），提示词按正序展示更自然
	var texts []string
	for i := len(lessons) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lessons[i].Lesson); t != "" {
			texts = append(texts, t)
		}
	}
	return texts
}

// distillQaLessons 质检发现问题时，把该次发现蒸馏成拆题提示词改进建议并入库（跨文档积累）。
// 干净任务（无漏拆/无错误）不产经验——没有信号就不污染提示词。
func (s *IngestionService) distillQaLessons(ctx context.Context, task *model.IngestionTask, subject string, report *model.QaReport) {
	if report == nil || s.llmKey == "" {
		return
	}
	if len(report.MissingQuestions) == 0 && len(report.MissingKps) == 0 && len(report.ContentErrors) == 0 {
		return
	}
	lessons, err := s.distillLessonsLLM(ctx, subject, report)
	if err != nil {
		s.logger.Warn("distill lessons failed", zap.Error(err))
		return
	}
	subj := subject
	if subj == "" {
		subj = "通用"
	}
	for _, l := range lessons {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if err := s.repo.AddQaLesson(ctx, &model.QaLesson{Subject: subj, Lesson: strings.TrimSpace(l), SourceTask: task.ID}); err != nil {
			s.logger.Warn("add qa lesson failed", zap.Error(err))
		}
	}
}

// distillLessonsLLM 把一次质检发现总结成简洁的拆题改进建议（指令式）。
func (s *IngestionService) distillLessonsLLM(ctx context.Context, subject string, report *model.QaReport) ([]string, error) {
	system := `你是拆题提示词优化师。根据一次教材拆解的质检发现，总结 2-4 条针对拆题模型的简洁改进建议（每条一句话，指令式：以"注意""务必""不要""确保"等开头）。只输出 JSON：{"lessons":["..."]}`
	var b strings.Builder
	b.WriteString("【学科】" + subject + "\n")
	b.WriteString("【漏拆题目】\n")
	for _, m := range report.MissingQuestions {
		b.WriteString("- " + m + "\n")
	}
	b.WriteString("【漏拆知识点】\n")
	for _, m := range report.MissingKps {
		b.WriteString("- " + m + "\n")
	}
	b.WriteString("【内容错误/幻觉】\n")
	for _, e := range report.ContentErrors {
		b.WriteString(fmt.Sprintf("- %s：%s\n", e.Item, e.Issue))
	}
	content, err := s.callExtractLLM(ctx, system, b.String())
	if err != nil {
		return nil, err
	}
	var raw struct {
		Lessons []string `json:"lessons"`
	}
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		return nil, err
	}
	return raw.Lessons, nil
}

// mergeQuestions 合并题目并去重（按题干精确匹配）。
func mergeQuestions(existing, added []*llmQuestion) []*llmQuestion {
	seen := map[string]bool{}
	out := existing
	for _, q := range existing {
		if k := strings.TrimSpace(q.Stem); k != "" {
			seen[k] = true
		}
	}
	for _, q := range added {
		k := strings.TrimSpace(q.Stem)
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, q)
		}
	}
	return out
}

// mergeKnowledge 合并知识点并去重（按名称精确匹配）。
func mergeKnowledge(existing, added []*knowledgePoint) []*knowledgePoint {
	seen := map[string]bool{}
	out := existing
	for _, kp := range existing {
		if k := strings.TrimSpace(kp.Name); k != "" {
			seen[k] = true
		}
	}
	for _, kp := range added {
		k := strings.TrimSpace(kp.Name)
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, kp)
		}
	}
	return out
}

// runQAAudit 质检补充：第3层 PDF 抽样视觉复核（deepseek-flash 视觉模型），合并进已传入的报告。
// 质检失败不阻塞入库（只记日志）。
func (s *IngestionService) runQAAudit(ctx context.Context, task *model.IngestionTask, localPath, markdown string, report *model.QaReport) {
	if s.llmKey == "" || report == nil {
		return
	}
	if strings.EqualFold(filepath.Ext(task.FileName), ".pdf") {
		report.VisualChecks = s.visualSampleCheck(ctx, task, localPath, markdown)
	}
}

// auditSegmentLLM 质检 LLM：对照原文片段与拆解结果，检查漏拆/内容错误/幻觉，输出 JSON。
func (s *IngestionService) auditSegmentLLM(ctx context.Context, seg string, questions []*llmQuestion, kps []*knowledgePoint) (*segmentQA, error) {
	system := `你是教育内容质检员。给定【教材原文片段】和【模型拆解结果】，逐项检查：
1. 原文存在但拆解遗漏的题目（列出题干或题号）
2. 原文存在但拆解遗漏的知识点（列出名称）
3. 拆解与原文不一致之处（答案/数字/公式/表述错误）或原文没有的幻觉内容
coverage 为 0~1，表示拆解覆盖原文内容的比例。
只输出 JSON：{"missing_questions":[],"missing_knowledge_points":[],"errors":[{"item":"","issue":""}],"coverage":0.9}`
	var b strings.Builder
	b.WriteString("【教材原文片段】\n" + seg + "\n\n【模型拆解结果】\n")
	for _, q := range questions {
		b.WriteString(fmt.Sprintf("- 题目：%s 答案：%s\n", q.Stem, q.Answer))
	}
	for _, kp := range kps {
		b.WriteString(fmt.Sprintf("- 知识点：%s：%s\n", kp.Name, kp.Content))
	}
	if len(questions) == 0 && len(kps) == 0 {
		b.WriteString("（无拆解结果）\n")
	}
	content, err := s.callExtractLLM(ctx, system, b.String())
	if err != nil {
		return nil, err
	}
	return parseSegmentQA(content)
}

// parseSegmentQA 解析质检 JSON（字段类型容错）。
func parseSegmentQA(content string) (*segmentQA, error) {
	var out segmentQA
	if err := json.Unmarshal([]byte(content), &out); err == nil {
		return &out, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		return nil, fmt.Errorf("qa json parse: %w", err)
	}
	if v, ok := raw["missing_questions"]; ok {
		_ = json.Unmarshal(v, &out.MissingQuestions)
	}
	if v, ok := raw["missing_knowledge_points"]; ok {
		_ = json.Unmarshal(v, &out.MissingKnowledgePoints)
	}
	if v, ok := raw["errors"]; ok {
		_ = json.Unmarshal(v, &out.Errors)
	}
	if v, ok := raw["coverage"]; ok {
		s := strings.TrimSpace(strings.Trim(string(v), `"`))
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			out.Coverage = f
		}
	}
	return &out, nil
}

// visualSampleCheck 抽样视觉复核：抽首/中/尾 2-3 页，pdftoppm 转图后视觉模型对照原页图片与解析文本。
func (s *IngestionService) visualSampleCheck(ctx context.Context, task *model.IngestionTask, localPath, markdown string) []model.QaVisualCheck {
	if localPath == "" || s.ossUpload == nil || s.llmKey == "" {
		return nil
	}
	pageCount, err := pdfPageCount(localPath)
	if err != nil || pageCount <= 0 {
		s.logger.Warn("qa pdf page count failed", zap.String("file", task.FileName), zap.Error(err))
		return nil
	}
	// 抽样页：首/中/尾（去重、越界剔除）
	pages := []int{1, (pageCount + 1) / 2, pageCount}
	seen := map[int]bool{}
	var sample []int
	for _, p := range pages {
		if p >= 1 && p <= pageCount && !seen[p] {
			seen[p] = true
			sample = append(sample, p)
		}
	}
	var checks []model.QaVisualCheck
	for _, p := range sample {
		imgPath, dir, err := renderPDFPage(localPath, p)
		if err != nil {
			s.logger.Warn("qa render page failed", zap.Int("page", p), zap.Error(err))
			continue
		}
		defer os.RemoveAll(dir)
		imgURL, err := s.ossUpload("ingest-qa/"+filepath.Base(imgPath), imgPath)
		if err != nil {
			s.logger.Warn("qa upload page failed", zap.Int("page", p), zap.Error(err))
			continue
		}
		checks = append(checks, s.visionVerifyPage(ctx, p, imgURL, markdown))
	}
	return checks
}

// visionVerifyPage 视觉模型对照原页图片与全量解析文本，判断是否完整一致。
func (s *IngestionService) visionVerifyPage(ctx context.Context, page int, imgURL, markdown string) model.QaVisualCheck {
	check := model.QaVisualCheck{Page: page}
	prompt := fmt.Sprintf("这是原文档第 %d 页的图片。下面是系统对该文档的解析文本（可能截断）。请检查本页的题目/知识点/公式/表格是否被解析文本完整覆盖？有无遗漏或错误？只输出 JSON：{\"pass\":true/false,\"issues\":[],\"note\":\"简短结论\"}。\n\n【解析文本】\n%s", page, truncate(markdown, 12000))
	body, _ := json.Marshal(map[string]any{
		"model": s.llmModel,
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": prompt},
				{"type": "image_url", "image_url": map[string]string{"url": imgURL}},
			},
		}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.llmBase+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		check.Note = "request err: " + err.Error()
		return check
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.llmKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		check.Note = "call err: " + err.Error()
		return check
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		check.Note = "read err: " + err.Error()
		return check
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(b, &r); err != nil || len(r.Choices) == 0 {
		check.Note = "unmarshal err: " + truncate(string(b), 200)
		return check
	}
	check.Note = r.Choices[0].Message.Content
	// 提取 pass
	check.Pass = strings.Contains(r.Choices[0].Message.Content, "\"pass\":true") ||
		strings.Contains(r.Choices[0].Message.Content, `"pass": true`)
	return check
}

// pdfPageCount 用 pdfinfo 获取 PDF 页数。
func pdfPageCount(pdfPath string) (int, error) {
	out, err := exec.Command("pdfinfo", pdfPath).Output()
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "Pages:") {
			f := strings.Fields(t)
			if len(f) >= 2 {
				return strconv.Atoi(f[1])
			}
		}
	}
	return 0, fmt.Errorf("pdfinfo: Pages not found")
}

// renderPDFPage 用 pdftoppm 渲染指定页为 PNG，返回图片路径与临时目录（调用方负责 RemoveAll）。
func renderPDFPage(pdfPath string, page int) (string, string, error) {
	dir, err := os.MkdirTemp("", "qa-page-*")
	if err != nil {
		return "", "", err
	}
	out := filepath.Join(dir, "page")
	cmd := exec.Command("pdftoppm", "-png", "-f", strconv.Itoa(page), "-l", strconv.Itoa(page), pdfPath, out)
	if err := cmd.Run(); err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	matches, _ := filepath.Glob(out + "-*.png")
	if len(matches) == 0 {
		os.RemoveAll(dir)
		return "", "", fmt.Errorf("no page image rendered")
	}
	return matches[0], dir, nil
}
