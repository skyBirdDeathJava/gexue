package service

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"gexue/internal/agent"
	"gexue/internal/model"
	"gexue/internal/repo"
)

// AgentAdmin Agent 自定义平台：CRUD + 校验 + 工具清单 + 缓存失效（即时生效）。
type AgentAdmin struct {
	repo  *repo.AgentRepo
	agent *agent.Agent // 工具清单 + 缓存失效
	log   *zap.Logger
}

func NewAgentAdmin(r *repo.AgentRepo, ag *agent.Agent, log *zap.Logger) *AgentAdmin {
	return &AgentAdmin{repo: r, agent: ag, log: log}
}

// AgentInput 平台新建/编辑入参。
type AgentInput struct {
	Name          string   `json:"name"`
	AgentType     string   `json:"agent_type"` // router / expert
	Role          string   `json:"role"`       // 专家：generate/answer/followup/help/summarize
	Description   string   `json:"description"`
	Prompt        string   `json:"prompt"`
	SubjectID     uint     `json:"subject_id"`
	GradeID       uint     `json:"grade_id"`
	ParentID      *uint    `json:"parent_id"` // 专家→路由
	BindTools     []string `json:"bindtools"`
	MaxIterations int      `json:"max_iterations"`
	Status        int      `json:"status"` // 1 启用 / 0 停用
}

// Tools 可用工具清单（平台勾选技能）。
func (s *AgentAdmin) Tools(ctx context.Context) []model.AgentTool {
	if s.agent == nil {
		return nil
	}
	return s.agent.AgentTools()
}

// List 某作用域全部 agent（含停用；subject/grade 为 0 不过滤）。
func (s *AgentAdmin) List(ctx context.Context, subjectID, gradeID uint) ([]*model.Agent, error) {
	return s.repo.ListAllByScope(ctx, subjectID, gradeID)
}

func (s *AgentAdmin) Get(ctx context.Context, id uint) (*model.Agent, error) {
	return s.repo.GetAgent(ctx, id)
}

// Create 新建（校验 + 填学科/年级名 + 落库）。新作用域懒构建，无需缓存失效。
func (s *AgentAdmin) Create(ctx context.Context, in *AgentInput) (*model.Agent, error) {
	if err := s.validate(ctx, in, 0); err != nil {
		return nil, err
	}
	a, err := s.toAgent(ctx, in, nil)
	if err != nil {
		return nil, err
	}
	if a.Status == 0 {
		a.Status = 1
	}
	if err := s.repo.CreateAgent(ctx, a); err != nil {
		return nil, err
	}
	return a, nil
}

// Update 更新（校验 + 落库 + 失效该作用域缓存 → 即时生效）。
func (s *AgentAdmin) Update(ctx context.Context, id uint, in *AgentInput) (*model.Agent, error) {
	old, err := s.repo.GetAgent(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.validate(ctx, in, old.ID); err != nil {
		return nil, err
	}
	a, err := s.toAgent(ctx, in, old)
	if err != nil {
		return nil, err
	}
	a.ID = old.ID
	a.CreatedAt = old.CreatedAt
	a.Version = old.Version + 1
	if err := s.repo.UpdateAgent(ctx, a); err != nil {
		return nil, err
	}
	s.agent.InvalidateAgentScope(a.SubjectID, a.GradeID)
	// 若作用域变了，旧作用域也要失效
	if old.SubjectID != a.SubjectID || old.GradeID != a.GradeID {
		s.agent.InvalidateAgentScope(old.SubjectID, old.GradeID)
	}
	return a, nil
}

// Delete 删除（校验无子 agent；删除后失效作用域缓存）。
func (s *AgentAdmin) Delete(ctx context.Context, id uint) error {
	old, err := s.repo.GetAgent(ctx, id)
	if err != nil {
		return err
	}
	n, err := s.repo.CountChildren(ctx, id)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("该 agent 下还有 %d 个子 agent，先删除或改挂后再删", n)
	}
	if err := s.repo.DeleteAgent(ctx, id); err != nil {
		return err
	}
	s.agent.InvalidateAgentScope(old.SubjectID, old.GradeID)
	return nil
}

// SetStatus 启停（失效作用域缓存）。
func (s *AgentAdmin) SetStatus(ctx context.Context, id uint, enabled bool) error {
	old, err := s.repo.GetAgent(ctx, id)
	if err != nil {
		return err
	}
	st := 0
	if enabled {
		st = 1
	}
	old.Status = st
	old.Version++
	if err := s.repo.UpdateAgent(ctx, old); err != nil {
		return err
	}
	s.agent.InvalidateAgentScope(old.SubjectID, old.GradeID)
	return nil
}

// validate 平台配置校验。
func (s *AgentAdmin) validate(ctx context.Context, in *AgentInput, selfID uint) error {
	if in.AgentType != "router" && in.AgentType != "expert" {
		return fmt.Errorf("agent_type 只能是 router 或 expert")
	}
	if strings.TrimSpace(in.Prompt) == "" {
		return fmt.Errorf("prompt（系统提示词）必填")
	}
	if in.SubjectID == 0 || in.GradeID == 0 {
		return fmt.Errorf("subject_id 与 grade_id 必填")
	}
	// 工具校验
	if len(in.BindTools) > 0 {
		allowed := map[string]bool{}
		for _, t := range s.Tools(ctx) {
			allowed[t.Name] = true
		}
		for _, t := range in.BindTools {
			if !allowed[t] {
				return fmt.Errorf("未知工具：%s（可用：%s）", t, strings.Join(agentToolNames(s.Tools(ctx)), ","))
			}
		}
	}
	// router 规则：无 parent；每作用域唯一
	if in.AgentType == "router" {
		if in.ParentID != nil {
			return fmt.Errorf("router 不能有 parent")
		}
		if in.Role != "" {
			return fmt.Errorf("router 不需要 role")
		}
		if err := s.checkRouterUnique(ctx, in.SubjectID, in.GradeID, selfID); err != nil {
			return err
		}
		return nil
	}
	// expert 规则：role 必填；parent 必填且指向本作用域 router
	if strings.TrimSpace(in.Role) == "" {
		return fmt.Errorf("expert 必须填 role（generate/answer/followup/help/summarize 等）")
	}
	if in.ParentID == nil {
		return fmt.Errorf("expert 必须挂到本作用域的 router（parent_id）")
	}
	parent, err := s.repo.GetAgent(ctx, *in.ParentID)
	if err != nil {
		return fmt.Errorf("parent agent 不存在：%v", err)
	}
	if parent.AgentType != "router" {
		return fmt.Errorf("parent 必须是 router")
	}
	if parent.SubjectID != in.SubjectID || parent.GradeID != in.GradeID {
		return fmt.Errorf("parent router 与 expert 必须在同一学科+年级")
	}
	return nil
}

// checkRouterUnique 每作用域 router 唯一（selfID 为 0 表示新建）。
func (s *AgentAdmin) checkRouterUnique(ctx context.Context, subjectID, gradeID, selfID uint) error {
	rows, err := s.repo.ListAllByScope(ctx, subjectID, gradeID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.AgentType == "router" && r.ID != selfID {
			return fmt.Errorf("该学科+年级已存在 router：%s(id=%d)", r.Name, r.ID)
		}
	}
	return nil
}

// toAgent 入参 → model.Agent（填学科/年级冗余名；existing 非空时保留 CreatedAt）。
func (s *AgentAdmin) toAgent(ctx context.Context, in *AgentInput, existing *model.Agent) (*model.Agent, error) {
	subjName, gradeName, err := s.repo.SubjectGradeName(ctx, in.SubjectID, in.GradeID)
	if err != nil {
		return nil, err
	}
	status := in.Status
	if status == 0 {
		status = 1
	}
	a := &model.Agent{
		Name:          strings.TrimSpace(in.Name),
		AgentType:     in.AgentType,
		Role:          in.Role,
		Description:   in.Description,
		Prompt:        in.Prompt,
		SubjectID:     in.SubjectID,
		SubjectName:   subjName,
		GradeID:       in.GradeID,
		GradeName:     gradeName,
		ParentID:      in.ParentID,
		BindTools:     strings.Join(in.BindTools, ","),
		MaxIterations: in.MaxIterations,
		Status:        status,
	}
	if a.Name == "" {
		a.Name = fmt.Sprintf("%s%s_%s", subjName, gradeName, in.Role)
	}
	if existing != nil {
		a.Version = existing.Version
		a.CreatedAt = existing.CreatedAt
	}
	return a, nil
}

// agentToolNames 工具名列表（报错提示用）。
func agentToolNames(tools []model.AgentTool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name
	}
	return out
}
