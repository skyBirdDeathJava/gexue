package repo

import (
	"context"
	"errors"
	"strings"

	"github.com/pgvector/pgvector-go"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gexue/internal/model"
)

// KnowledgeRepo 知识库 / 知识点 / 分块。
// 所有查询严格按 user_id（通过 KnowledgeBase）与 kb_id 隔离。
type KnowledgeRepo struct{ db *gorm.DB }

func NewKnowledgeRepo(db *gorm.DB) *KnowledgeRepo { return &KnowledgeRepo{db: db} }

// ---- 知识库 ----

func (r *KnowledgeRepo) CreateBase(ctx context.Context, kb *model.KnowledgeBase) error {
	return r.db.WithContext(ctx).Create(kb).Error
}

func (r *KnowledgeRepo) ListBases(ctx context.Context, userID uint) ([]model.KnowledgeBase, error) {
	var kbs []model.KnowledgeBase
	err := r.db.WithContext(ctx).
		Where("user_id = ?", userID).
		Preload("Subject").Preload("Grade").
		Order("created_at DESC").
		Find(&kbs).Error
	return kbs, err
}

// GetBase 校验知识库归属后返回。
func (r *KnowledgeRepo) GetBase(ctx context.Context, userID, kbID uint) (*model.KnowledgeBase, error) {
	var kb model.KnowledgeBase
	err := r.db.WithContext(ctx).Where("id = ? AND user_id = ?", kbID, userID).First(&kb).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &kb, nil
}

// GetBaseWithMeta 校验知识库归属后返回（Preload 年级/学科，供 Agent prompt 注入）。
func (r *KnowledgeRepo) GetBaseWithMeta(ctx context.Context, userID, kbID uint) (*model.KnowledgeBase, error) {
	var kb model.KnowledgeBase
	err := r.db.WithContext(ctx).
		Preload("Subject").Preload("Grade").
		Where("id = ? AND user_id = ?", kbID, userID).
		First(&kb).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &kb, nil
}

// ListGrades 年级表（seed 预置 1-6）。
func (r *KnowledgeRepo) ListGrades(ctx context.Context) ([]model.Grade, error) {
	var gs []model.Grade
	err := r.db.WithContext(ctx).Order("code").Find(&gs).Error
	return gs, err
}

// ListSubjects 学科表（seed 预置 语/数/英）。
func (r *KnowledgeRepo) ListSubjects(ctx context.Context) ([]model.Subject, error) {
	var ss []model.Subject
	err := r.db.WithContext(ctx).Order("id").Find(&ss).Error
	return ss, err
}

// DeleteBase 删除知识库（级联知识点+分块）。
func (r *KnowledgeRepo) DeleteBase(ctx context.Context, userID, kbID uint) error {
	if _, err := r.GetBase(ctx, userID, kbID); err != nil {
		return err
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("kb_id = ?", kbID).Delete(&model.KnowledgeChunk{}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", kbID).Delete(&model.KnowledgeBase{}).Error
	})
}

// ---- 分块 ----

// SaveChunks 批量写分块（事务）。
func (r *KnowledgeRepo) SaveChunks(ctx context.Context, chunks []model.KnowledgeChunk) error {
	if len(chunks) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Create(&chunks).Error
}

// UpdateChunkParent 更新 image chunk 的 parent_chunk_id（指向其所在文本 chunk）。
func (r *KnowledgeRepo) UpdateChunkParent(ctx context.Context, chunkID, parentID uint) error {
	return r.db.WithContext(ctx).Model(&model.KnowledgeChunk{}).
		Where("id = ?", chunkID).
		Update("parent_chunk_id", parentID).Error
}

// ListFiles 按 file_name 聚合知识库文档。
func (r *KnowledgeRepo) ListFiles(ctx context.Context, kbID uint) ([]model.KnowledgeFile, error) {
	var files []model.KnowledgeFile
	err := r.db.WithContext(ctx).Model(&model.KnowledgeChunk{}).
		Select("file_name, MAX(oss_url) AS oss_url, COUNT(*) AS chunks_count, MAX(file_size) AS file_size, MAX(source) AS source, MIN(created_at) AS created_at").
		Where("kb_id = ?", kbID).
		Group("file_name").
		Order("created_at DESC").
		Scan(&files).Error
	return files, err
}

// ListChunksByFile 某知识库下指定文件名的全部分块（按 seq 排序，供查看文档入库内容）。
func (r *KnowledgeRepo) ListChunksByFile(ctx context.Context, kbID uint, fileName string) ([]model.KnowledgeChunk, error) {
	var out []model.KnowledgeChunk
	if err := r.db.WithContext(ctx).
		Where("kb_id = ? AND file_name = ?", kbID, fileName).
		Order("seq ASC").
		Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteChunksByFile 删除某知识库下指定文件名的全部分块。
func (r *KnowledgeRepo) DeleteChunksByFile(ctx context.Context, kbID uint, fileName string) error {
	res := r.db.WithContext(ctx).Where("kb_id = ? AND file_name = ?", kbID, fileName).Delete(&model.KnowledgeChunk{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteChunkByID 删除单个 chunk（后台人工清理用，如幻觉/错误内容）。
func (r *KnowledgeRepo) DeleteChunkByID(ctx context.Context, id uint) error {
	res := r.db.WithContext(ctx).Where("id = ?", id).Delete(&model.KnowledgeChunk{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// SearchInKb 库内语义检索（HNSW + 余弦），按 chunk 召回。
//
// 注意：不能写成 Order(gorm.Expr("content_vec <=> ?::vector", vec)) —— GORM 的
// Order() 对含 `<=>`（或 `::` 类型强转）的表达式会静默解析失败，导致 ORDER BY
// 子句被整体丢弃（排序失效、退回主键顺序）。故用 clause.OrderBy 手动注入原始
// ORDER BY 子句，完全绕过 GORM 的表达式解析。
func (r *KnowledgeRepo) SearchInKb(ctx context.Context, kbID uint, vec pgvector.Vector, topK int) ([]model.KnowledgeChunk, error) {
	if topK <= 0 {
		topK = 5
	}
	var chunks []model.KnowledgeChunk
	err := r.db.WithContext(ctx).
		Where("kb_id = ?", kbID).
		Where("content_vec IS NOT NULL").
		Clauses(clause.OrderBy{Expression: clause.Expr{SQL: "content_vec <=> ?::vector", Vars: []interface{}{vec}}}).
		Limit(topK).
		Find(&chunks).Error
	return chunks, err
}

// SearchInKbScored 同 SearchInKb，但额外返回每个 chunk 的余弦距离（监控/评测用）。
func (r *KnowledgeRepo) SearchInKbScored(ctx context.Context, kbID uint, vec pgvector.Vector, topK int) ([]model.ScoredChunk, error) {
	if topK <= 0 {
		topK = 5
	}
	var out []model.ScoredChunk
	err := r.db.WithContext(ctx).
		Model(&model.KnowledgeChunk{}).
		Select("*, content_vec <=> ?::vector AS score", vec).
		Where("kb_id = ?", kbID).
		Where("content_vec IS NOT NULL").
		Clauses(clause.OrderBy{Expression: clause.Expr{SQL: "content_vec <=> ?::vector", Vars: []interface{}{vec}}}).
		Limit(topK).
		Scan(&out).Error
	return out, err
}

// ListChunksForSearch 拉取 kb 内全部分块（仅检索所需字段，不含 content_vec），
// 供 BM25 应用层打分使用。原型阶段库规模小，全量内存计算即可。
func (r *KnowledgeRepo) ListChunksForSearch(ctx context.Context, kbID uint) ([]model.KnowledgeChunk, error) {
	var chunks []model.KnowledgeChunk
	err := r.db.WithContext(ctx).
		Select("id", "kb_id", "content_text", "file_name", "source").
		Where("kb_id = ?", kbID).
		Order("id").
		Find(&chunks).Error
	return chunks, err
}

// CountChunks 统计 kb 内分块数量。BM25 倒排索引缓存以此作为版本号：
// 分块数变化（新增/删除/重写）即视为内容变更，需重建索引。走 kb_id 索引，
// 每次查询一次 COUNT，代价远低于全量重建。
func (r *KnowledgeRepo) CountChunks(ctx context.Context, kbID uint) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.KnowledgeChunk{}).
		Where("kb_id = ?", kbID).
		Count(&count).Error
	return count, err
}

// ---- 检索监控（retrieval_logs / eval） ----

// SaveRetrievalLog 记录一次检索。
func (r *KnowledgeRepo) SaveRetrievalLog(ctx context.Context, log *model.RetrievalLog) error {
	return r.db.WithContext(ctx).Create(log).Error
}

// ListRetrievalLogs 检索日志（倒序限条数；kbID=0 不过滤；query 非空按关键词模糊过滤）。
func (r *KnowledgeRepo) ListRetrievalLogs(ctx context.Context, kbID uint, query string, limit int) ([]model.RetrievalLog, error) {
	if limit <= 0 {
		limit = 50
	}
	q := r.db.WithContext(ctx).Model(&model.RetrievalLog{})
	if kbID > 0 {
		q = q.Where("kb_id = ?", kbID)
	}
	if kw := strings.TrimSpace(query); kw != "" {
		// 同时匹配实际检索词与用户原始输入（Agent 路径 query 是改写后的知识点）
		q = q.Where("query ILIKE ? OR user_query ILIKE ?", "%"+kw+"%", "%"+kw+"%")
	}
	var out []model.RetrievalLog
	err := q.Order("id DESC").Limit(limit).Find(&out).Error
	return out, err
}

// ListEvalCases 某知识库评测集。
func (r *KnowledgeRepo) ListEvalCases(ctx context.Context, kbID uint) ([]model.RetrievalEvalCase, error) {
	q := r.db.WithContext(ctx).Model(&model.RetrievalEvalCase{})
	if kbID > 0 {
		q = q.Where("kb_id = ?", kbID)
	}
	var out []model.RetrievalEvalCase
	err := q.Order("id ASC").Find(&out).Error
	return out, err
}

func (r *KnowledgeRepo) CreateEvalCase(ctx context.Context, c *model.RetrievalEvalCase) error {
	return r.db.WithContext(ctx).Create(c).Error
}

func (r *KnowledgeRepo) DeleteEvalCase(ctx context.Context, id uint) error {
	return r.db.WithContext(ctx).Delete(&model.RetrievalEvalCase{}, id).Error
}

// CreateEvalRun 建评测运行（回填 ID）。
func (r *KnowledgeRepo) CreateEvalRun(ctx context.Context, run *model.RetrievalEvalRun) error {
	return r.db.WithContext(ctx).Create(run).Error
}

// ListEvalRuns 评测运行列表（倒序）。
func (r *KnowledgeRepo) ListEvalRuns(ctx context.Context, kbID uint, limit int) ([]model.RetrievalEvalRun, error) {
	if limit <= 0 {
		limit = 20
	}
	q := r.db.WithContext(ctx).Model(&model.RetrievalEvalRun{})
	if kbID > 0 {
		q = q.Where("kb_id = ?", kbID)
	}
	var out []model.RetrievalEvalRun
	err := q.Order("id DESC").Limit(limit).Find(&out).Error
	return out, err
}

func (r *KnowledgeRepo) GetEvalRun(ctx context.Context, id uint) (*model.RetrievalEvalRun, error) {
	var run model.RetrievalEvalRun
	if err := r.db.WithContext(ctx).First(&run, id).Error; err != nil {
		return nil, err
	}
	return &run, nil
}

// UpdateEvalRunAverages 评测完成后回填运行的平均指标。
func (r *KnowledgeRepo) UpdateEvalRunAverages(ctx context.Context, run *model.RetrievalEvalRun) error {
	return r.db.WithContext(ctx).Model(&model.RetrievalEvalRun{}).
		Where("id = ?", run.ID).
		Updates(map[string]any{
			"avg_precision": run.AvgPrecision,
			"avg_recall":    run.AvgRecall,
			"avg_mrr":       run.AvgMRR,
			"avg_ndcg":      run.AvgNDCG,
		}).Error
}

// SaveEvalResults 批量存单 case 指标。
func (r *KnowledgeRepo) SaveEvalResults(ctx context.Context, results []model.RetrievalEvalResult) error {
	if len(results) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Create(&results).Error
}

// ListEvalResultsByRun 某次运行的全部 case 指标。
func (r *KnowledgeRepo) ListEvalResultsByRun(ctx context.Context, runID uint) ([]model.RetrievalEvalResult, error) {
	var out []model.RetrievalEvalResult
	err := r.db.WithContext(ctx).Where("run_id = ?", runID).Order("id ASC").Find(&out).Error
	return out, err
}
