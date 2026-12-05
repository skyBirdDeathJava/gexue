// Package eval 检索质量确定性指标（纯计算，可复现，无 LLM 依赖）。
// retrieved 为检索结果的有序 chunk ID（排名靠前优先），relevant 为相关 chunk ID 集合。
package eval

import "math"

// PrecisionAtK 检索结果 Top-k 中相关占比。
// k 超过检索结果长度时按实际长度计算。
func PrecisionAtK(retrieved []uint, relevant map[uint]bool, k int) float64 {
	if k <= 0 || len(retrieved) == 0 {
		return 0
	}
	if k > len(retrieved) {
		k = len(retrieved)
	}
	hit := 0
	for i := 0; i < k; i++ {
		if relevant[retrieved[i]] {
			hit++
		}
	}
	return float64(hit) / float64(k)
}

// RecallAtK 相关结果中被召回进 Top-k 的比例。
func RecallAtK(retrieved []uint, relevant map[uint]bool, k int) float64 {
	if len(relevant) == 0 || k <= 0 || len(retrieved) == 0 {
		return 0
	}
	if k > len(retrieved) {
		k = len(retrieved)
	}
	hit := 0
	for i := 0; i < k; i++ {
		if relevant[retrieved[i]] {
			hit++
		}
	}
	return float64(hit) / float64(len(relevant))
}

// MRR 第一个相关结果的倒数排名（无相关则 0）。
func MRR(retrieved []uint, relevant map[uint]bool) float64 {
	for i, id := range retrieved {
		if relevant[id] {
			return 1.0 / float64(i+1)
		}
	}
	return 0
}

// NDCGAtK 归一化折损累积增益：衡量相关结果是否排在前面。
func NDCGAtK(retrieved []uint, relevant map[uint]bool, k int) float64 {
	if k <= 0 || len(retrieved) == 0 {
		return 0
	}
	if k > len(retrieved) {
		k = len(retrieved)
	}
	var dcg float64
	for i := 0; i < k; i++ {
		if relevant[retrieved[i]] {
			dcg += 1.0 / math.Log2(float64(i+2))
		}
	}
	// 理想排序：把 min(|relevant|, k) 个相关全排最前
	relCount := len(relevant)
	if relCount > k {
		relCount = k
	}
	var idcg float64
	for i := 0; i < relCount; i++ {
		idcg += 1.0 / math.Log2(float64(i+2))
	}
	if idcg == 0 {
		return 0
	}
	return dcg / idcg
}
