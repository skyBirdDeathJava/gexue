package route

import (
	"github.com/gin-gonic/gin"

	"gexue/internal/api/middleware"
)

// registerAgents Agent 自定义平台路由（均需登录，admin 隐藏入口）。
func registerAgents(r *gin.Engine, deps Deps) {
	if deps.Agent == nil {
		return
	}
	g := r.Group("/api")
	g.Use(middleware.AuthRequired(deps.JWTSecret))

	h := deps.Agent
	g.GET("/admin/agent-tools", h.AgentTools)
	g.GET("/admin/agents", h.AgentList)
	g.GET("/admin/agents/:id", h.AgentGet)
	g.POST("/admin/agents", h.AgentCreate)
	g.PUT("/admin/agents/:id", h.AgentUpdate)
	g.DELETE("/admin/agents/:id", h.AgentDelete)
	g.POST("/admin/agents/:id/status", h.AgentStatus)
}
