package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRerankKeyFallbackToDashScope 验证：DASHSCOPE_API_KEY 无条件回落到 Rerank.APIKey
// （viper 不展开 ${} 占位符，必须靠 env 覆盖；RERANK_API_KEY 优先级更高）。
func TestRerankKeyFallbackToDashScope(t *testing.T) {
	t.Setenv("DASHSCOPE_API_KEY", "dashscope-secret")
	os.Unsetenv("RERANK_API_KEY")

	cfg, err := Load(filepath.Join("..", "..", "configs", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Rerank.APIKey != "dashscope-secret" {
		t.Errorf("Rerank.APIKey = %q, want fallback to DASHSCOPE_API_KEY", cfg.Rerank.APIKey)
	}
	if !cfg.Rerank.Enabled {
		t.Error("rerank should be enabled by default in config.yaml")
	}
}

// TestRerankKeyEnvOverride 验证：RERANK_API_KEY 显式设置时优先于 DASHSCOPE_API_KEY。
func TestRerankKeyEnvOverride(t *testing.T) {
	t.Setenv("DASHSCOPE_API_KEY", "dashscope-secret")
	t.Setenv("RERANK_API_KEY", "rerank-secret")

	cfg, err := Load(filepath.Join("..", "..", "configs", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Rerank.APIKey != "rerank-secret" {
		t.Errorf("Rerank.APIKey = %q, want explicit RERANK_API_KEY override", cfg.Rerank.APIKey)
	}
}

// TestRerankEnvDisable 验证：RERANK_ENABLED=false 可关闭精排。
func TestRerankEnvDisable(t *testing.T) {
	t.Setenv("RERANK_ENABLED", "false")
	cfg, err := Load(filepath.Join("..", "..", "configs", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Rerank.Enabled {
		t.Error("rerank should be disabled when RERANK_ENABLED=false")
	}
}

// TestCozeLoopDefaults 验证：cozeloop 默认关闭、sample_rate 兜底 1.0。
func TestCozeLoopDefaults(t *testing.T) {
	t.Setenv("COZELOOP_ENABLED", "")
	t.Setenv("COZELOOP_WORKSPACE_ID", "")
	t.Setenv("COZELOOP_API_TOKEN", "")
	t.Setenv("COZELOOP_SAMPLE_RATE", "")

	cfg, err := Load(filepath.Join("..", "..", "configs", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.CozeLoop.Enabled {
		t.Error("cozeloop should be disabled by default")
	}
	if cfg.CozeLoop.SampleRate != 1.0 {
		t.Errorf("SampleRate = %v, want default 1.0", cfg.CozeLoop.SampleRate)
	}
}

// TestCozeLoopEnvOverride 验证：COZELOOP_* 环境变量覆盖（viper 不展开 ${}，须显式覆盖）。
func TestCozeLoopEnvOverride(t *testing.T) {
	t.Setenv("COZELOOP_ENABLED", "true")
	t.Setenv("COZELOOP_WORKSPACE_ID", "ws-123")
	t.Setenv("COZELOOP_API_TOKEN", "token-abc")
	t.Setenv("COZELOOP_SAMPLE_RATE", "0.5")

	cfg, err := Load(filepath.Join("..", "..", "configs", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !cfg.CozeLoop.Enabled {
		t.Error("cozeloop should be enabled when COZELOOP_ENABLED=true")
	}
	if cfg.CozeLoop.WorkspaceID != "ws-123" {
		t.Errorf("WorkspaceID = %q, want env override", cfg.CozeLoop.WorkspaceID)
	}
	if cfg.CozeLoop.APIToken != "token-abc" {
		t.Errorf("APIToken = %q, want env override", cfg.CozeLoop.APIToken)
	}
	if cfg.CozeLoop.SampleRate != 0.5 {
		t.Errorf("SampleRate = %v, want env override 0.5", cfg.CozeLoop.SampleRate)
	}
}
