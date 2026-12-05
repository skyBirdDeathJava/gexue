// 个学（GeXue）入口。
// 装配：配置 → zap 日志 → PostgreSQL(pgvector) → AutoMigrate+HNSW → 认证/知识库 service → Gin 路由。
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"gexue/internal/agent"
	"gexue/internal/api"
	"gexue/internal/config"
	"gexue/internal/embedding"
	"gexue/internal/model"
	"gexue/internal/observability"
	"gexue/internal/pkg/mineru"
	"gexue/internal/pkg/oss"
	"gexue/internal/pkg/sms"
	"gexue/internal/pkg/volcengine"
	"gexue/internal/repo"
	"gexue/internal/rerank"
	"gexue/internal/retrieval"
	"gexue/internal/route"
	"gexue/internal/service"
)

func main() {
	// 本地 .env（变量名与 mianba 对齐），不存在则忽略
	// 支持多个路径：当前目录、项目根目录
	_ = godotenv.Load()
	_ = godotenv.Load("../../.env")   // 如果从 cmd/gexue/ 目录运行
	_ = godotenv.Load("configs/.env") // 配置目录备选

	cfg, err := config.Load("configs/config.yaml")
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	logger := initLogger(cfg)
	defer logger.Sync()

	// ---- 可观测（CozeLoop）：config.Load 之后、任何 Agent 执行之前注册全局 Callback ----
	// 默认关闭（cozeloop.enabled=false）时零开销；启用失败仅降级为不追踪，不阻塞服务启动。
	if closeFn, initErr := observability.Init(context.Background(), cfg, logger); initErr != nil {
		logger.Warn("init cozeloop observability failed, tracing disabled", zap.Error(initErr))
	} else if closeFn != nil {
		defer closeFn()
	}

	db := initDB(cfg, logger)

	// ---- 认证 ----
	userRepo := repo.NewUserRepo(db)

	// SMS 提供者：优先使用阿里云
	var smsProvider sms.Provider
	if cfg.AliyunSMS.AccessKeyID != "" && cfg.AliyunSMS.AccessKeySecret != "" && cfg.AliyunSMS.SignName != "" && cfg.AliyunSMS.TemplateCode != "" {
		aliyunProvider, err := sms.NewAliyunProvider(
			cfg.AliyunSMS.AccessKeyID,
			cfg.AliyunSMS.AccessKeySecret,
			cfg.AliyunSMS.SignName,
			cfg.AliyunSMS.TemplateCode,
		)
		if err != nil {
			logger.Error("init aliyun sms provider failed, fallback to local", zap.Error(err))
			smsProvider = sms.NewLocalProvider()
		} else {
			smsProvider = aliyunProvider
			logger.Info("aliyun sms provider initialized")
		}
	} else {
		smsProvider = sms.NewLocalProvider()
		logger.Warn("using local sms provider (development mode)")
	}

	authSvc := service.NewAuthService(userRepo, cfg.Auth.JWTSecret, time.Duration(cfg.Auth.TokenTTLHours)*time.Hour, smsProvider)
	authHandler := api.NewAuthHandler(authSvc)

	// ---- 知识库 ----
	emb := embedding.NewDashScope(cfg.Embedding.APIKey, cfg.Embedding.Model, cfg.Embedding.Dim)
	kbRepo := repo.NewKnowledgeRepo(db)

	// rerank 精排（可选）：未启用/无 key 时跳过精排，仅返回 RRF 融合结果
	var reranker rerank.Reranker
	if cfg.Rerank.Enabled && cfg.Rerank.APIKey != "" {
		reranker = rerank.NewDashScopeWithURL(cfg.Rerank.APIKey, cfg.Rerank.Model, cfg.Rerank.BaseURL)
		logger.Info("rerank enabled",
			zap.String("model", cfg.Rerank.Model), zap.Int("top_n", cfg.Rerank.TopN))
	} else {
		logger.Warn("rerank disabled, will fall back to rrf fusion result",
			zap.Bool("enabled", cfg.Rerank.Enabled), zap.Bool("has_key", cfg.Rerank.APIKey != ""))
	}

	// 双路召回检索编排：向量 + BM25 → RRF 融合 → rerank 精排
	retriever := retrieval.NewRetriever(kbRepo, emb, reranker, logger,
		retrieval.WithRerankTopN(cfg.Rerank.TopN))
	kbSvc := service.NewKnowledgeService(kbRepo, emb, cfg.Chunk.MaxChunk, cfg.Chunk.Overlap)
	kbSvc.SetRetriever(retriever)

	// 初始化火山引擎 OCR 客户端（可选，知识库与答题图片共用）
	var ocrClient *volcengine.OCRClient
	if cfg.VolcEngine.VisualAK != "" && cfg.VolcEngine.VisualSK != "" {
		ocrClient = volcengine.NewOCRClient(cfg.VolcEngine.VisualAK, cfg.VolcEngine.VisualSK)
		kbSvc.SetOCRClient(ocrClient)
		logger.Info("volcengine ocr client initialized")
	} else {
		logger.Warn("volcengine ocr credentials not configured, image/pdf ocr disabled")
	}

	// 初始化 OSS（可选），上传函数供知识库与入库流水线共享
	var ossUploadFn func(objectKey, filePath string) (string, error)
	if cfg.OSS.AccessKeyID != "" && cfg.OSS.Bucket != "" {
		ossUploader, err := oss.NewUploader(oss.Config{
			AccessKeyID:     cfg.OSS.AccessKeyID,
			AccessKeySecret: cfg.OSS.AccessKeySecret,
			Bucket:          cfg.OSS.Bucket,
			Endpoint:        cfg.OSS.Endpoint,
			AccelEndpoint:   cfg.OSS.AccelEndpoint,
		})
		if err != nil {
			logger.Warn("init oss uploader failed", zap.Error(err))
		} else {
			ossUploadFn = func(objectKey, filePath string) (string, error) {
				// 结构化 key（kb/<kbID>/<hash>、ingest-fallback/、ingest-qa/）直接透传，
				// 保证入库图片按 kb 分组存储、hash 天然唯一；
				// 原始文件上传（documents/ 或裸文件名）用 GenerateObjectKey 补时间戳防撞名。
				if strings.HasPrefix(objectKey, "kb/") || strings.HasPrefix(objectKey, "ingest-") {
					return ossUploader.Upload(objectKey, filePath)
				}
				return ossUploader.Upload(oss.GenerateObjectKey(0, objectKey), filePath)
			}
			kbSvc.SetOSSUpload(ossUploadFn)
			logger.Info("oss uploader initialized")
		}
	}

	// 异步入库流水线（MinerU 解析 + 大模型拆题）
	ingestSvc := service.NewIngestionService(kbRepo, emb, cfg.Chunk.MaxChunk, cfg.Chunk.Overlap,
		&mineru.Config{Token: cfg.MinerU.Token, BaseURL: cfg.MinerU.BaseURL, Model: cfg.MinerU.Model},
		cfg.LLM.DeepSeekV4BaseURL, cfg.LLM.DeepSeekV4APIKey, cfg.LLM.DeepSeekV4Model, cfg.QA.Enabled)
	ingestSvc.SetOSSUpload(ossUploadFn)

	kbHandler := api.NewKnowledgeHandler(kbSvc, ingestSvc)
	kbHandler.SetOSSUpload(ossUploadFn)
	// 检索监控（日志 + 评测）
	kbHandler.SetRetrievalMonitor(service.NewRetrievalMonitor(kbRepo, retriever, logger))

	// ---- 模拟测试 Agent ----
	quizRepo := repo.NewQuizRepo(db)
	agentRepo := repo.NewAgentRepo(db)
	quizAgent, err := agent.NewAgent(quizRepo, kbRepo, emb, retriever, agentRepo, agent.LLMConfig{
		Provider: "deepseek",
		APIKey:   cfg.LLM.DeepSeekV4APIKey,
		BaseURL:  cfg.LLM.DeepSeekV4BaseURL,
		Model:    cfg.LLM.DeepSeekV4Model,
	}, logger)
	if err != nil {
		logger.Fatal("init agent failed", zap.Error(err))
	}
	// ---- Agent 自定义平台（admin CRUD + 缓存失效） ----
	agentAdmin := service.NewAgentAdmin(agentRepo, quizAgent, logger)
	agentHandler := api.NewAgentHandler(agentAdmin)

	// 模拟测试服务（注入 OSS 上传器，如果已配置）
	var ossUploader *oss.Uploader
	if cfg.OSS.AccessKeyID != "" && cfg.OSS.Bucket != "" {
		var err error
		ossUploader, err = oss.NewUploader(oss.Config{
			AccessKeyID:     cfg.OSS.AccessKeyID,
			AccessKeySecret: cfg.OSS.AccessKeySecret,
			Bucket:          cfg.OSS.Bucket,
			Endpoint:        cfg.OSS.Endpoint,
			AccelEndpoint:   cfg.OSS.AccelEndpoint,
		})
		if err != nil {
			logger.Warn("init oss uploader for quiz failed", zap.Error(err))
		} else {
			logger.Info("oss uploader for quiz initialized")
		}
	}

	quizSvc := service.NewQuizService(quizRepo, kbRepo, quizAgent, ossUploader)
	if ocrClient != nil {
		quizSvc.SetOCRClient(ocrClient)
	}
	quizHandler := api.NewQuizHandler(quizSvc)

	router := route.NewRouter(logger, route.Deps{
		Auth:      authHandler,
		Knowledge: kbHandler,
		Quiz:      quizHandler,
		Agent:     agentHandler,
		JWTSecret: cfg.Auth.JWTSecret,
	})

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	logger.Info("gexue server starting", zap.String("addr", addr))
	if err := router.Engine().Run(addr); err != nil {
		logger.Fatal("server exited", zap.Error(err))
	}
}

// initLogger 构建 zap 日志：控制台 + 按日期滚动的文件双写。
// 文件：logs/gexue_YYYY-MM-DD.log，跨天自动切新文件；debug 级走人读格式，否则 JSON。
func initLogger(cfg *config.Config) *zap.Logger {
	level := zapcore.InfoLevel
	if cfg.Log.Level == "debug" {
		level = zapcore.DebugLevel
	}
	// stderr：console 可读（给人看）；文件：JSON（一行一对象，供 Alloy 用 json 解析器提取 trace_id 等字段）
	dir := "logs"
	_ = os.MkdirAll(dir, 0o755)
	consoleCore := zapcore.NewCore(zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()), zapcore.AddSync(os.Stderr), level)
	jsonCore := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), newDateFileWriter(dir), level)
	return zap.New(zapcore.NewTee(consoleCore, jsonCore), zap.AddCaller())
}

// dateFileWriter 按日期滚动的文件写入器：文件名 gexue_YYYY-MM-DD.log，跨天自动切新文件。
type dateFileWriter struct {
	mu  sync.Mutex
	dir string
	cur string // 当前日期 key（YYYY-MM-DD）
	f   *os.File
}

func newDateFileWriter(dir string) *dateFileWriter {
	return &dateFileWriter{dir: dir}
}

// Write 跨天时关闭旧文件、打开当天的日志文件（zip-safety：每次写入持锁）。
func (w *dateFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	date := time.Now().Format("2006-01-02")
	if w.cur != date {
		if w.f != nil {
			w.f.Close()
		}
		f, err := os.OpenFile(filepath.Join(w.dir, "gexue_"+date+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return 0, err
		}
		w.f, w.cur = f, date
	}
	return w.f.Write(p)
}

func (w *dateFileWriter) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil {
		return w.f.Sync()
	}
	return nil
}

func (w *dateFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil {
		err := w.f.Close()
		w.f = nil
		return err
	}
	return nil
}

func initDB(cfg *config.Config, logger *zap.Logger) *gorm.DB {
	// DSN 默认本地 Docker Compose PG（见 docker-compose.yml）
	dsn := cfg.DB.DSN
	if dsn == "" {
		dsn = "postgres://gexue:gexue_password@localhost:5432/gexue?sslmode=disable&client_encoding=UTF8"
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		logger.Fatal("connect db failed", zap.Error(err), zap.String("dsn", dsn))
	}

	// AutoMigrate 在这里被跳过，因为 init-db.sh 已经创建了所有表。
	// 如果希望 GORM 自动管理表结构，可以删除 init-db.sh 的 SQL 初始化部分
	// 并取消注释下面的 AutoMigrate 代码（需要解决约束冲突问题）。
	/*
		if err := db.AutoMigrate(
			&model.User{},
			&model.Grade{},
			&model.Subject{},
			&model.KnowledgeBase{},
			&model.KnowledgePoint{},
			&model.KnowledgeChunk{},
			&model.PracticeSession{},
			&model.Question{},
			&model.AnswerRecord{},
			&model.ChatTurn{},
		); err != nil {
			logger.Fatal("auto migrate failed", zap.Error(err))
		}
	*/

	// HNSW 索引 AutoMigrate 不会建，须显式执行（幂等）。
	// 索引名与 SCHEMA.sql 保持一致，避免重复建索引。
	if err := db.Exec(
		"CREATE INDEX IF NOT EXISTS idx_knowledge_chunks_content_vec_hnsw " +
			"ON knowledge_chunks USING hnsw (content_vec vector_cosine_ops)",
	).Error; err != nil {
		logger.Warn("create hnsw index failed", zap.Error(err))
	}

	// 插入种子数据
	seedBasics(db)

	logger.Info("database ready")
	return db
}

// seedBasics 预置 年级表（1-6）+ 学科表，仅当表为空时写入（幂等）。
func seedBasics(db *gorm.DB) {
	var gradeCount int64
	db.Model(&model.Grade{}).Count(&gradeCount)
	if gradeCount == 0 {
		grades := make([]model.Grade, 0, 6)
		for i := 1; i <= 6; i++ {
			grades = append(grades, model.Grade{Code: i, Name: fmt.Sprintf("%d年级", i)})
		}
		if err := db.Create(&grades).Error; err != nil {
			log.Printf("seed grades failed: %v", err)
		}
	}
	var subjCount int64
	db.Model(&model.Subject{}).Count(&subjCount)
	if subjCount == 0 {
		subjects := []model.Subject{
			{Code: "yuwen", Name: "语文"},
			{Code: "math", Name: "数学"},
			{Code: "english", Name: "英语"},
		}
		if err := db.Create(&subjects).Error; err != nil {
			log.Printf("seed subjects failed: %v", err)
		}
	}
}
