package coding

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
	"zvv/pkg/sandbox"
	"zvv/pkg/toolcall"
)

type scriptedGateway struct {
	responses []*llm.Response
	requests  []*llm.Request
}

func (f *scriptedGateway) Chat(context.Context, *llm.Request) (*llm.Response, error) {
	return nil, errors.New("not implemented")
}

func (f *scriptedGateway) ChatStream(_ context.Context, req *llm.Request) (<-chan llm.StreamEvent, error) {
	f.requests = append(f.requests, req)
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

func (f *scriptedGateway) DefaultModel() string               { return "scripted" }
func (f *scriptedGateway) Models() []string                   { return []string{"scripted"} }
func (f *scriptedGateway) Route(string) (llm.ModelRoute, error) { return llm.ModelRoute{Model: "scripted"}, nil }

func TestCodingAgentEndToEndWithScriptedLLM(t *testing.T) {
	workRoot := t.TempDir()
	sb := sandbox.NewDockerSandbox(sandbox.DockerConfig{WorkRoot: workRoot})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := sb.Health(ctx); err != nil {
		t.Skipf("docker unavailable: %v", err)
	}

	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	gw := &scriptedGateway{responses: []*llm.Response{
		{
			ID: "r1", Model: "scripted", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{
				llm.ToolUseBlock("c1", "write_file", json.RawMessage(`{"path":"main.go","content":"package main\n\nfunc main() {}\n"}`)),
			},
			Usage: llm.Usage{InputTokens: 100, OutputTokens: 20}, CostUSD: 0.001,
		},
		{
			ID: "r2", Model: "scripted", StopReason: llm.StopReasonToolUse,
			Content: []llm.ContentBlock{
				llm.ToolUseBlock("c2", "read_file", json.RawMessage(`{"path":"main.go"}`)),
			},
			Usage: llm.Usage{InputTokens: 150, OutputTokens: 15}, CostUSD: 0.001,
		},
		{
			ID: "r3", Model: "scripted", StopReason: llm.StopReasonEndTurn,
			Content: []llm.ContentBlock{llm.TextBlock("Created main.go after verifying its content.")},
			Usage:   llm.Usage{InputTokens: 200, OutputTokens: 10}, CostUSD: 0.001,
		},
	}}

	agentImpl, err := agent.Build(Name, agent.Deps{LLM: gw, Tools: reg, Sandbox: sb})
	if err != nil {
		t.Fatalf("build agent: %v", err)
	}

	var events []agent.Event
	rc := &agent.RunContext{
		Input: agent.RunInput{
			TenantID: "t1", SessionID: "agent-e2e", RunID: "run-1", Agent: Name,
			Prompt: "Create a minimal main.go file", Budget: agent.Budget{MaxSteps: 10},
		},
		Emit: func(_ context.Context, ev agent.Event) error {
			events = append(events, ev)
			return nil
		},
	}
	res, err := agentImpl.Run(ctx, rc)
	if err != nil {
		t.Fatalf("agent run: %v", err)
	}
	if res.Status != agent.RunStatusCompleted || !strings.Contains(res.Output, "Created main.go") {
		t.Fatalf("unexpected result: %#v", res)
	}
	if res.Steps != 3 || res.Usage.InputTokens != 450 || res.Usage.OutputTokens != 45 {
		t.Errorf("unexpected usage/steps: %#v steps=%d", res.Usage, res.Steps)
	}

	// workspace file persisted under session dir
	got, err := os.ReadFile(filepath.Join(workRoot, "sessions", "agent-e2e", "main.go"))
	if err != nil {
		t.Fatalf("workspace file missing: %v", err)
	}
	if !strings.Contains(string(got), "package main") {
		t.Errorf("unexpected file content: %q", string(got))
	}

	// requests carry system prompt, tool specs and tool results
	if len(gw.requests) != 3 {
		t.Fatalf("requests = %d", len(gw.requests))
	}
	req0 := gw.requests[0]
	if !strings.Contains(req0.System, "isolated Linux sandbox") || !strings.Contains(req0.System, "## Skill: coding") {
		t.Errorf("system prompt missing base or skill content")
	}
	if len(req0.Tools) < len(codingToolNames) {
		t.Errorf("expected coding tools in request, got %d", len(req0.Tools))
	}
	req2 := gw.requests[2]
	lastMsg := req2.Messages[len(req2.Messages)-1]
	if lastMsg.Content[0].Type != llm.BlockToolResult || !strings.Contains(lastMsg.Content[0].Content, "package main") {
		t.Errorf("tool result not fed back to model: %#v", lastMsg)
	}

	var sawCompleted bool
	for _, ev := range events {
		if ev.Type == agent.EventStateChanged {
			var p agent.StateChangedPayload
			_ = json.Unmarshal(ev.Payload, &p)
			if p.To == agent.StateCompleted {
				sawCompleted = true
			}
		}
	}
	if !sawCompleted {
		t.Errorf("agent loop should emit a state change to completed")
	}
}
