// Package model GORM 实体。
// 数据模型见 docs/KNOWLEDGE-BASE-SOLUTION.md 第 4 节（v2：多知识库 + 用户/年级表 + 分块）。
package model

import (
	"time"

	"github.com/pgvector/pgvector-go"
)

// EmbeddingDim 向量维度，必须与配置 embedding.dim 及迁移列 vector(N) 一致。
// 当前为 DashScope text-embedding-v3 显式指定维度 512。
const EmbeddingDim = 512

// User 家长/用户（登录主体，手机号验证码，首次自动注册）
type User struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Phone     string    `gorm:"uniqueIndex;size:16" json:"phone"`
	CreatedAt time.Time `json:"created_at"`
}

// Grade 年级表（1-6）
type Grade struct {
	ID   uint   `gorm:"primaryKey" json:"id"`
	Code int    `gorm:"uniqueIndex" json:"code"` // 1-6
	Name string `gorm:"size:16" json:"name"`     // 一年级...六年级
}

// Subject 学科（种子数据预置：yuwen / math / english）
type Subject struct {
	ID   uint   `gorm:"primaryKey" json:"id"`
	Code string `gorm:"uniqueIndex;size:16" json:"code"`
	Name string `gorm:"size:32" json:"name"`
}

// KnowledgeBase 知识库（用户维度，按 年级+学科 组织；用户可建多个）
type KnowledgeBase struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	UserID      uint      `gorm:"index" json:"user_id"`
	Name        string    `gorm:"size:64" json:"name"`
	SubjectID   uint      `gorm:"index" json:"subject_id"`
	GradeID     uint      `gorm:"index" json:"grade_id"`
	Description string    `gorm:"column:description;size:256" json:"description"`
	CreatedAt   time.Time `json:"created_at"`

	Subject *Subject `gorm:"foreignKey:SubjectID" json:"subject,omitempty"`
	Grade   *Grade   `gorm:"foreignKey:GradeID" json:"grade,omitempty"`
}

// KnowledgeChunk 知识库下的分块（核心表，检索单位；text 或 image）
// v2: 用户无需管理知识点树，直接上传文档自动分块
// 图片行（ContentType=image）：image_url 指向 OSS 图，caption 为图注/相邻文本，parent_chunk_id 关联所在文本 chunk
type KnowledgeChunk struct {
	ID          uint            `gorm:"primaryKey" json:"id"`
	KbID        uint            `gorm:"index" json:"kb_id"`
	Seq         int             `gorm:"index" json:"seq"` // 块内顺序
	ContentText string          `gorm:"type:text" json:"content_text"`
	ContentVec  pgvector.Vector `gorm:"type:vector(512)" json:"-"`
	Source      string          `gorm:"size:32;default:manual" json:"source"`             // manual / upload / ocr / mineru
	FileName    string          `gorm:"size:256;default:''" json:"file_name,omitempty"`   // 来源文件名
	FileSize    int64           `gorm:"default:0" json:"file_size,omitempty"`             // 原始文件字节数
	OSSUrl      string          `gorm:"type:text;default:''" json:"oss_url,omitempty"`    // 原始文件 OSS URL
	ContentType string          `gorm:"column:content_type;size:16;default:text" json:"content_type"` // text / image / question / knowledge
	ImageURL    string          `gorm:"column:image_url;type:text;default:''" json:"image_url,omitempty"` // 图片 OSS 公网 URL（图片行）
	Caption     string          `gorm:"type:text" json:"caption,omitempty"`                // 图注/相邻文本（图片行的检索文本）
	ParentChunkID *uint         `gorm:"column:parent_chunk_id;index" json:"parent_chunk_id,omitempty"` // 图片关联的文本 chunk
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// IngestionTask 文档入库任务（异步流水线状态机）
type IngestionTask struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	UserID     uint      `gorm:"index" json:"user_id"`
	KbID       uint      `gorm:"index" json:"kb_id"`
	FileName   string    `gorm:"size:256" json:"file_name"`
	OSSUrl     string    `gorm:"type:text" json:"oss_url,omitempty"`         // 原始文件 OSS URL
	Status     string    `gorm:"size:16;default:pending" json:"status"`     // pending/parsing/extracting/embedding/done/failed
	ErrorMsg   string    `gorm:"type:text" json:"error_msg,omitempty"`      // 失败原因
	Detail     string    `gorm:"type:text" json:"detail,omitempty"`         // 各阶段计数与耗时（JSON，见 IngestionDetail）
	ParseResult  string  `gorm:"type:text" json:"parse_result,omitempty"`   // MinerU/视觉解析出的 Markdown（大字段，列表接口排除）
	ExtractResult string `gorm:"type:text" json:"extract_result,omitempty"` // 拆题 LLM 输出的原始 JSON（大字段，列表接口排除）
	QaResult   string    `gorm:"type:text" json:"qa_result,omitempty"`      // 质检报告（JSON，见 QaReport）
	StartedAt  *time.Time `json:"started_at,omitempty"`                     // 工人开始处理时间
	FinishedAt *time.Time `json:"finished_at,omitempty"`                    // done/failed 时间
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// QaLesson 质检经验教训（跨文档积累，注入后续拆题提示词，让提示词越来越健壮）。
type QaLesson struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	Subject    string    `gorm:"size:32;index" json:"subject"` // 数学/语文/英语/通用
	Lesson     string    `gorm:"type:text" json:"lesson"`      // 提示词改进建议/易错点
	SourceTask uint      `gorm:"index" json:"source_task_id,omitempty"` // 来源任务
	CreatedAt  time.Time `json:"created_at"`
}

// QaReport 质检报告（序列化后存于 IngestionTask.QaResult）。
type QaReport struct {
	Verified         bool            `json:"verified"`                        // 是否完成质检
	Coverage         float64         `json:"coverage"`                        // 0-1 覆盖率（质检 LLM 估计）
	MissingQuestions []string        `json:"missing_questions,omitempty"`     // 漏拆的题目（题干/题号）
	MissingKps       []string        `json:"missing_knowledge_points,omitempty"` // 漏拆的知识点（名称）
	ContentErrors    []QaIssue       `json:"content_errors,omitempty"`        // 内容错误/幻觉
	VisualChecks     []QaVisualCheck `json:"visual_checks,omitempty"`         // 抽样视觉复核结果
}

// QaIssue 质检发现的一条内容问题。
type QaIssue struct {
	Item  string `json:"item"`
	Issue string `json:"issue"`
}

// QaVisualCheck 抽样视觉复核（视觉模型对照原页图片与解析文本）。
type QaVisualCheck struct {
	Page int    `json:"page"`
	Pass bool   `json:"pass"`
	Note string `json:"note"`
}

// IngestionDetail 入库任务各阶段计数与耗时（序列化后存于 IngestionTask.Detail）。
type IngestionDetail struct {
	ParsingMs       int64 `json:"parsing_ms,omitempty"`        // MinerU 解析耗时 ms
	Images          int   `json:"images,omitempty"`            // 解析出的图片数（image chunk）
	Segments        int   `json:"segments,omitempty"`          // 拆题分段数
	Questions       int   `json:"questions,omitempty"`         // 拆出题目数
	KnowledgePoints int   `json:"knowledge_points,omitempty"`  // 知识点数
	Repairs         int   `json:"repairs,omitempty"`           // 自修复重试次数
	Chunks          int   `json:"chunks,omitempty"`            // 最终入库 chunk 数
	ExtractingMs    int64 `json:"extracting_ms,omitempty"`     // 拆题耗时 ms
	EmbeddingMs     int64 `json:"embedding_ms,omitempty"`      // 向量化耗时 ms
}

// AdminIngestionTask 后台仪表盘任务视图（带知识库名 + 上传用户手机号）。
type AdminIngestionTask struct {
	IngestionTask
	KbName    string `json:"kb_name"`
	UserPhone string `json:"user_phone"`
}

// KnowledgeFile 知识库下按文件名聚合的文档（多条 chunk 同源文件）。
type KnowledgeFile struct {
	FileName    string    `json:"file_name"`
	OSSUrl      string    `json:"oss_url,omitempty"`
	ChunksCount int64     `json:"chunks_count"`
	FileSize    int64     `json:"file_size"`
	Source      string    `json:"source"`
	CreatedAt   time.Time `json:"created_at"`
}
