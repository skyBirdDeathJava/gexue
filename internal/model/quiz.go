// 模拟测试（Agent 对话式）数据模型。
// 见 docs/AGENT-SOLUTION.md 第 6 节：会话状态机 + 题目 + 答题记录 + 对话轮次。
package model

import (
	"encoding/json"
	"time"
)

// 会话状态机（idle / awaiting_params / awaiting_answer / finished）
const (
	SessionStateIdle           = "idle"
	SessionStateAwaitingParams = "awaiting_params"
	SessionStateAwaitingAnswer = "awaiting_answer"
	SessionStateFinished       = "finished"
)

// 出题题型（跨学科共享枚举，各学科用其子集，与拆题提示词保持一致；见 structureExtractionPrompt）
const (
	QTypeSelect = "select" // 选择题
	QTypeFill   = "fill"   // 填空题/默写
	QTypeApply  = "apply"  // 应用题/解决问题
	QTypeMixed  = "mixed"  // 混合（默认兜底）
	// 数学
	QTypeCalc     = "calc"     // 计算（口算/竖式/脱式/简便运算）
	QTypeJudge    = "judge"    // 判断题
	QTypeMatch    = "match"    // 连线/搭配
	QTypeGeometry = "geometry" // 几何图形（求周长/面积/体积/角）
	QTypeUnit     = "unit"     // 单位换算
	QTypePattern  = "pattern"  // 找规律
	// 语文
	QTypeDictation = "dictation" // 看拼音写词语/听写
	QTypeCorrect   = "correct"   // 病句修改/改错
	QTypeTransform = "transform" // 句式转换/仿写/扩缩句
	QTypeReading   = "reading"   // 阅读理解
	QTypeRecite    = "recite"    // 古诗默写/背诵
	QTypeEssay     = "essay"     // 作文/看图写话
	// 英语
	QTypeListen    = "listen"    // 听力
	QTypeArrange   = "arrange"   // 连词成句/排序
	QTypeRead      = "read"      // 阅读理解
	QTypeTranslate = "translate" // 翻译/中英互译
	QTypeWrite     = "write"     // 写作/仿写
)

// PracticeSession 模拟测试会话（聊天式，带状态机）。
// 必须绑定 kb_id：严格限定检索范围；未选知识库时 AI 主动提示。
type PracticeSession struct {
	ID             uint      `gorm:"primaryKey" json:"id"`
	UserID         uint      `gorm:"index" json:"user_id"`
	KbID           uint      `gorm:"index" json:"kb_id"`
	State          string    `gorm:"size:24;default:idle" json:"state"` // idle/awaiting_params/awaiting_answer/finished
	LastQuestionID *uint     `json:"last_question_id"`                  // 当前正在做的题（nil=暂无题目）
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`

	LastQuestion *Question `gorm:"foreignKey:LastQuestionID" json:"last_question,omitempty"`
}

// Question 题目（AI 出题落库，供回看/错题复用）。
type Question struct {
	ID             uint            `gorm:"primaryKey" json:"id"`
	SessionID      uint            `gorm:"index" json:"session_id"`
	KbID           uint            `gorm:"index" json:"kb_id"`
	QType          string          `gorm:"column:qtype;size:16" json:"qtype"`                                // 题型枚举见本文件 const 块（跨学科）
	KnowledgePoint string          `gorm:"column:knowledge_point;size:128" json:"knowledge_point,omitempty"` // 出题知识点（推题用）
	Stem           string          `gorm:"type:text" json:"stem"`
	Options        json.RawMessage `gorm:"type:jsonb" json:"options,omitempty"`
	Answer         string          `gorm:"type:text" json:"answer,omitempty"`
	Analysis       string          `gorm:"type:text" json:"analysis,omitempty"`
	Difficulty     int             `json:"difficulty"`
	Source         string          `gorm:"size:8;default:ai" json:"source"`
	ImageURL       string          `gorm:"column:image_url;size:512;default:''" json:"image_url,omitempty"` // 如图题携带的图片
	CreatedAt      time.Time       `json:"created_at"`
}

// AnswerRecord 答题记录（判分结果 → 学情统计来源）。
type AnswerRecord struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	UserID     uint      `gorm:"index" json:"user_id"`
	SessionID  uint      `gorm:"index" json:"session_id"`
	QuestionID uint      `gorm:"index" json:"question_id"`
	Answer     string    `gorm:"type:text" json:"answer"`              // 文本答案
	ImageUrl   string    `gorm:"type:text" json:"image_url,omitempty"` // 图片答案 URL
	IsCorrect  bool      `json:"is_correct"`
	CreatedAt  time.Time `json:"created_at"`
}

// ChatTurn 对话轮次（包含 Agent 工具调用日志）
// 结构：用户消息 + Agent 决策（意图） + 工具调用日志 + 最终回复
type ChatTurn struct {
	ID        uint   `gorm:"primaryKey" json:"id"`
	SessionID uint   `gorm:"index" json:"session_id"`
	TurnID    uint   `gorm:"index" json:"turn_id"` // 一轮对话 id：用户提问 + AI 回答共享（会话窗口内一轮）
	Role      string `gorm:"size:16" json:"role"`  // user / assistant
	Content   string `gorm:"type:text" json:"content"`
	// Agent 决策字段
	Intent      string          `gorm:"size:32" json:"intent,omitempty"`                              // generate / answer / followup / help / summarize / chitchat
	ToolCalls   json.RawMessage `gorm:"type:jsonb" json:"tool_calls,omitempty"`                       // 调用的工具及参数
	ToolResults json.RawMessage `gorm:"type:jsonb" json:"tool_results,omitempty"`                     // 工具执行结果摘要
	Frames      json.RawMessage `gorm:"type:jsonb" json:"frames,omitempty"`                           // SSE 帧列表（题目、判分、追问等）
	TokensUsed  int             `gorm:"column:tokens_used;default:0" json:"tokens_used"`              // 该轮模型调用消耗的 token（assistant 行累计）
	TraceID     string          `gorm:"column:trace_id;size:64;default:''" json:"trace_id,omitempty"` // 一轮对话的链路追踪 ID（可对应 CozeLoop 仪表盘）
	CreatedAt   time.Time       `json:"created_at"`
}

// SessionSummary 会话列表项（对话历史侧栏）。
type SessionSummary struct {
	ID           uint      `json:"id"`
	KbID         uint      `json:"kb_id"`
	State        string    `json:"state"`
	Title        string    `json:"title"`
	MessageCount int       `json:"message_count"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	KbName       string    `json:"kb_name"`
	GradeName    string    `json:"grade_name,omitempty"`
	SubjectName  string    `json:"subject_name,omitempty"`
}
