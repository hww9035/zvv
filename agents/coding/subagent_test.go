package coding

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"zvv/pkg/agent"
	"zvv/pkg/toolcall"
)

type stubSubAgent struct {
	lastInput agent.RunInput
	called    bool
	runID     string
}

func (s *stubSubAgent) Name() string        { return "explorer" }
func (s *stubSubAgent) Description() string { return "stub explorer" }
func (s *stubSubAgent) Run(ctx context.Context, rc *agent.RunContext) (*agent.RunResult, error) {
	s.called = true
	s.lastInput = rc.Input
	s.runID = rc.Input.RunID
	if rc.Emit != nil {
		_ = rc.Emit(ctx, agent.Event{Type: agent.EventTextDelta, Payload: json.RawMessage(`{"text":"looking"}`)})
	}
	return &agent.RunResult{Status: agent.RunStatusCompleted, Output: "exploration report: main.go is at the root", Steps: 2}, nil
}

func TestSpawnAgentTool(t *testing.T) {
	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	stub := &stubSubAgent{}
	deps := agent.Deps{Tools: reg, Agents: agent.NewResolver(stub)}
	if _, err := New(deps); err != nil {
		t.Fatalf("new coding agent: %v", err)
	}
	if _, ok := reg.Get(spawnAgentToolName); !ok {
		t.Fatalf("spawn_agent tool not registered")
	}

	var parentEvents []agent.Event
	parentEmit := agent.EventSink(func(_ context.Context, ev agent.Event) error {
		parentEvents = append(parentEvents, ev)
		return nil
	})
	ctx := toolcall.WithEnv(context.Background(), &toolcall.ExecEnv{
		TenantID: "t1", SessionID: "s1", RunID: "parent-run", Agent: "coding",
		Extra: map[string]any{"parent_emit": parentEmit, "depth": 0, "model": "deepseek-chat"},
	})

	res, err := reg.Execute(ctx, toolcall.Call{
		ID: "call_1", Name: spawnAgentToolName,
		Input:     json.RawMessage(`{"agent":"explorer","prompt":"find the main file","max_steps":5}`),
		TenantID:  "t1",
		SessionID: "s1",
		RunID:     "parent-run",
		Agent:     "coding",
	})
	if err != nil {
		t.Fatalf("execute spawn_agent: %v", err)
	}
	if res.IsError {
		t.Fatalf("spawn_agent failed: %s", res.Content)
	}
	if !strings.Contains(res.Content, "exploration report") {
		t.Errorf("unexpected content: %q", res.Content)
	}
	if subRunID, _ := res.Metadata["sub_run_id"].(string); !strings.HasPrefix(subRunID, "parent-run-sub-") {
		t.Errorf("unexpected sub_run_id: %v", res.Metadata["sub_run_id"])
	}

	if !stub.called {
		t.Fatalf("stub sub-agent was not called")
	}
	if stub.lastInput.Agent != "explorer" || stub.lastInput.Prompt != "find the main file" {
		t.Errorf("unexpected sub input: %#v", stub.lastInput)
	}
	if stub.lastInput.Budget.MaxSteps != 5 {
		t.Errorf("sub budget max steps = %d", stub.lastInput.Budget.MaxSteps)
	}
	if stub.lastInput.Metadata["depth"] != "1" || stub.lastInput.Metadata["parent_run_id"] != "parent-run" {
		t.Errorf("unexpected metadata: %#v", stub.lastInput.Metadata)
	}
	if stub.lastInput.Model != "deepseek-chat" {
		t.Errorf("model not inherited: %q", stub.lastInput.Model)
	}
	if len(parentEvents) != 1 || parentEvents[0].RunID != stub.runID {
		t.Errorf("child events should carry the sub run id, got %#v (subRunID=%s)", parentEvents, stub.runID)
	}

	// depth limit
	deepCtx := toolcall.WithEnv(context.Background(), &toolcall.ExecEnv{
		TenantID: "t1", SessionID: "s1", RunID: "parent-run", Agent: "coding",
		Extra: map[string]any{"depth": maxSubAgentDepth},
	})
	res, _ = reg.Execute(deepCtx, toolcall.Call{
		ID: "call_2", Name: spawnAgentToolName,
		Input: json.RawMessage(`{"agent":"explorer","prompt":"x"}`),
	})
	if !res.IsError || !strings.Contains(res.Content, "maximum sub-agent depth") {
		t.Errorf("expected depth limit error, got %#v", res)
	}
}
