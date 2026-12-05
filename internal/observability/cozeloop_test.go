package observability

import (
	"context"
	"testing"
)

// TestSampledRateBounds 采样率边界：≤0 全不采，≥1 全采。
func TestSampledRateBounds(t *testing.T) {
	if sampled(0, "k") {
		t.Error("rate 0 should never sample")
	}
	if sampled(-1, "k") {
		t.Error("negative rate should never sample")
	}
	if !sampled(1, "k") {
		t.Error("rate 1 should always sample")
	}
	if !sampled(2, "k") {
		t.Error("rate >1 should always sample")
	}
}

// TestSampledDeterministic 确定性：同 key 决策一致。
func TestSampledDeterministic(t *testing.T) {
	const r = 0.3
	for i := 0; i < 100; i++ {
		key := "session-1/turn-2"
		if sampled(r, key) != sampled(r, key) {
			t.Fatalf("sampled(%v,%q) not deterministic", r, key)
		}
	}
}

// TestSampledRatio 统计命中率近似 rate（0.5 应在 45%~55%）。
func TestSampledRatio(t *testing.T) {
	const n = 20000
	hit := 0
	for i := 0; i < n; i++ {
		if sampled(0.5, "k"+string(rune(i))) {
			hit++
		}
	}
	ratio := float64(hit) / n
	if ratio < 0.45 || ratio > 0.55 {
		t.Fatalf("hit ratio = %.3f, want ~0.5", ratio)
	}
}

// TestSampledFlagRoundtrip 采样标记随 ctx 流转，未标记默认采样。
func TestSampledFlagRoundtrip(t *testing.T) {
	ctx := context.Background()
	if !isSampled(ctx) {
		t.Error("no flag in ctx should default to sampled")
	}
	if isSampled(withSampled(ctx, false)) {
		t.Error("withSampled(false) should read back false")
	}
	if !isSampled(withSampled(ctx, true)) {
		t.Error("withSampled(true) should read back true")
	}
}
