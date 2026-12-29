package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"zvv/pkg/llm"
	"zvv/pkg/toolcall"
)

type fakeGateway struct {
	responses []*llm.Response
	requests  []*llm.Request
	err       error
}

func (f *fakeGateway) Chat(_ context.Context, req *llm.Request) (*llm.Response, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeGateway) ChatStream(_ context.Context, req *llm.Request) (<-chan llm.StreamEvent, error) {
	f.requests = append(f.requests, req)
	if f.err != nil {
		return nil, f.err
	}
	idx := len(f.requests) - 1
	if idx >= len(f.responses) {
		return nil, errors.New("no scripted response")
	}
	resp := f.responses[idx]
	ch := make(chan llm.StreamEvent, 16)
	go func() {
		defer close(ch)
		for _, b := range resp.Content {
			if b.Type == llm.BlockText {
				ch <- llm.StreamEvent{Type: llm.StreamTextDelta, Text: b.Text}
			}
		}
		ch <- llm.StreamEvent{Type: llm.StreamMessageEnd, Response: resp, Usage: &resp.Usage}
	}()
	return ch, nil
}

func (f *fakeGateway) DefaultModel() string { return "fake-model" }
func (f *fakeGateway) Models() []string     { return []string{"fake-model"} }
func (f *fakeGateway) Route(string) (llm.ModelRoute, error) {
	return llm.ModelRoute{Model: "fake-model"}, nil
}

func newRegistryWithEcho(t *testing.T) *toolcall.Manager {
	t.Helper()
	m := toolcall.NewManager(toolcall.ManagerOptions{})
	err := m.Register(context.Background(), toolcall.Tool{
		Name:        "echo",
		Description: "echo",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
		Handler: func(_ context.Context, call toolcall.Call) (*toolcall.Result, error) {
			var in struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(call.Input, &in)
			return &toolcall.Result{Content: "echo:" + in.Text}, nil
		},
	})
	if err != nil {
		t.Fatalf("register echo: %v", err)
	}
	return m
}

func TestLoopToolCallAndCompletion(t *testing.T) {
	gw := &fakeGateway{responses: []*llm.Response{
		{
			ID: "r1", Model: "fake-model", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{
				llm.TextBlock("let me echo"),
				llm.ToolUseBlock("call_1", "echo", json.RawMessage(`{"text":"hi"}`)),
			},
			Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}, CostUSD: 0.001,
		},
		{
			ID: "r2", Model: "fake-model", StopReason: llm.StopReasonEndTurn,
			Content: []llm.ContentBlock{llm.TextBlock("final answer")},
			Usage:   llm.Usage{InputTokens: 20, OutputTokens: 10}, CostUSD: 0.002,
		},
	}}
	loop := NewLoop(gw, newRegistryWithEcho(t), nil)

	var events []Event
	var checkpoints []Checkpoint
	rc := &RunContext{
		Input: RunInput{
			TenantID: "t1", SessionID: "s1", RunID: "run1", Agent: "test",
			Prompt: "do it", Model: "fake-model",
			Budget: Budget{MaxSteps: 5, MaxCostUSD: 1},
		},
		Emit: func(_ context.Context, ev Event) error {
			events = append(events, ev)
			return nil
		},
		Checkpoint: func(_ context.Context, cp Checkpoint) error {
			checkpoints = append(checkpoints, cp)
			return nil
		},
	}
	res, err := loop.Run(context.Background(), rc, LoopConfig{Model: "fake-model", SystemPrompt: "sys"})
	if err != nil {
		t.Fatalf("loop run: %v", err)
	}
	if res.Status != RunStatusCompleted || res.Output != "final answer" {
		t.Fatalf("unexpected result: %#v", res)
	}
	if res.Usage.InputTokens != 30 || res.Usage.OutputTokens != 15 || res.Steps != 2 {
		t.Errorf("usage = %#v steps = %d", res.Usage, res.Steps)
	}
	if res.CostUSD < 0.0029 || res.CostUSD > 0.0031 {
		t.Errorf("cost = %v", res.CostUSD)
	}

	// second request must contain assistant tool_use + user tool_result
	if len(gw.requests) != 2 {
		t.Fatalf("requests = %d", len(gw.requests))
	}
	msgs := gw.requests[1].Messages
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages in 2nd request, got %d: %#v", len(msgs), msgs)
	}
	if msgs[1].Role != llm.RoleAssistant || msgs[1].Content[1].Type != llm.BlockToolUse {
		t.Errorf("unexpected assistant message: %#v", msgs[1])
	}
	if msgs[2].Role != llm.RoleUser || msgs[2].Content[0].Type != llm.BlockToolResult || msgs[2].Content[0].Content != "echo:hi" {
		t.Errorf("unexpected tool result message: %#v", msgs[2])
	}

	var sawToolEnd, sawCompleted bool
	for _, ev := range events {
		switch ev.Type {
		case EventToolCallEnd:
			var p ToolCallPayload
			_ = json.Unmarshal(ev.Payload, &p)
			if p.Output == "echo:hi" && !p.IsError {
				sawToolEnd = true
			}
		case EventStateChanged:
			var p StateChangedPayload
			_ = json.Unmarshal(ev.Payload, &p)
			if p.To == StateCompleted {
				sawCompleted = true
			}
		}
	}
	if !sawToolEnd || !sawCompleted {
		t.Errorf("missing expected events: toolEnd=%v completed=%v", sawToolEnd, sawCompleted)
	}
	if len(checkpoints) < 3 {
		t.Errorf("expected checkpoints, got %d", len(checkpoints))
	}
}

func TestLoopBudgetExceeded(t *testing.T) {
	gw := &fakeGateway{responses: []*llm.Response{
		{
			ID: "r1", Model: "fake-model", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{llm.ToolUseBlock("c1", "echo", json.RawMessage(`{"text":"x"}`))},
		},
		{
			ID: "r2", Model: "fake-model", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{llm.ToolUseBlock("c2", "echo", json.RawMessage(`{"text":"y"}`))},
		},
	}}
	loop := NewLoop(gw, newRegistryWithEcho(t), nil)
	rc := &RunContext{
		Input: RunInput{
			TenantID: "t1", SessionID: "s1", RunID: "run1", Agent: "test",
			Prompt: "loop forever", Model: "fake-model",
			Budget: Budget{MaxSteps: 2},
		},
	}
	_, err := loop.Run(context.Background(), rc, LoopConfig{Model: "fake-model"})
	var be *BudgetExceededError
	if !errors.As(err, &be) {
		t.Fatalf("expected BudgetExceededError, got %v", err)
	}
	if len(gw.requests) != 2 {
		t.Errorf("expected 2 model calls, got %d", len(gw.requests))
	}
}

// newRegistryWithSubUsage 构造一个回报子运行用量的工具，模拟 spawn_agent 的 Metadata 约定。
func newRegistryWithSubUsage(t *testing.T, subUsage llm.Usage, subCost float64) *toolcall.Manager {
	t.Helper()
	m := toolcall.NewManager(toolcall.ManagerOptions{})
	err := m.Register(context.Background(), toolcall.Tool{
		Name:        "spawn",
		Description: "spawn sub-agent",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Handler: func(_ context.Context, _ toolcall.Call) (*toolcall.Result, error) {
			return &toolcall.Result{
				Content: "sub report",
				Metadata: map[string]any{
					MetaUsageKey: subUsage,
					MetaCostKey:  subCost,
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("register spawn: %v", err)
	}
	return m
}

func TestLoopMergesSubRunUsage(t *testing.T) {
	gw := &fakeGateway{responses: []*llm.Response{
		{
			ID: "r1", Model: "fake-model", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{llm.ToolUseBlock("c1", "spawn", json.RawMessage(`{}`))},
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5}, CostUSD: 0.001,
		},
		{
			ID: "r2", Model: "fake-model", StopReason: llm.StopReasonEndTurn,
			Content: []llm.ContentBlock{llm.TextBlock("final answer")},
			Usage:   llm.Usage{InputTokens: 20, OutputTokens: 10}, CostUSD: 0.002,
		},
	}}
	reg := newRegistryWithSubUsage(t, llm.Usage{InputTokens: 100, OutputTokens: 50}, 0.5)
	loop := NewLoop(gw, reg, nil)

	var checkpoints []Checkpoint
	rc := &RunContext{
		Input: RunInput{
			TenantID: "t1", SessionID: "s1", RunID: "run1", Agent: "test",
			Prompt: "delegate", Model: "fake-model",
			Budget: Budget{MaxSteps: 5, MaxCostUSD: 1},
		},
		Checkpoint: func(_ context.Context, cp Checkpoint) error {
			checkpoints = append(checkpoints, cp)
			return nil
		},
	}
	res, err := loop.Run(context.Background(), rc, LoopConfig{Model: "fake-model"})
	if err != nil {
		t.Fatalf("loop run: %v", err)
	}
	if res.Status != RunStatusCompleted || res.Steps != 2 {
		t.Fatalf("unexpected result: %#v", res)
	}
	if res.Usage.InputTokens != 130 || res.Usage.OutputTokens != 65 {
		t.Errorf("usage should include sub-run usage, got %#v", res.Usage)
	}
	if res.CostUSD < 0.5029 || res.CostUSD > 0.5031 {
		t.Errorf("cost should include sub-run cost, got %v", res.CostUSD)
	}
	if len(checkpoints) == 0 || checkpoints[len(checkpoints)-1].Usage.InputTokens != 130 {
		t.Errorf("checkpoint should persist merged usage, got %#v", checkpoints)
	}
}

func TestLoopBudgetExceededBySubRunUsage(t *testing.T) {
	gw := &fakeGateway{responses: []*llm.Response{
		{
			ID: "r1", Model: "fake-model", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{llm.ToolUseBlock("c1", "spawn", json.RawMessage(`{}`))},
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5}, CostUSD: 0.1,
		},
		{
			ID: "r2", Model: "fake-model", StopReason: llm.StopReasonEndTurn,
			Content: []llm.ContentBlock{llm.TextBlock("should not be reached")},
		},
	}}
	reg := newRegistryWithSubUsage(t, llm.Usage{InputTokens: 500, OutputTokens: 200}, 0.5)
	loop := NewLoop(gw, reg, nil)
	rc := &RunContext{
		Input: RunInput{
			TenantID: "t1", SessionID: "s1", RunID: "run1", Agent: "test",
			Prompt: "delegate", Model: "fake-model",
			Budget: Budget{MaxSteps: 5, MaxCostUSD: 0.4},
		},
	}
	_, err := loop.Run(context.Background(), rc, LoopConfig{Model: "fake-model"})
	var be *BudgetExceededError
	if !errors.As(err, &be) {
		t.Fatalf("expected BudgetExceededError, got %v", err)
	}
	if len(gw.requests) != 1 {
		t.Errorf("expected loop to stop before second model call, got %d requests", len(gw.requests))
	}
}

func TestLoopInjectsToolPosition(t *testing.T) {
	type pos struct{ step, idx int }
	var got []pos
	m := toolcall.NewManager(toolcall.ManagerOptions{})
	err := m.Register(context.Background(), toolcall.Tool{
		Name:        "pos",
		Description: "record position",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Handler: func(ctx context.Context, _ toolcall.Call) (*toolcall.Result, error) {
			env := toolcall.EnvFrom(ctx)
			step, _ := env.Extra[ExtraStepKey].(int)
			idx, _ := env.Extra[ExtraToolIndexKey].(int)
			got = append(got, pos{step: step, idx: idx})
			return &toolcall.Result{Content: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("register pos: %v", err)
	}
	gw := &fakeGateway{responses: []*llm.Response{
		{
			ID: "r1", Model: "fake-model", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{
				llm.ToolUseBlock("c1", "pos", json.RawMessage(`{}`)),
				llm.ToolUseBlock("c2", "pos", json.RawMessage(`{}`)),
			},
		},
		{
			ID: "r2", Model: "fake-model", StopReason: llm.StopReasonEndTurn,
			Content: []llm.ContentBlock{llm.TextBlock("done")},
		},
	}}
	loop := NewLoop(gw, m, nil)
	env := &toolcall.ExecEnv{TenantID: "t1", SessionID: "s1", RunID: "run1", Agent: "test"}
	ctx := toolcall.WithEnv(context.Background(), env)
	rc := &RunContext{
		Input: RunInput{
			TenantID: "t1", SessionID: "s1", RunID: "run1", Agent: "test",
			Prompt: "p", Model: "fake-model", Budget: Budget{MaxSteps: 5},
		},
	}
	if _, err := loop.Run(ctx, rc, LoopConfig{Model: "fake-model"}); err != nil {
		t.Fatalf("loop run: %v", err)
	}
	if len(got) != 2 || got[0] != (pos{step: 1, idx: 0}) || got[1] != (pos{step: 1, idx: 1}) {
		t.Errorf("injected positions = %#v, want [{1 0} {1 1}]", got)
	}
}

func TestLoopCancel(t *testing.T) {
	gw := &fakeGateway{responses: []*llm.Response{
		{
			ID: "r1", Model: "fake-model", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{llm.ToolUseBlock("c1", "echo", json.RawMessage(`{"text":"x"}`))},
		},
	}}
	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	_ = reg.Register(context.Background(), toolcall.Tool{
		Name: "echo",
		Handler: func(ctx context.Context, _ toolcall.Call) (*toolcall.Result, error) {
			return &toolcall.Result{Content: "nope"}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	loop := NewLoop(gw, reg, nil)
	rc := &RunContext{
		Input: RunInput{TenantID: "t", SessionID: "s", RunID: "r", Agent: "a", Prompt: "hi"},
		Emit: func(_ context.Context, ev Event) error {
			if ev.Type == EventToolCallStart {
				cancel()
			}
			return nil
		},
	}
	res, err := loop.Run(ctx, rc, LoopConfig{})
	if err != nil {
		t.Fatalf("expected cancelled result, got err %v", err)
	}
	if res.Status != RunStatusCancelled {
		t.Errorf("status = %q", res.Status)
	}
}

func TestLoopResume(t *testing.T) {
	gw := &fakeGateway{responses: []*llm.Response{
		{
			ID: "r2", Model: "fake-model", StopReason: llm.StopReasonEndTurn,
			Content: []llm.ContentBlock{llm.TextBlock("resumed answer")},
			Usage:   llm.Usage{InputTokens: 5, OutputTokens: 2},
		},
	}}
	loop := NewLoop(gw, newTestRegistry(t), nil)
	cp := &Checkpoint{
		RunID: "run1", Step: 1, State: StateToolCall, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}, CostUSD: 0.01,
		Messages: []llm.Message{
			llm.UserMessage(llm.TextBlock("do it")),
			llm.AssistantMessage(llm.ToolUseBlock("c1", "echo", json.RawMessage(`{"text":"x"}`))),
			llm.UserMessage(llm.ToolResultBlock("c1", "echo:x", false)),
		},
	}
	rc := &RunContext{
		Input: RunInput{TenantID: "t", SessionID: "s", RunID: "run1", Agent: "a", Resume: cp},
	}
	res, err := loop.Run(context.Background(), rc, LoopConfig{})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if res.Status != RunStatusCompleted || res.Output != "resumed answer" {
		t.Fatalf("unexpected result: %#v", res)
	}
	if res.Usage.InputTokens != 15 || res.Usage.OutputTokens != 7 || res.Steps != 2 {
		t.Errorf("usage/steps wrong: %#v steps=%d", res.Usage, res.Steps)
	}
	if len(gw.requests) != 1 || len(gw.requests[0].Messages) != 3 {
		t.Errorf("resumed request should reuse checkpoint messages, got %#v", gw.requests)
	}
}

func newTestRegistry(t *testing.T) *toolcall.Manager {
	t.Helper()
	return newRegistryWithEcho(t)
}

func TestLoopAllowedTools(t *testing.T) {
	gw := &fakeGateway{responses: []*llm.Response{
		{
			ID: "r1", Model: "fake-model", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{llm.ToolUseBlock("c1", "blocked", json.RawMessage(`{}`))},
		},
		{
			ID: "r2", Model: "fake-model", StopReason: llm.StopReasonEndTurn,
			Content: []llm.ContentBlock{llm.TextBlock("ok")},
		},
	}}
	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	executed := false
	_ = reg.Register(context.Background(), toolcall.Tool{
		Name: "blocked",
		Handler: func(context.Context, toolcall.Call) (*toolcall.Result, error) {
			executed = true
			return &toolcall.Result{Content: "should not run"}, nil
		},
	})
	loop := NewLoop(gw, reg, nil)
	rc := &RunContext{
		Input: RunInput{TenantID: "t", SessionID: "s", RunID: "r", Agent: "a", Prompt: "hi"},
	}
	res, err := loop.Run(context.Background(), rc, LoopConfig{AllowedTools: []string{"echo"}})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	if executed {
		t.Errorf("disallowed tool must not execute")
	}
	if res.Status != RunStatusCompleted {
		t.Errorf("status = %q", res.Status)
	}
	last := gw.requests[1].Messages[len(gw.requests[1].Messages)-1]
	if !last.Content[0].IsError || !strings.Contains(last.Content[0].Content, "not allowed") {
		t.Errorf("expected denial tool result, got %#v", last.Content[0])
	}
}

var _ = strings.Contains
