package eval

import "math"

// RecallAtK returns the fraction of relevant documents found in the top-k ranked results.
func RecallAtK(ranked, relevant []string, k int) float64 {
	if len(relevant) == 0 || k <= 0 {
		return 0
	}
	rel := toSet(relevant)
	if k > len(ranked) {
		k = len(ranked)
	}
	hit := 0
	seen := map[string]bool{}
	for _, id := range ranked[:k] {
		if rel[id] && !seen[id] {
			seen[id] = true
			hit++
		}
	}
	return float64(hit) / float64(len(rel))
}

// PrecisionAtK returns the fraction of the top-k results that are relevant.
func PrecisionAtK(ranked, relevant []string, k int) float64 {
	if k <= 0 || len(ranked) == 0 {
		return 0
	}
	rel := toSet(relevant)
	if k > len(ranked) {
		k = len(ranked)
	}
	hit := 0
	for _, id := range ranked[:k] {
		if rel[id] {
			hit++
		}
	}
	return float64(hit) / float64(k)
}

// ReciprocalRank returns 1/rank of the first relevant result, or 0.
func ReciprocalRank(ranked, relevant []string) float64 {
	rel := toSet(relevant)
	for i, id := range ranked {
		if rel[id] {
			return 1 / float64(i+1)
		}
	}
	return 0
}

// NDCGAtK computes normalized discounted cumulative gain with binary relevance.
func NDCGAtK(ranked, relevant []string, k int) float64 {
	if len(relevant) == 0 || k <= 0 {
		return 0
	}
	rel := toSet(relevant)
	if k > len(ranked) {
		k = len(ranked)
	}
	var dcg float64
	for i := 0; i < k; i++ {
		if rel[ranked[i]] {
			dcg += 1 / math.Log2(float64(i+2))
		}
	}
	ideal := len(rel)
	if k < ideal {
		ideal = k
	}
	var idcg float64
	for i := 0; i < ideal; i++ {
		idcg += 1 / math.Log2(float64(i+2))
	}
	if idcg == 0 {
		return 0
	}
	return dcg / idcg
}

// toSet 将 ID 切片转换为集合映射，用于快速包含判断。
func toSet(ids []string) map[string]bool {
	s := make(map[string]bool, len(ids))
	for _, id := range ids {
		s[id] = true
	}
	return s
}
