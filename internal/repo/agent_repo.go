package repo

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"gexue/internal/model"
)

// AgentRepo 动态 agent 配置查询（agent 表，DB 驱动）。
type AgentRepo struct {
	db *gorm.DB
}

func NewAgentRepo(db *gorm.DB) *AgentRepo {
	return &AgentRepo{db: db}
}

// ListByScope 返回某学科+年级下启用的 agent（路由 + 专家子 agent），按 id 升序。
// 路由行 AgentType=router（每 scope 唯一），专家行 AgentType=expert（parent_id 指向路由）。
func (r *AgentRepo) ListByScope(ctx context.Context, subjectID, gradeID uint) ([]*model.Agent, error) {
	var agents []*model.Agent
	if err := r.db.WithContext(ctx).
		Where("subject_id = ? AND grade_id = ? AND status = 1", subjectID, gradeID).
		Order("id ASC").Find(&agents).Error; err != nil {
		return nil, err
	}
	return agents, nil
}

// ---- Agent 平台：全量 CRUD（含停用） ----

// ListAllByScope 某作用域全部 agent（含停用，平台管理用）；subject/grade 为 0 表示不过滤。
func (r *AgentRepo) ListAllByScope(ctx context.Context, subjectID, gradeID uint) ([]*model.Agent, error) {
	q := r.db.WithContext(ctx).Model(&model.Agent{})
	if subjectID > 0 {
		q = q.Where("subject_id = ?", subjectID)
	}
	if gradeID > 0 {
		q = q.Where("grade_id = ?", gradeID)
	}
	var out []*model.Agent
	if err := q.Order("subject_id ASC, grade_id ASC, agent_type DESC, id ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (r *AgentRepo) GetAgent(ctx context.Context, id uint) (*model.Agent, error) {
	var a model.Agent
	if err := r.db.WithContext(ctx).First(&a, id).Error; err != nil {
		return nil, err
	}
	return &a, nil
}

func (r *AgentRepo) CreateAgent(ctx context.Context, a *model.Agent) error {
	return r.db.WithContext(ctx).Create(a).Error
}

// UpdateAgent 整行更新（含 status/version）。
func (r *AgentRepo) UpdateAgent(ctx context.Context, a *model.Agent) error {
	return r.db.WithContext(ctx).Save(a).Error
}

func (r *AgentRepo) DeleteAgent(ctx context.Context, id uint) error {
	return r.db.WithContext(ctx).Delete(&model.Agent{}, id).Error
}

// CountChildren 某 agent 下挂载的专家数（删除前校验用）。
func (r *AgentRepo) CountChildren(ctx context.Context, parentID uint) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&model.Agent{}).Where("parent_id = ?", parentID).Count(&n).Error
	return n, err
}

// SubjectGradeName 取学科名 + 年级名（填 agent 行的冗余字段）。
func (r *AgentRepo) SubjectGradeName(ctx context.Context, subjectID, gradeID uint) (string, string, error) {
	var subj model.Subject
	sErr := r.db.WithContext(ctx).First(&subj, subjectID).Error
	var grade model.Grade
	gErr := r.db.WithContext(ctx).First(&grade, gradeID).Error
	if sErr != nil || gErr != nil {
		return "", "", fmt.Errorf("subject/grade lookup: subj=%v grade=%v", sErr, gErr)
	}
	return subj.Name, grade.Name, nil
}
