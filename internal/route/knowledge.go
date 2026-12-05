package route

import (
	"github.com/gin-gonic/gin"

	"gexue/internal/api/middleware"
)

// registerKnowledge 知识库模块路由（均需登录）
func registerKnowledge(r *gin.Engine, deps Deps) {
	if deps.Knowledge == nil {
		return
	}
	g := r.Group("/api")
	g.Use(middleware.AuthRequired(deps.JWTSecret))

	h := deps.Knowledge
	g.GET("/meta", h.Meta)
	g.POST("/knowledge-bases", h.CreateBase)
	g.GET("/knowledge-bases", h.ListBases)
	g.GET("/knowledge-bases/:id", h.GetBase)
	g.GET("/knowledge-bases/:id/files", h.ListFiles)
	g.GET("/knowledge-bases/:id/chunks", h.ListFileChunks)
	g.DELETE("/knowledge-bases/:id/files", h.DeleteFile)
	g.DELETE("/knowledge-bases/:id", h.DeleteBase)
	g.POST("/knowledge-bases/:id/search", h.SearchInKb)
	// 文件上传（异步入库：MinerU 解析 + 大模型拆题，返回 task_id 轮询）
	g.POST("/knowledge-bases/:id/upload-file", h.UploadFile)
	// 入库任务进度（前端轮询）
	g.GET("/knowledge-bases/:id/ingestion-tasks", h.ListIngestionTasks)
	g.GET("/knowledge-bases/:id/ingestion-tasks/:taskId", h.IngestionTask)
	// 后台仪表盘：全量入库任务（隐藏入口：前端三击"个学"图标）
	g.GET("/admin/ingestion-tasks", h.AdminListIngestionTasks)
	g.GET("/admin/ingestion-tasks/:taskId", h.AdminIngestionTask)
	// 后台：质检漏项重跑补拆 / 人工补录 chunk / 删除 chunk
	g.POST("/admin/ingestion-tasks/:taskId/repair", h.AdminRepairIngestionTask)
	g.POST("/admin/ingestion-tasks/:taskId/chunks", h.AdminAddTaskChunk)
	g.DELETE("/admin/chunks/:id", h.AdminDeleteChunk)
	// 后台：检索监控（日志 + 评测）
	g.GET("/admin/retrieval-logs", h.AdminRetrievalLogs)
	g.GET("/admin/retrieval-eval/cases", h.AdminEvalCases)
	g.POST("/admin/retrieval-eval/cases", h.AdminCreateEvalCase)
	g.DELETE("/admin/retrieval-eval/cases/:id", h.AdminDeleteEvalCase)
	g.POST("/admin/retrieval-eval/run", h.AdminRunEval)
	g.GET("/admin/retrieval-eval/runs", h.AdminEvalRuns)
	g.GET("/admin/retrieval-eval/runs/:id", h.AdminEvalRunResults)
}
