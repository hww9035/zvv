package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Errorf("decode request body: %v", err)
	}
	return m
}

func TestAnthropicChat(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "test-key" || r.Header.Get("anthropic-version") == "" {
			t.Errorf("missing anthropic headers: %v", r.Header)
		}
		gotBody = decodeBody(t, r)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"msg_1","model":"claude-sonnet-4-6","stop_reason":"tool_use",
			"content":[
				{"type":"thinking","thinking":"let me think","signature":"sig_1"},
				{"type":"text","text":"Reading the file."},
				{"type":"tool_use","id":"toolu_1","name":"read_file","input":{"path":"a.go"}}
			],
			"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":10}
		}`)
	}))
	defer srv.Close()

	p := NewAnthropicProvider("anthropic", ProviderConfig{BaseURL: srv.URL, APIKey: "test-key"})
	resp, err := p.Chat(context.Background(), &Request{
		Model:             "claude-sonnet-4-6",
		System:            "you are a coding agent",
		EnablePromptCache: true,
		MaxTokens:         8192,
		Messages: []Message{
			TextMessage(RoleUser, "fix the bug"),
			AssistantMessage(
				TextBlock("checking"),
				ToolUseBlock("toolu_0", "read_file", json.RawMessage(`{"path":"a.go"}`)),
			),
			UserMessage(ToolResultBlock("toolu_0", "package main", false)),
		},
		Tools: []ToolSpec{{Name: "read_file", Description: "read a file", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
	})
	if err != nil {
		t.Fatalf("chat failed: %v", err)
	}

	if gotBody["model"] != "claude-sonnet-4-6" {
		t.Errorf("model = %v", gotBody["model"])
	}
	sys, ok := gotBody["system"].([]any)
	if !ok || len(sys) != 1 {
		t.Fatalf("system should be cache block array, got %#v", gotBody["system"])
	}
	if cc := sys[0].(map[string]any)["cache_control"]; cc == nil {
		t.Errorf("system missing cache_control")
	}
	tools := gotBody["tools"].([]any)
	if tools[len(tools)-1].(map[string]any)["cache_control"] == nil {
		t.Errorf("last tool missing cache_control")
	}
	msgs := gotBody["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(msgs))
	}
	lastContent := msgs[2].(map[string]any)["content"].([]any)
	tr := lastContent[0].(map[string]any)
	if tr["type"] != "tool_result" || tr["tool_use_id"] != "toolu_0" {
		t.Errorf("unexpected tool_result block: %#v", tr)
	}

	if resp.StopReason != StopReasonToolUse {
		t.Errorf("stop reason = %q", resp.StopReason)
	}
	if len(resp.Content) != 3 {
		t.Fatalf("expected 3 content blocks, got %d", len(resp.Content))
	}
	if resp.Content[1].Type != BlockText || resp.Content[1].Text != "Reading the file." {
		t.Errorf("unexpected text block: %#v", resp.Content[1])
	}
	if resp.Content[2].Type != BlockToolUse || resp.Content[2].ToolName != "read_file" {
		t.Errorf("unexpected tool_use block: %#v", resp.Content[2])
	}
	if resp.Usage.InputTokens != 140 || resp.Usage.CacheReadTokens != 30 || resp.Usage.CacheWriteTokens != 10 || resp.Usage.OutputTokens != 20 {
		t.Errorf("unexpected usage: %#v", resp.Usage)
	}
}

func TestAnthropicStream(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"cache_read_input_tokens":5}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" there"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":1}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeBody(t, r)
		if body["stream"] != true {
			t.Errorf("expected stream=true")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sse)
	}))
	defer srv.Close()

	p := NewAnthropicProvider("anthropic", ProviderConfig{BaseURL: srv.URL, APIKey: "k"})
	ch, err := p.ChatStream(context.Background(), &Request{Model: "claude-sonnet-4-6", Messages: []Message{TextMessage(RoleUser, "hi")}})
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	events := collect(t, ch)

	var deltas []string
	var final *Response
	var toolStart, toolEnd *StreamEvent
	for i := range events {
		ev := &events[i]
		switch ev.Type {
		case StreamTextDelta:
			deltas = append(deltas, ev.Text)
		case StreamToolUseStart:
			toolStart = ev
		case StreamToolUseEnd:
			toolEnd = ev
		case StreamMessageEnd:
			final = ev.Response
		}
	}
	if strings.Join(deltas, "") != "Hi there" {
		t.Errorf("deltas = %v", deltas)
	}
	if toolStart == nil || toolStart.ToolName != "read_file" || toolStart.ToolUseID != "toolu_1" {
		t.Fatalf("missing tool start: %#v", toolStart)
	}
	if toolEnd == nil || string(toolEnd.Input) != `{"path":"a.go"}` {
		t.Fatalf("unexpected tool end: %#v", toolEnd)
	}
	if final == nil {
		t.Fatal("missing message_end")
	}
	if final.StopReason != StopReasonToolUse || len(final.Content) != 2 {
		t.Fatalf("unexpected final response: %#v", final)
	}
	if final.Content[1].Type != BlockToolUse || final.Content[1].ToolName != "read_file" {
		t.Errorf("unexpected final tool block: %#v", final.Content[1])
	}
	if final.Usage.InputTokens != 15 || final.Usage.OutputTokens != 7 || final.Usage.CacheReadTokens != 5 {
		t.Errorf("unexpected usage: %#v", final.Usage)
	}
}

func TestOpenAIChat(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("bad auth header: %q", r.Header.Get("Authorization"))
		}
		gotBody = decodeBody(t, r)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"chatcmpl-1","model":"gpt-4o-mini",
			"choices":[{"index":0,"finish_reason":"tool_calls","message":{
				"role":"assistant","content":"calling tool",
				"tool_calls":[{"id":"call_1","type":"function","function":{"name":"run_tests","arguments":"{\"pkg\":\"./...\"}"}}]
			}}],
			"usage":{"prompt_tokens":50,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":12}}
		}`)
	}))
	defer srv.Close()

	p := NewOpenAIProvider("deepseek", ProviderConfig{BaseURL: srv.URL, APIKey: "test-key"})
	resp, err := p.Chat(context.Background(), &Request{
		Model:     "deepseek-chat",
		System:    "sys prompt",
		MaxTokens: 4096,
		Messages: []Message{
			TextMessage(RoleUser, "run tests"),
			AssistantMessage(ToolUseBlock("call_0", "read_file", json.RawMessage(`{"path":"a.go"}`))),
			UserMessage(ToolResultBlock("call_0", "package main", false)),
		},
		Tools: []ToolSpec{{Name: "run_tests", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("chat failed: %v", err)
	}

	if gotBody["max_tokens"] == nil || gotBody["max_completion_tokens"] != nil {
		t.Errorf("non-official provider should send max_tokens: %#v", gotBody)
	}
	msgs := gotBody["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages (system,user,assistant,tool), got %d: %#v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Errorf("first message not system")
	}
	toolMsg := msgs[3].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["tool_call_id"] != "call_0" {
		t.Errorf("unexpected tool message: %#v", toolMsg)
	}
	tools := gotBody["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "run_tests" || fn["parameters"] == nil {
		t.Errorf("unexpected tool def: %#v", fn)
	}

	if resp.StopReason != StopReasonToolUse {
		t.Errorf("stop reason = %q", resp.StopReason)
	}
	if len(resp.Content) != 2 || resp.Content[1].ToolName != "run_tests" {
		t.Fatalf("unexpected content: %#v", resp.Content)
	}
	if resp.Usage.InputTokens != 50 || resp.Usage.OutputTokens != 10 || resp.Usage.CacheReadTokens != 12 {
		t.Errorf("unexpected usage: %#v", resp.Usage)
	}
}

func TestOpenAIStream(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":""}}]}}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]}}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}}]}}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"deepseek-chat","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":8}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeBody(t, r)
		if body["stream"] != true {
			t.Errorf("expected stream=true")
		}
		if body["stream_options"] == nil {
			t.Errorf("expected stream_options.include_usage")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sse)
	}))
	defer srv.Close()

	p := NewOpenAIProvider("deepseek", ProviderConfig{BaseURL: srv.URL, APIKey: "k"})
	ch, err := p.ChatStream(context.Background(), &Request{Model: "deepseek-chat", Messages: []Message{TextMessage(RoleUser, "hi")}})
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	events := collect(t, ch)

	var text strings.Builder
	var toolEnd *StreamEvent
	var final *Response
	var usageEv *Usage
	for i := range events {
		ev := &events[i]
		switch ev.Type {
		case StreamTextDelta:
			text.WriteString(ev.Text)
		case StreamToolUseEnd:
			toolEnd = ev
		case StreamUsage:
			usageEv = ev.Usage
		case StreamMessageEnd:
			final = ev.Response
		}
	}
	if text.String() != "Hello" {
		t.Errorf("text = %q", text.String())
	}
	if toolEnd == nil || toolEnd.ToolUseID != "call_1" || string(toolEnd.Input) != `{"path":"a.go"}` {
		t.Fatalf("unexpected tool end: %#v", toolEnd)
	}
	if usageEv == nil || usageEv.InputTokens != 20 || usageEv.OutputTokens != 5 || usageEv.CacheReadTokens != 8 {
		t.Errorf("unexpected usage event: %#v", usageEv)
	}
	if final == nil || final.StopReason != StopReasonToolUse || len(final.Content) != 2 {
		t.Fatalf("unexpected final: %#v", final)
	}
}

func TestGatewayFallbackAndRetry(t *testing.T) {
	var primaryCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		http.Error(w, `{"type":"error","error":{"type":"api_error","message":"boom"}}`, http.StatusInternalServerError)
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"chatcmpl-2","model":"gpt-4o-mini",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"backup answer"}}],
			"usage":{"prompt_tokens":1000,"completion_tokens":500}
		}`)
	}))
	defer backup.Close()

	g, err := NewGateway(GatewayConfig{
		DefaultModel: "primary",
		Providers: map[string]ProviderConfig{
			"anthropic": {Type: "anthropic", BaseURL: primary.URL, APIKey: "k", Timeout: 5 * time.Second},
			"openai":    {Type: "openai", BaseURL: backup.URL, APIKey: "k", Timeout: 5 * time.Second},
		},
		Models: map[string]ModelConfig{
			"primary": {Provider: "anthropic", Model: "claude-sonnet-4-6", MaxTokens: 1024, InputCostPerMTok: 10, OutputCostPerMTok: 20},
			"backup":  {Provider: "openai", Model: "gpt-4o-mini", MaxTokens: 1024, InputCostPerMTok: 2, OutputCostPerMTok: 4},
		},
		Fallbacks:  map[string][]string{"primary": {"backup"}},
		Timeout:    5 * time.Second,
		MaxRetries: 1,
	}, nil)
	if err != nil {
		t.Fatalf("new gateway: %v", err)
	}

	resp, err := g.Chat(context.Background(), &Request{Model: "primary", Messages: []Message{TextMessage(RoleUser, "hi")}})
	if err != nil {
		t.Fatalf("chat failed: %v", err)
	}
	if got := primaryCalls.Load(); got != 2 {
		t.Errorf("expected 2 primary attempts (1 retry), got %d", got)
	}
	if resp.Model != "backup" {
		t.Errorf("model = %q", resp.Model)
	}
	if resp.Content[0].Text != "backup answer" {
		t.Errorf("unexpected content: %#v", resp.Content)
	}
	wantCost := 1000.0/1e6*2 + 500.0/1e6*4
	if diff := resp.CostUSD - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("cost = %v, want %v", resp.CostUSD, wantCost)
	}
}

func TestGatewayStreamFallback(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "overloaded", http.StatusServiceUnavailable)
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, strings.Join([]string{
			`data: {"id":"c1","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
			"",
			`data: {"id":"c1","model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			"",
			`data: {"id":"c1","model":"gpt-4o-mini","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n"))
	}))
	defer backup.Close()

	g, err := NewGateway(GatewayConfig{
		Providers: map[string]ProviderConfig{
			"anthropic": {Type: "anthropic", BaseURL: primary.URL, APIKey: "k"},
			"openai":    {Type: "openai", BaseURL: backup.URL, APIKey: "k"},
		},
		Models: map[string]ModelConfig{
			"primary": {Provider: "anthropic", Model: "claude-x", InputCostPerMTok: 1, OutputCostPerMTok: 1},
			"backup":  {Provider: "openai", Model: "gpt-x", InputCostPerMTok: 1, OutputCostPerMTok: 1},
		},
		Fallbacks:  map[string][]string{"primary": {"backup"}},
		Timeout:    5 * time.Second,
		MaxRetries: 0,
	}, nil)
	if err != nil {
		t.Fatalf("new gateway: %v", err)
	}

	ch, err := g.ChatStream(context.Background(), &Request{Model: "primary", Messages: []Message{TextMessage(RoleUser, "hi")}})
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	events := collect(t, ch)
	var final *Response
	for _, ev := range events {
		if ev.Type == StreamMessageEnd {
			final = ev.Response
		}
	}
	if final == nil || final.Content[0].Text != "ok" || final.Model != "backup" {
		t.Fatalf("unexpected final: %#v", final)
	}
	if final.CostUSD <= 0 {
		t.Errorf("expected non-zero cost, got %v", final.CostUSD)
	}
}

func TestGatewayRouteResolution(t *testing.T) {
	g, err := NewGateway(GatewayConfig{
		DefaultModel: "claude-sonnet-4-6",
		Providers: map[string]ProviderConfig{
			"anthropic": {Type: "anthropic"},
			"openai":    {Type: "openai"},
			"deepseek":  {Type: "openai"},
		},
		Models: map[string]ModelConfig{
			"claude-sonnet-4-6": {Provider: "anthropic", Model: "claude-sonnet-4-6", MaxTokens: 8192},
			"deepseek-chat":     {Provider: "deepseek", Model: "deepseek-chat", MaxTokens: 4096},
		},
	}, nil)
	if err != nil {
		t.Fatalf("new gateway: %v", err)
	}

	r, err := g.Route("")
	if err != nil || r.Model != "claude-sonnet-4-6" || r.Provider != "anthropic" {
		t.Fatalf("default route: %#v err=%v", r, err)
	}
	r, err = g.Route("openai/gpt-4o-mini")
	if err != nil || r.Provider != "openai" || r.UpstreamModel != "gpt-4o-mini" || r.MaxTokens != 8192 {
		t.Fatalf("prefixed route: %#v err=%v", r, err)
	}
	if _, err := g.Route("nope/nope"); err == nil {
		t.Errorf("expected error for unknown model")
	}
	if got := g.Models(); len(got) != 2 {
		t.Errorf("models = %v", got)
	}
}

func collect(t *testing.T, ch <-chan StreamEvent) []StreamEvent {
	t.Helper()
	var out []StreamEvent
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timeout:
			t.Fatal("timed out collecting stream events")
		}
	}
}
