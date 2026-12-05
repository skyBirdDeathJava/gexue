// Package observability 基于 CozeLoop（扣子罗盘）的 Agent 可观测接入。
//
// 用法：
//   - 服务启动时（config.Load 之后、任何 Agent 执行之前）调用 Init，注册全局 Eino Callback Handler；
//   - 请求入口（Agent.ChatStream）调用 StartRootSpan 创建根 span，把返回的 ctx 向下传给组件执行，
//     使 eino-ext 回调自动生成的组件 span 挂成父子链路；请求结束调用 FinishRootSpan。
//
// 设计要点：
//   - 未启用（config.CozeLoop.Enabled=false）时不创建客户端、不注册 handler，零开销、行为不变；
//   - 采样：确定性采样（fnv(key) % 1000 < rate*1000），同一 Trace 全 span 采样决策一致；未采样请求
//     通过 samplingHandler 的 Needed 返回 false，框架直接跳过回调基建（不做流复制/goroutine），零开销；
//   - 未采样/未启用时返回 cozeloop.DefaultNoopSpan（全方法 no-op），业务代码无需分支判断。
package observability

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	ccc "github.com/cloudwego/eino-ext/callbacks/cozeloop"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/schema"
	"github.com/coze-dev/cozeloop-go"
	"go.uber.org/zap"

	"gexue/internal/config"
)

// Span 对齐 cozeloop.Span，供业务包直接使用。
type Span = cozeloop.Span

// RootAttrs 根 span 业务属性。
type RootAttrs struct {
	UserID      string
	ThreadID    string // 会话 ID，用于跨请求关联（多轮对话）
	MessageID   string // 消息 ID（本轮）
	ServiceName string
	Env         string
	Tags        map[string]string // 业务自定义 tag
}

var (
	client        cozeloop.Client
	enabled       bool
	rate          = 1.0
	deploymentEnv = "dev" // 默认；由 GEXUE_ENV 覆盖，用于 CozeLoop 区分环境
)

// ---------- 采样标记（随 ctx 流转） ----------

type ctxKeySample struct{}

func withSampled(ctx context.Context, sampled bool) context.Context {
	return context.WithValue(ctx, ctxKeySample{}, sampled)
}

// isSampled 读取采样标记；未显式标记（非 ChatStream 入口的意外路径）默认采样，保证有 Trace。
func isSampled(ctx context.Context) bool {
	v, ok := ctx.Value(ctxKeySample{}).(bool)
	if !ok {
		return true
	}
	return v
}

// ---------- 初始化 ----------

// Init 初始化 CozeLoop 客户端并注册全局 Eino Callback Handler。
// 返回关闭函数（进程退出前调用以 Flush 队列），未启用时返回空函数且不注册任何 handler。
func Init(ctx context.Context, cfg *config.Config, log *zap.Logger) (closeFn func(), err error) {
	if cfg == nil || !cfg.CozeLoop.Enabled {
		return func() {}, nil
	}
	// viper 不展开 ${} 占位符：未从环境变量覆盖时会是字面量 "${COZELOOP_...}"，视为未配置。
	if cfg.CozeLoop.WorkspaceID == "" || cfg.CozeLoop.APIToken == "" ||
		strings.Contains(cfg.CozeLoop.WorkspaceID, "${") || strings.Contains(cfg.CozeLoop.APIToken, "${") {
		return nil, fmt.Errorf("cozeloop enabled but workspace_id/api_token is empty or unresolved")
	}

	if env := os.Getenv("GEXUE_ENV"); env != "" {
		deploymentEnv = env
	}

	rate = cfg.CozeLoop.SampleRate
	if rate < 0 {
		rate = 0
	}
	if rate > 1 {
		rate = 1
	}

	opts := []cozeloop.Option{
		cozeloop.WithAPIToken(cfg.CozeLoop.APIToken),
		cozeloop.WithWorkspaceID(cfg.CozeLoop.WorkspaceID),
		cozeloop.WithTimeout(3 * time.Second),
		// 上报字段截断：避免超大输入输出 / 自定义 tag 撑爆 span 包体
		cozeloop.WithTraceTagTruncateConf(&cozeloop.TagTruncateConf{
			NormalFieldMaxByte:      4096,
			InputOutputFieldMaxByte: 16384,
		}),
	}
	if cfg.CozeLoop.Host != "" {
		opts = append(opts, cozeloop.WithAPIBaseURL(cfg.CozeLoop.Host))
	}

	loopLogger := &zapLoopLogger{log: log}
	cozeloop.SetLogger(loopLogger)

	var cli cozeloop.Client
	if cli, err = cozeloop.NewClient(opts...); err != nil {
		return nil, fmt.Errorf("new cozeloop client: %w", err)
	}
	client = cli
	enabled = true

	// 全局 Eino Callback Handler：组件生命周期 → CozeLoop span；聚合流式输出为整段；
	// 外层包 samplingHandler，未采样请求由 Needed 返回 false 直接跳过回调基建。
	handler := ccc.NewLoopHandler(cli,
		ccc.WithLogger(loopLogger),
		ccc.WithAggrMessageOutput(true),
	)
	callbacks.AppendGlobalHandlers(&samplingHandler{inner: handler})

	// gexue 无框架级优雅关闭，此处镜像 SDK 默认行为：收到 SIGINT/SIGTERM 先 Flush 再退出，
	// 避免进程退出丢 span。loopClient.Close 幂等，与 main 的 defer closeFn 可共存。
	installSignalClose(cli)

	return func() { cli.Close(context.Background()) }, nil
}

// installSignalClose 收到 SIGINT/SIGTERM 时先关闭客户端（Flush 队列）再退出。
func installSignalClose(cli cozeloop.Client) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cli.Close(ctx)
		os.Exit(0)
	}()
}

// ---------- 根 span ----------

// StartRootSpan 在请求入口创建根 span（span 类型 "agent"）。
// 返回的 ctx 携带父 span 与采样标记，必须向下传给组件执行，eino-ext 回调才能挂成父子链路。
// 未启用 / 未采样时返回原 ctx 与 NoopSpan，业务代码可无条件调用 Enrich/Finish。
func StartRootSpan(ctx context.Context, name string, attrs RootAttrs) (context.Context, Span) {
	if !enabled || client == nil {
		return ctx, cozeloop.DefaultNoopSpan
	}
	key := attrs.ThreadID + "/" + attrs.MessageID
	if !sampled(rate, key) { // 判断该key是否该被采样
		return withSampled(ctx, false), cozeloop.DefaultNoopSpan
	}

	nctx, span := client.StartSpan(ctx, name, "agent", cozeloop.WithStartNewTrace())
	span.SetUserID(ctx, attrs.UserID)
	span.SetThreadID(ctx, attrs.ThreadID)
	span.SetMessageID(ctx, attrs.MessageID)
	if attrs.ServiceName != "" {
		span.SetServiceName(ctx, attrs.ServiceName)
	}
	env := attrs.Env
	if env == "" {
		env = deploymentEnv
	}
	span.SetDeploymentEnv(ctx, env)
	if len(attrs.Tags) > 0 {
		span.SetTags(ctx, toTagKV(attrs.Tags))
	}
	return withSampled(nctx, true), span
}

// EnrichRootSpan 在根 span 上补充业务属性（如 buildCtx 之后才拿到的学科/年级）。
func EnrichRootSpan(ctx context.Context, span Span, tags map[string]string) {
	if span == nil || len(tags) == 0 {
		return
	}
	span.SetTags(ctx, toTagKV(tags))
}

// FinishRootSpan 结束根 span。NoopSpan 的 Finish 为 no-op，重复调用安全。
func FinishRootSpan(ctx context.Context, span Span) {
	if span != nil {
		span.Finish(ctx)
	}
}

// ---------- 采样 ----------

// sampled 确定性采样：同 key 决策一致，保证同一 Trace 全 span 一致。
func sampled(r float64, key string) bool {
	if r <= 0 {
		return false
	}
	if r >= 1 {
		return true
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	n := h.Sum64() % 1000
	return float64(n) < r*1000
}

// ---------- samplingHandler：未采样请求跳过 span 生成 ----------

// samplingHandler 包住 eino-ext 生成的 handler。未采样请求（ctx 携带采样标记=false）时：
//   - Needed 返回 false，框架跳过该请求的回调基建（不做流复制 / goroutine 分配），零开销；
//   - On* 兜底再判一次，防御性关闭流副本。
type samplingHandler struct {
	inner callbacks.Handler
}

func (h *samplingHandler) Needed(ctx context.Context, _ *callbacks.RunInfo, _ callbacks.CallbackTiming) bool {
	return isSampled(ctx)
}

func (h *samplingHandler) OnStart(ctx context.Context, info *callbacks.RunInfo, input callbacks.CallbackInput) context.Context {
	if !isSampled(ctx) {
		return ctx
	}
	return h.inner.OnStart(ctx, info, input)
}

func (h *samplingHandler) OnEnd(ctx context.Context, info *callbacks.RunInfo, output callbacks.CallbackOutput) context.Context {
	if !isSampled(ctx) {
		return ctx
	}
	return h.inner.OnEnd(ctx, info, output)
}

func (h *samplingHandler) OnError(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
	if !isSampled(ctx) {
		return ctx
	}
	return h.inner.OnError(ctx, info, err)
}

func (h *samplingHandler) OnStartWithStreamInput(ctx context.Context, info *callbacks.RunInfo, input *schema.StreamReader[callbacks.CallbackInput]) context.Context {
	if !isSampled(ctx) {
		input.Close()
		return ctx
	}
	return h.inner.OnStartWithStreamInput(ctx, info, input)
}

func (h *samplingHandler) OnEndWithStreamOutput(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[callbacks.CallbackOutput]) context.Context {
	if !isSampled(ctx) {
		output.Close()
		return ctx
	}
	return h.inner.OnEndWithStreamOutput(ctx, info, output)
}

// ---------- 工具 ----------

func toTagKV(tags map[string]string) map[string]interface{} {
	kv := make(map[string]interface{}, len(tags))
	for k, v := range tags {
		kv[k] = v
	}
	return kv
}

// zapLoopLogger 把 cozeloop SDK 内部日志接入 gexue 的 zap。
type zapLoopLogger struct {
	log *zap.Logger
}

func (l *zapLoopLogger) CtxDebugf(_ context.Context, format string, v ...interface{}) {
	l.log.Sugar().Debugf(format, v...)
}
func (l *zapLoopLogger) CtxInfof(_ context.Context, format string, v ...interface{}) {
	l.log.Sugar().Infof(format, v...)
}
func (l *zapLoopLogger) CtxWarnf(_ context.Context, format string, v ...interface{}) {
	l.log.Sugar().Warnf(format, v...)
}
func (l *zapLoopLogger) CtxErrorf(_ context.Context, format string, v ...interface{}) {
	l.log.Sugar().Errorf(format, v...)
}
func (l *zapLoopLogger) CtxFatalf(_ context.Context, format string, v ...interface{}) {
	l.log.Sugar().Fatalf(format, v...)
}
