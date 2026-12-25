package retrieval

import (
	"strings"
	"unicode"
)

// ChunkText splits content into overlapping rune-based chunks.
func ChunkText(content string, size, overlap int) []string {
	if size <= 0 {
		size = 800
	}
	if overlap < 0 || overlap >= size {
		overlap = size / 8
	}
	text := strings.TrimSpace(content)
	if text == "" {
		return nil
	}
	runes := []rune(text)
	if len(runes) <= size {
		return []string{text}
	}
	step := size - overlap
	var chunks []string
	for start := 0; start < len(runes); start += step {
		end := start + size
		if end > len(runes) {
			end = len(runes)
		}
		c := strings.TrimSpace(string(runes[start:end]))
		if c != "" {
			chunks = append(chunks, c)
		}
		if end == len(runes) {
			break
		}
	}
	return chunks
}

// queryTokens 将查询切分为小写去重的关键词 token，按空白与标点分隔，
// 仅保留字母、数字、下划线和连字符，最多返回 6 个。
func queryTokens(query string) []string {
	seen := map[string]bool{}
	var tokens []string
	fields := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-')
	})
	for _, f := range fields {
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		tokens = append(tokens, f)
		if len(tokens) >= 6 {
			break
		}
	}
	return tokens
}

// keywordScore 计算关键词匹配得分，范围 0..1：
// 基础分为命中的 token 占比，再叠加总出现次数的微调（最多 +0.1）。
func keywordScore(tokens []string, content string) float64 {
	if len(tokens) == 0 {
		return 0
	}
	lower := strings.ToLower(content)
	matched := 0
	total := 0
	for _, tok := range tokens {
		n := strings.Count(lower, tok)
		if n > 0 {
			matched++
			total += n
		}
	}
	if matched == 0 {
		return 0
	}
	score := float64(matched) / float64(len(tokens))
	score += float64(minInt(total, 10)) * 0.01
	if score > 1 {
		score = 1
	}
	return score
}

// minInt 返回 a、b 中的较小值。
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// truncateRunes 按字符（rune）截断字符串至最多 n 个字符，超长时追加省略号 "…"。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
