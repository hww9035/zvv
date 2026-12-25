package retrieval

import (
	"strings"
	"testing"
)

func TestChunkText(t *testing.T) {
	if got := ChunkText("   ", 100, 10); got != nil {
		t.Errorf("empty content should produce no chunks: %#v", got)
	}
	short := "hello world"
	if got := ChunkText(short, 100, 10); len(got) != 1 || got[0] != short {
		t.Errorf("short content chunk = %#v", got)
	}
	content := strings.Repeat("abcdefghij", 30) // 300 runes
	chunks := ChunkText(content, 100, 20)
	if len(chunks) < 3 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len([]rune(c)) > 100 {
			t.Errorf("chunk %d exceeds size: %d", i, len([]rune(c)))
		}
	}
	// reconstruct check: first chunk prefix and last chunk suffix preserved
	if !strings.HasPrefix(chunks[0], "abcdefghij") {
		t.Errorf("first chunk lost content")
	}
	if !strings.HasSuffix(chunks[len(chunks)-1], "abcdefghij") {
		t.Errorf("last chunk lost content")
	}
}

func TestQueryTokensAndKeywordScore(t *testing.T) {
	tokens := queryTokens("How to use pgVector with PGSQL? pgVector")
	found := map[string]bool{}
	for _, tok := range tokens {
		found[tok] = true
	}
	if !found["pgvector"] || !found["with"] {
		t.Errorf("tokens = %v", tokens)
	}
	if len(tokens) > 6 {
		t.Errorf("tokens should be capped, got %d", len(tokens))
	}
	if s := keywordScore(tokens, "nothing relevant here"); s != 0 {
		t.Errorf("score should be 0, got %v", s)
	}
	high := keywordScore(tokens, "use pgvector with PGVector and pgvector")
	if high < 0.5 {
		t.Errorf("expected high score, got %v", high)
	}
}
