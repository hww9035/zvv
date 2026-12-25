package agent

import (
	"context"
	"fmt"
	"strings"

	"zvv/pkg/llm"
)

// Summarizer condenses dropped conversation messages into a short note.
type Summarizer func(ctx context.Context, msgs []llm.Message) (string, error)

// EstimateTokens 用粗略启发式估算消息列表的 token 数（按字符数除以 4 计）。
func EstimateTokens(messages []llm.Message) int {
	total := 0
	for _, m := range messages {
		total += 4
		for _, b := range m.Content {
			total += len(b.Text)/4 + len(b.Thinking)/4 + len(b.Content)/4 + len(b.Input)/4 + 8
		}
	}
	return total
}

// isUserTextMessage 判断消息是否为纯用户文本消息（不含工具结果），用作裁剪安全边界。
func isUserTextMessage(m llm.Message) bool {
	if m.Role != llm.RoleUser || len(m.Content) == 0 {
		return false
	}
	for _, b := range m.Content {
		if b.Type == llm.BlockToolResult {
			return false
		}
	}
	return true
}

// CompactMessages returns a request-view of messages that fits the token budget.
// The original slice (used for checkpoints) is never mutated.
func CompactMessages(ctx context.Context, messages []llm.Message, maxTokens int, summarizer Summarizer) []llm.Message {
	if maxTokens <= 0 || EstimateTokens(messages) <= maxTokens {
		return messages
	}
	out := make([]llm.Message, len(messages))
	for i, m := range messages {
		out[i] = m
		if len(m.Content) > 0 {
			blocks := make([]llm.ContentBlock, len(m.Content))
			copy(blocks, m.Content)
			out[i].Content = blocks
		}
	}

	cutoff := len(out) - 8
	if cutoff < 0 {
		cutoff = 0
	}
	for i := 0; i < cutoff; i++ {
		for j := range out[i].Content {
			b := &out[i].Content[j]
			switch b.Type {
			case llm.BlockToolResult:
				if len(b.Content) > 600 {
					b.Content = b.Content[:600] + "\n...[tool output truncated to save context]"
				}
			case llm.BlockText:
				if len(b.Text) > 4000 {
					b.Text = b.Text[:4000] + "\n...[truncated]"
				}
			}
		}
	}
	if EstimateTokens(out) <= maxTokens {
		return out
	}

	// Drop the oldest prefix, only splitting at a pure user text message so that
	// assistant tool_use / tool_result pairs always stay together.
	var boundary []int
	for i, m := range out {
		if isUserTextMessage(m) {
			boundary = append(boundary, i)
		}
	}
	for _, idx := range boundary {
		if idx == 0 {
			continue
		}
		rem := out[idx:]
		if EstimateTokens(rem) > maxTokens {
			continue
		}
		if summarizer != nil {
			if summary, err := summarizer(ctx, out[:idx]); err == nil && strings.TrimSpace(summary) != "" {
				note := llm.UserMessage(llm.TextBlock("[Summary of earlier conversation]\n" + summary))
				return append([]llm.Message{note}, rem...)
			}
		}
		note := llm.UserMessage(llm.TextBlock(fmt.Sprintf("[%d earlier messages omitted to fit the context window]", idx)))
		return append([]llm.Message{note}, rem...)
	}
	if len(boundary) > 1 {
		idx := boundary[len(boundary)-1]
		note := llm.UserMessage(llm.TextBlock("[Earlier conversation omitted to fit the context window]"))
		return append([]llm.Message{note}, out[idx:]...)
	}
	return out
}

// NewLLMSummarizer builds a Summarizer backed by the given LLM gateway.
func NewLLMSummarizer(gw llm.Gateway, model string) Summarizer {
	return func(ctx context.Context, msgs []llm.Message) (string, error) {
		if gw == nil {
			return "", fmt.Errorf("summarizer: no llm gateway")
		}
		var b strings.Builder
		for _, m := range msgs {
			for _, blk := range m.Content {
				switch blk.Type {
				case llm.BlockText:
					fmt.Fprintf(&b, "%s: %s\n", m.Role, blk.Text)
				case llm.BlockToolUse:
					fmt.Fprintf(&b, "%s called tool %s\n", m.Role, blk.ToolName)
				case llm.BlockToolResult:
					c := blk.Content
					if len(c) > 300 {
						c = c[:300] + "..."
					}
					fmt.Fprintf(&b, "tool result: %s\n", c)
				}
			}
		}
		text := b.String()
		if len(text) > 20000 {
			text = text[len(text)-20000:]
		}
		resp, err := gw.Chat(ctx, &llm.Request{
			Model:     model,
			System:    "Summarize the conversation so far. Preserve facts, decisions, file changes, tool results and open tasks. Be concise.",
			MaxTokens: 800,
			Messages:  []llm.Message{llm.UserMessage(llm.TextBlock(text))},
		})
		if err != nil {
			return "", err
		}
		return ExtractText(resp.Content), nil
	}
}
