package eval

import (
	"math"
	"testing"
)

func TestMetrics(t *testing.T) {
	ranked := []string{"a", "b", "c", "d"}
	relevant := []string{"b", "d"}

	if got := RecallAtK(ranked, relevant, 3); got != 0.5 {
		t.Errorf("Recall@3 = %v, want 0.5", got)
	}
	if got := RecallAtK(ranked, relevant, 4); got != 1.0 {
		t.Errorf("Recall@4 = %v, want 1.0", got)
	}
	if got := PrecisionAtK(ranked, relevant, 2); got != 0.5 {
		t.Errorf("Precision@2 = %v, want 0.5", got)
	}
	if got := ReciprocalRank(ranked, relevant); math.Abs(got-0.5) > 1e-9 {
		t.Errorf("RR = %v, want 0.5", got)
	}
	// DCG = 1/log2(3) + 1/log2(5); IDCG = 1/log2(2) + 1/log2(3)
	dcg := 1/math.Log2(3) + 1/math.Log2(5)
	idcg := 1/math.Log2(2) + 1/math.Log2(3)
	want := dcg / idcg
	if got := NDCGAtK(ranked, relevant, 4); math.Abs(got-want) > 1e-9 {
		t.Errorf("NDCG@4 = %v, want %v", got, want)
	}
	if got := RecallAtK(ranked, nil, 4); got != 0 {
		t.Errorf("empty relevant recall = %v", got)
	}
}
