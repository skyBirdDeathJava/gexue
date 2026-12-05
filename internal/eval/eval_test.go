package eval

import "testing"

func TestPrecisionAtK(t *testing.T) {
	rel := map[uint]bool{2: true, 5: true}
	retrieved := []uint{1, 2, 3, 4, 5}
	if got := PrecisionAtK(retrieved, rel, 5); got != 0.4 {
		t.Errorf("Precision@5 = %v, want 0.4", got)
	}
	if got := PrecisionAtK(retrieved, rel, 2); got != 0.5 {
		t.Errorf("Precision@2 = %v, want 0.5", got)
	}
	// k 超过长度按实际算
	if got := PrecisionAtK([]uint{2, 3}, rel, 5); got != 0.5 {
		t.Errorf("short Precision@5 = %v, want 0.5", got)
	}
}

func TestRecallAtK(t *testing.T) {
	rel := map[uint]bool{2: true, 5: true}
	retrieved := []uint{1, 2, 3, 4, 5}
	if got := RecallAtK(retrieved, rel, 5); got != 1.0 {
		t.Errorf("Recall@5 = %v, want 1.0", got)
	}
	if got := RecallAtK(retrieved, rel, 1); got != 0.0 {
		t.Errorf("Recall@1 = %v, want 0.0", got)
	}
	if got := RecallAtK(retrieved, rel, 2); got != 0.5 {
		t.Errorf("Recall@2 = %v, want 0.5", got)
	}
}

func TestMRR(t *testing.T) {
	rel := map[uint]bool{5: true}
	if got := MRR([]uint{1, 2, 3, 4, 5}, rel); got != 0.2 {
		t.Errorf("MRR = %v, want 0.2", got)
	}
	if got := MRR([]uint{1, 2, 3}, rel); got != 0 {
		t.Errorf("MRR no-relevant = %v, want 0", got)
	}
}

func TestNDCGAtK(t *testing.T) {
	rel := map[uint]bool{3: true}
	retrieved := []uint{1, 2, 3, 4}
	// DCG = 1/log2(4) = 0.5；IDCG = 1/log2(2) = 1.0 → 0.5
	if got := NDCGAtK(retrieved, rel, 3); got != 0.5 {
		t.Errorf("NDCG@3 = %v, want 0.5", got)
	}
	// 相关排第一 → 1.0
	if got := NDCGAtK([]uint{3, 1, 2, 4}, rel, 3); got != 1.0 {
		t.Errorf("NDCG@3 first = %v, want 1.0", got)
	}
}
