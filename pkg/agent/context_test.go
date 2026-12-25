package agent

import (
	"context"
	"strings"
	"testing"

	"zvv/pkg/llm"
)

func TestCompactMessagesTruncatesOldToolResults(t *testing.T) {
	long := strings.Repeat("x", 5000)
	msgs := []llm.Message{llm.UserMessage(llm.TextBlock("task"))}
	for i := 0; i < 6; i++ {
		msgs = append(msgs,
			llm.AssistantMessage(llm.ToolUseBlock("c", "read_file", nil)),
			llm.UserMessage(llm.ToolResultBlock("c", long, false)),
		)
	}
	msgs = append(msgs, llm.AssistantMessage(llm.TextBlock("done")))

	out := CompactMessages(context.Background(), msgs, 3000, nil)
	if len(out) != len(msgs) {
		t.Fatalf("should only truncate, not drop: got %d messages", len(out))
	}
	// original must be untouched
	if len(msgs[2].Content[0].Content) != len(long) {
		t.Errorf("original messages were mutated")
	}
	if !strings.Contains(out[2].Content[0].Content, "truncated") {
		t.Errorf("old tool result was not truncated: %q", out[2].Content[0].Content[:80])
	}
}

func TestCompactMessagesDropsOldTurnsWithSummary(t *testing.T) {
	var msgs []llm.Message
	for i := 0; i < 10; i++ {
		msgs = append(msgs,
			llm.UserMessage(llm.TextBlock("request "+strings.Repeat("a", 800))),
			llm.AssistantMessage(llm.ToolUseBlock("c", "read_file", nil)),
			llm.UserMessage(llm.ToolResultBlock("c", strings.Repeat("b", 800), false)),
		)
	}
	msgs = append(msgs, llm.AssistantMessage(llm.TextBlock("final")))

	called := false
	summarizer := func(_ context.Context, dropped []llm.Message) (string, error) {
		called = true
		return "earlier work summary", nil
	}
	out := CompactMessages(context.Background(), msgs, 2000, summarizer)
	if !called {
		t.Errorf("summarizer should be called")
	}
	if !strings.Contains(out[0].Content[0].Text, "earlier work summary") {
		t.Errorf("expected summary note first, got %q", out[0].Content[0].Text)
	}
	if len(out) >= len(msgs) {
		t.Errorf("expected messages to be dropped")
	}
	// after the summary note, conversation must start with a pure user text message
	if out[1].Role != llm.RoleUser || out[1].Content[0].Type == llm.BlockToolResult {
		t.Errorf("unsafe split boundary: %#v", out[1])
	}
	if len(out[len(out)-1].Content) == 0 || out[len(out)-1].Content[0].Text != "final" {
		t.Errorf("last message should be preserved")
	}
	if EstimateTokens(out) > 2000 {
		t.Errorf("compacted messages still exceed budget: %d", EstimateTokens(out))
	}
}

func TestCompactMessagesNoopUnderBudget(t *testing.T) {
	msgs := []llm.Message{llm.UserMessage(llm.TextBlock("hi"))}
	out := CompactMessages(context.Background(), msgs, 1000, nil)
	if len(out) != 1 || out[0].Content[0].Text != "hi" {
		t.Errorf("unexpected change: %#v", out)
	}
}
