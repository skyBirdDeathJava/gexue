package repo

import (
	"context"
	"time"

	"gexue/internal/model"
)

// 文档入库任务（异步流水线状态机）查询/更新。

func (r *KnowledgeRepo) CreateIngestionTask(ctx context.Context, t *model.IngestionTask) error {
	return r.db.WithContext(ctx).Create(t).Error
}

func (r *KnowledgeRepo) GetIngestionTask(ctx context.Context, id uint) (*model.IngestionTask, error) {
	var t model.IngestionTask
	if err := r.db.WithContext(ctx).First(&t, id).Error; err != nil {
		return nil, err
	}
	return &t, nil
}

// UpdateIngestionTask 更新状态 + 错误信息（errMsg 为空则不清空旧值；传 nil 保持）。
func (r *KnowledgeRepo) UpdateIngestionTask(ctx context.Context, id uint, status string, errMsg *string) error {
	updates := map[string]any{"status": status}
	if errMsg != nil {
		updates["error_msg"] = *errMsg
	}
	return r.db.WithContext(ctx).Model(&model.IngestionTask{}).Where("id = ?", id).Updates(updates).Error
}

func (r *KnowledgeRepo) ListIngestionTasksByKb(ctx context.Context, kbID uint) ([]*model.IngestionTask, error) {
	var ts []*model.IngestionTask
	if err := r.db.WithContext(ctx).Where("kb_id = ?", kbID).Order("id DESC").Find(&ts).Error; err != nil {
		return nil, err
	}
	return ts, nil
}

// UpdateIngestionProgress 更新任务进度：状态 + 可选 错误/详情/解析结果/拆题结果/开始/结束时间（"" 或 nil 保持不变）。
func (r *KnowledgeRepo) UpdateIngestionProgress(ctx context.Context, id uint, status string, errMsg *string, detail, parseResult, extractResult string, startedAt, finishedAt *time.Time) error {
	updates := map[string]any{"status": status}
	if errMsg != nil {
		updates["error_msg"] = *errMsg
	}
	if detail != "" {
		updates["detail"] = detail
	}
	if parseResult != "" {
		updates["parse_result"] = parseResult
	}
	if extractResult != "" {
		updates["extract_result"] = extractResult
	}
	if startedAt != nil {
		updates["started_at"] = *startedAt
	}
	if finishedAt != nil {
		updates["finished_at"] = *finishedAt
	}
	return r.db.WithContext(ctx).Model(&model.IngestionTask{}).Where("id = ?", id).Updates(updates).Error
}

// ListAllIngestionTasks 后台仪表盘：全量任务（join 知识库名 + 上传用户手机号），倒序限条数。
// 排除 parse_result/extract_result 大字段（列表只返回摘要，展开详情时按 id 单独拉）。
func (r *KnowledgeRepo) ListAllIngestionTasks(ctx context.Context, limit int) ([]model.AdminIngestionTask, error) {
	if limit <= 0 {
		limit = 100
	}
	var out []model.AdminIngestionTask
	err := r.db.WithContext(ctx).Model(&model.IngestionTask{}).
		Select("ingestion_tasks.id, ingestion_tasks.user_id, ingestion_tasks.kb_id, ingestion_tasks.file_name, ingestion_tasks.oss_url, ingestion_tasks.status, ingestion_tasks.error_msg, ingestion_tasks.detail, ingestion_tasks.started_at, ingestion_tasks.finished_at, ingestion_tasks.created_at, ingestion_tasks.updated_at, knowledge_bases.name AS kb_name, users.phone AS user_phone").
		Joins("LEFT JOIN knowledge_bases ON knowledge_bases.id = ingestion_tasks.kb_id").
		Joins("LEFT JOIN users ON users.id = ingestion_tasks.user_id").
		Order("ingestion_tasks.id DESC").
		Limit(limit).
		Scan(&out).Error
	return out, err
}

// UpdateIngestionQa 更新质检报告（qa_result）。
func (r *KnowledgeRepo) UpdateIngestionQa(ctx context.Context, id uint, qaResult string) error {
	return r.db.WithContext(ctx).Model(&model.IngestionTask{}).Where("id = ?", id).Update("qa_result", qaResult).Error
}

// AddQaLesson 新增一条质检经验教训。
func (r *KnowledgeRepo) AddQaLesson(ctx context.Context, lesson *model.QaLesson) error {
	return r.db.WithContext(ctx).Create(lesson).Error
}

// ListQaLessonsBySubject 取某学科（含通用）的最新质检经验，倒序限条数，供注入拆题提示词。
func (r *KnowledgeRepo) ListQaLessonsBySubject(ctx context.Context, subject string, limit int) ([]model.QaLesson, error) {
	if limit <= 0 {
		limit = 30
	}
	var out []model.QaLesson
	err := r.db.WithContext(ctx).Model(&model.QaLesson{}).
		Where("subject IN ?", []string{subject, "通用"}).
		Order("id DESC").
		Limit(limit).
		Find(&out).Error
	return out, err
}

// ListNonTerminalIngestionTasks 未到终态（pending/parsing/extracting/embedding）的任务，供启动对账重新入队。
func (r *KnowledgeRepo) ListNonTerminalIngestionTasks(ctx context.Context) ([]model.IngestionTask, error) {
	var ts []model.IngestionTask
	if err := r.db.WithContext(ctx).
		Where("status IN ?", []string{"pending", "parsing", "extracting", "embedding"}).
		Order("id ASC").
		Find(&ts).Error; err != nil {
		return nil, err
	}
	return ts, nil
}
