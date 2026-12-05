package api

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"gexue/internal/api/resp"
	"gexue/internal/model"
	"gexue/internal/service"
)

// AgentHandler Agent 自定义平台（admin）。
type AgentHandler struct {
	admin *service.AgentAdmin
}

func NewAgentHandler(admin *service.AgentAdmin) *AgentHandler {
	return &AgentHandler{admin: admin}
}

// AgentTools 可用工具清单。
// GET /api/admin/agent-tools
func (h *AgentHandler) AgentTools(c *gin.Context) {
	tools := h.admin.Tools(c.Request.Context())
	if tools == nil {
		tools = []model.AgentTool{}
	}
	resp.OK(c, gin.H{"tools": tools})
}

// AgentList 某作用域 agent 列表（含停用）。
// GET /api/admin/agents?subject_id=&grade_id=
func (h *AgentHandler) AgentList(c *gin.Context) {
	subjectID, _ := strconv.ParseUint(c.Query("subject_id"), 10, 64)
	gradeID, _ := strconv.ParseUint(c.Query("grade_id"), 10, 64)
	agents, err := h.admin.List(c.Request.Context(), uint(subjectID), uint(gradeID))
	if err != nil {
		handleErr(c, err)
		return
	}
	if agents == nil {
		agents = []*model.Agent{}
	}
	resp.OK(c, gin.H{"agents": agents})
}

// AgentGet 单个详情。
// GET /api/admin/agents/:id
func (h *AgentHandler) AgentGet(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		resp.Fail(c, resp.CodeBadRequest, "invalid agent id")
		return
	}
	a, err := h.admin.Get(c.Request.Context(), uint(id))
	if err != nil {
		handleErr(c, err)
		return
	}
	resp.OK(c, a)
}

// AgentCreate 新建 agent。
// POST /api/admin/agents
func (h *AgentHandler) AgentCreate(c *gin.Context) {
	var in service.AgentInput
	if err := c.ShouldBindJSON(&in); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "invalid body: "+err.Error())
		return
	}
	a, err := h.admin.Create(c.Request.Context(), &in)
	if err != nil {
		handleErr(c, err)
		return
	}
	resp.OK(c, gin.H{"id": a.ID})
}

// AgentUpdate 更新 agent（保存后缓存失效即时生效）。
// PUT /api/admin/agents/:id
func (h *AgentHandler) AgentUpdate(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		resp.Fail(c, resp.CodeBadRequest, "invalid agent id")
		return
	}
	var in service.AgentInput
	if err := c.ShouldBindJSON(&in); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "invalid body: "+err.Error())
		return
	}
	a, err := h.admin.Update(c.Request.Context(), uint(id), &in)
	if err != nil {
		handleErr(c, err)
		return
	}
	resp.OK(c, gin.H{"id": a.ID, "version": a.Version})
}

// AgentDelete 删除 agent。
// DELETE /api/admin/agents/:id
func (h *AgentHandler) AgentDelete(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		resp.Fail(c, resp.CodeBadRequest, "invalid agent id")
		return
	}
	if err := h.admin.Delete(c.Request.Context(), uint(id)); err != nil {
		handleErr(c, err)
		return
	}
	resp.OK(c, gin.H{"ok": true})
}

// AgentStatus 启停。
// POST /api/admin/agents/:id/status  {"enabled": bool}
func (h *AgentHandler) AgentStatus(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		resp.Fail(c, resp.CodeBadRequest, "invalid agent id")
		return
	}
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "invalid body: "+err.Error())
		return
	}
	if err := h.admin.SetStatus(c.Request.Context(), uint(id), in.Enabled); err != nil {
		handleErr(c, err)
		return
	}
	resp.OK(c, gin.H{"ok": true})
}
