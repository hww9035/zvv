package coding

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
	"zvv/pkg/toolcall"
)

type stubSubAgent struct {
	lastInput agent.RunInput
	called    bool
	runID     string
	result    *agent.RunResult // 非空时返回该结果，否则返回默认报告
	err       error            // 非空时 Run 返回该错误
	saveCP    bool             // 为 true 时模拟 Loop 在运行中保存检查点
}

func (s *stubSubAgent) Name() string        { return "explorer" }
func (s *stubSubAgent) Description() string { return "stub explorer" }
func (s *stubSubAgent) Run(ctx context.Context, rc *agent.RunContext) (*agent.RunResult, error) {
	s.called = true
	s.lastInput = rc.Input
	s.runID = rc.Input.RunID
	if s.saveCP && rc.Checkpoint != nil {
		if err := rc.Checkpoint(ctx, agent.Checkpoint{RunID: rc.Input.RunID, Step: 1, State: agent.StateToolCall}); err != nil {
			return nil, err
		}
	}
	if rc.Emit != nil {
		_ = rc.Emit(ctx, agent.Event{Type: agent.EventTextDelta, Payload: json.RawMessage(`{"text":"looking"}`)})
	}
	if s.err != nil {
		return nil, s.err
	}
	if s.result != nil {
		return s.result, nil
	}
	return &agent.RunResult{Status: agent.RunStatusCompleted, Output: "exploration report: main.go is at the root", Steps: 2}, nil
}

// fakeSubRunStore 是内存版 agent.SubRunStore，用于验证子运行生命周期与断点续跑。
type fakeSubRunStore struct {
	records     map[string]*agent.SubRunRecord
	checkpoints map[string]*agent.Checkpoint
	created     []agent.SubRunRecord
	finished    []agent.SubRunRecord
}

func newFakeSubRunStore() *fakeSubRunStore {
	return &fakeSubRunStore{
		records:     map[string]*agent.SubRunRecord{},
		checkpoints: map[string]*agent.Checkpoint{},
	}
}

func (f *fakeSubRunStore) GetSubRun(_ context.Context, id string) (*agent.SubRunRecord, error) {
	if rec, ok := f.records[id]; ok {
		c := *rec
		return &c, nil
	}
	return nil, agent.ErrSubRunNotFound
}

func (f *fakeSubRunStore) CreateSubRun(_ context.Context, rec agent.SubRunRecord) error {
	c := rec
	f.records[rec.ID] = &c
	f.created = append(f.created, rec)
	return nil
}

func (f *fakeSubRunStore) FinishSubRun(_ context.Context, rec agent.SubRunRecord) error {
	f.finished = append(f.finished, rec)
	if _, ok := f.records[rec.ID]; ok {
		c := rec
		f.records[rec.ID] = &c
	}
	return nil
}

func (f *fakeSubRunStore) SaveCheckpoint(_ context.Context, cp agent.Checkpoint) error {
	c := cp
	f.checkpoints[cp.RunID] = &c
	return nil
}

func (f *fakeSubRunStore) LoadCheckpoint(_ context.Context, runID string) (*agent.Checkpoint, error) {
	if cp, ok := f.checkpoints[runID]; ok {
		c := *cp
		return &c, nil
	}
	return nil, agent.ErrSubRunNotFound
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

func TestSpawnAgentDeterministicIDAndReuse(t *testing.T) {
	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	stub := &stubSubAgent{result: &agent.RunResult{
		Status:  agent.RunStatusCompleted,
		Output:  "report: found 3 files",
		Steps:   3,
		Usage:   llm.Usage{InputTokens: 50, OutputTokens: 10},
		CostUSD: 0.02,
	}}
	store := newFakeSubRunStore()
	deps := agent.Deps{Tools: reg, Agents: agent.NewResolver(stub), SubRuns: store}
	if _, err := New(deps); err != nil {
		t.Fatalf("new coding agent: %v", err)
	}
	ctx := toolcall.WithEnv(context.Background(), &toolcall.ExecEnv{
		TenantID: "t1", SessionID: "s1", RunID: "parent-run", Agent: "coding",
		Extra: map[string]any{
			"depth": 0, "model": "deepseek-chat",
			agent.ExtraStepKey: 3, agent.ExtraToolIndexKey: 1,
		},
	})
	call := toolcall.Call{
		ID: "call_1", Name: spawnAgentToolName,
		Input:     json.RawMessage(`{"agent":"explorer","prompt":"find X"}`),
		TenantID:  "t1",
		SessionID: "s1",
		RunID:     "parent-run",
		Agent:     "coding",
	}

	res, err := reg.Execute(ctx, call)
	if err != nil || res.IsError {
		t.Fatalf("spawn_agent failed: err=%v res=%#v", err, res)
	}
	subID, _ := res.Metadata["sub_run_id"].(string)
	if !strings.HasPrefix(subID, "parent-run-sub-3-1-") {
		t.Errorf("sub_run_id should be deterministic from step/tool_index, got %q", subID)
	}
	if len(store.created) != 1 || store.created[0].ID != subID || store.created[0].ParentRunID != "parent-run" ||
		store.created[0].Status != agent.RunStatusRunning {
		t.Errorf("unexpected created records: %#v", store.created)
	}
	if len(store.finished) != 1 || store.finished[0].Status != agent.RunStatusCompleted ||
		store.finished[0].Output != "report: found 3 files" || store.finished[0].Steps != 3 || store.finished[0].CostUSD != 0.02 {
		t.Errorf("unexpected finished records: %#v", store.finished)
	}

	// 相同位置与相同任务再次执行：应直接复用已完成结果，不再调用子 Agent。
	stub.called = false
	res2, err := reg.Execute(ctx, call)
	if err != nil || res2.IsError {
		t.Fatalf("second spawn_agent failed: err=%v res=%#v", err, res2)
	}
	if stub.called {
		t.Errorf("completed sub-run should be reused without re-execution")
	}
	if res2.Content != res.Content {
		t.Errorf("reused content mismatch: %q vs %q", res2.Content, res.Content)
	}
	if got, _ := res2.Metadata["sub_run_id"].(string); got != subID {
		t.Errorf("reused sub_run_id mismatch: %q vs %q", got, subID)
	}
	if u, ok := res2.Metadata[agent.MetaUsageKey].(llm.Usage); !ok || u.InputTokens != 50 || u.OutputTokens != 10 {
		t.Errorf("reused usage metadata mismatch: %#v", res2.Metadata[agent.MetaUsageKey])
	}
}

func TestSpawnAgentResumesFromCheckpoint(t *testing.T) {
	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	stub := &stubSubAgent{saveCP: true}
	store := newFakeSubRunStore()
	deps := agent.Deps{Tools: reg, Agents: agent.NewResolver(stub), SubRuns: store}
	if _, err := New(deps); err != nil {
		t.Fatalf("new coding agent: %v", err)
	}
	env := &toolcall.ExecEnv{
		TenantID: "t1", SessionID: "s1", RunID: "parent-run", Agent: "coding",
		Extra: map[string]any{
			"depth": 0, "model": "deepseek-chat",
			agent.ExtraStepKey: 2, agent.ExtraToolIndexKey: 0,
		},
	}
	subID := deterministicSubRunID("parent-run", env, "explorer", "continue work")
	store.records[subID] = &agent.SubRunRecord{
		ID: subID, ParentRunID: "parent-run", SessionID: "s1", TenantID: "t1",
		Agent: "explorer", Prompt: "continue work", Status: agent.RunStatusRunning,
	}
	store.checkpoints[subID] = &agent.Checkpoint{
		RunID: subID, Step: 1, State: agent.StateCallingModel,
		Messages: []llm.Message{llm.UserMessage(llm.TextBlock("continue work"))},
	}
	ctx := toolcall.WithEnv(context.Background(), env)
	res, err := reg.Execute(ctx, toolcall.Call{
		ID: "call_1", Name: spawnAgentToolName,
		Input:     json.RawMessage(`{"agent":"explorer","prompt":"continue work"}`),
		TenantID:  "t1",
		SessionID: "s1",
		RunID:     "parent-run",
		Agent:     "coding",
	})
	if err != nil || res.IsError {
		t.Fatalf("resumed spawn_agent failed: err=%v res=%#v", err, res)
	}
	if len(store.created) != 0 {
		t.Errorf("existing sub-run record should not be re-created: %#v", store.created)
	}
	if !stub.called {
		t.Fatalf("stub sub-agent was not called")
	}
	if stub.lastInput.RunID != subID {
		t.Errorf("sub run id = %q, want %q", stub.lastInput.RunID, subID)
	}
	if stub.lastInput.Resume == nil || stub.lastInput.Resume.Step != 1 {
		t.Errorf("sub-agent should resume from checkpoint, got %#v", stub.lastInput.Resume)
	}
	if cp := store.checkpoints[subID]; cp == nil || cp.Step != 1 {
		t.Errorf("checkpoint callback should save into store, got %#v", cp)
	}
	if len(store.finished) != 1 || store.finished[0].Status != agent.RunStatusCompleted {
		t.Errorf("unexpected finished records: %#v", store.finished)
	}
}

func TestSpawnAgentFailureMarksSubRunFailed(t *testing.T) {
	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	stub := &stubSubAgent{err: errors.New("boom")}
	store := newFakeSubRunStore()
	deps := agent.Deps{Tools: reg, Agents: agent.NewResolver(stub), SubRuns: store}
	if _, err := New(deps); err != nil {
		t.Fatalf("new coding agent: %v", err)
	}
	ctx := toolcall.WithEnv(context.Background(), &toolcall.ExecEnv{
		TenantID: "t1", SessionID: "s1", RunID: "parent-run", Agent: "coding",
		Extra: map[string]any{"depth": 0, agent.ExtraStepKey: 1, agent.ExtraToolIndexKey: 0},
	})
	res, err := reg.Execute(ctx, toolcall.Call{
		ID: "call_1", Name: spawnAgentToolName,
		Input:     json.RawMessage(`{"agent":"explorer","prompt":"fail please"}`),
		TenantID:  "t1",
		SessionID: "s1",
		RunID:     "parent-run",
		Agent:     "coding",
	})
	if err != nil {
		t.Fatalf("execute spawn_agent: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "boom") {
		t.Errorf("expected IsError result with failure cause, got %#v", res)
	}
	if len(store.finished) != 1 || store.finished[0].Status != agent.RunStatusFailed {
		t.Errorf("failed sub-run should be persisted as failed, got %#v", store.finished)
	}
}
