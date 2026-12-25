package eval

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
)

type stubEvalGateway struct {
	responses []*llm.Response
}

func (f *stubEvalGateway) Chat(_ context.Context, req *llm.Request) (*llm.Response, error) {
	// judge request
	return &llm.Response{Content: []llm.ContentBlock{llm.TextBlock(`{"pass": true, "reason": "meets rubric"}`)}, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil
}
func (f *stubEvalGateway) ChatStream(_ context.Context, req *llm.Request) (<-chan llm.StreamEvent, error) {
	resp := f.responses[0]
	if len(f.responses) > 1 {
		f.responses = f.responses[1:]
	}
	ch := make(chan llm.StreamEvent, 8)
	go func() {
		defer close(ch)
		ch <- llm.StreamEvent{Type: llm.StreamMessageEnd, Response: resp, Usage: &resp.Usage}
	}()
	return ch, nil
}
func (f *stubEvalGateway) DefaultModel() string               { return "stub" }
func (f *stubEvalGateway) Models() []string                   { return []string{"stub"} }
func (f *stubEvalGateway) Route(string) (llm.ModelRoute, error) { return llm.ModelRoute{Model: "stub"}, nil }

type stubAgent struct{}

func (s *stubAgent) Name() string        { return "evalstub" }
func (s *stubAgent) Description() string { return "stub" }
func (s *stubAgent) Run(ctx context.Context, rc *agent.RunContext) (*agent.RunResult, error) {
	if rc.Emit != nil {
		payload, _ := json.Marshal(agent.ToolCallPayload{CallID: "c1", ToolName: "run_tests", Output: "ok", IsError: false})
		_ = rc.Emit(ctx, agent.Event{Type: agent.EventToolCallEnd, Payload: payload})
	}
	return &agent.RunResult{
		Status:  agent.RunStatusCompleted,
		Output:  "Done. Created hello.txt and all tests pass.",
		Usage:   llm.Usage{InputTokens: 100, OutputTokens: 20},
		CostUSD: 0.001,
		Steps:   1,
	}, nil
}

func TestRunnerAndCompare(t *testing.T) {
	agent.Register("evalstub", func(deps agent.Deps) (agent.Agent, error) { return &stubAgent{}, nil })
	gw := &stubEvalGateway{}
	runner := &Runner{Deps: agent.Deps{LLM: gw}, JudgeModel: "stub", BaseBudget: agent.Budget{MaxSteps: 3}}

	cases := []Case{
		{ID: "contains-pass", Agent: "evalstub", Prompt: "do x", Grader: GraderSpec{Type: "contains", Contains: []string{"hello.txt", "tests pass"}}},
		{ID: "contains-fail", Agent: "evalstub", Prompt: "do y", Grader: GraderSpec{Type: "contains", Expected: "nonexistent phrase"}},
		{ID: "regex-pass", Agent: "evalstub", Prompt: "do z", Grader: GraderSpec{Type: "regex", Pattern: `hello\.txt`}},
		{ID: "tool-pass", Agent: "evalstub", Prompt: "do w", Grader: GraderSpec{Type: "tool_used", Tool: "run_tests"}},
		{ID: "judge-pass", Agent: "evalstub", Prompt: "do v", Grader: GraderSpec{Type: "llm_judge", Rubric: "says it created hello.txt"}},
	}
	report := runner.RunCases(context.Background(), cases)
	if report.Total != 5 || report.Passed != 4 || report.Failed != 1 {
		t.Fatalf("unexpected totals: %#v", report)
	}
	if report.SuccessRate != 0.8 {
		t.Errorf("success rate = %v, want 0.8", report.SuccessRate)
	}
	if report.TotalTokens != 5*120 {
		t.Errorf("total tokens = %d", report.TotalTokens)
	}
	if report.Cases[1].Pass {
		t.Errorf("contains-fail should fail: %#v", report.Cases[1])
	}

	// baseline comparison: pretend contains-fail used to pass, regex-pass used to fail
	baseline := &Report{SuccessRate: 0.6, Cases: []CaseResult{
		{ID: "contains-pass", Pass: true},
		{ID: "contains-fail", Pass: true},
		{ID: "regex-pass", Pass: false},
		{ID: "tool-pass", Pass: true},
		{ID: "judge-pass", Pass: false},
	}}
	cmp := Compare(baseline, report)
	if len(cmp.Regressions) != 1 || cmp.Regressions[0] != "contains-fail" {
		t.Errorf("regressions = %v", cmp.Regressions)
	}
	if len(cmp.Improvements) != 2 {
		t.Errorf("improvements = %v", cmp.Improvements)
	}
	if cmp.DeltaSuccessRate < 0.19 || cmp.DeltaSuccessRate > 0.21 {
		t.Errorf("delta = %v", cmp.DeltaSuccessRate)
	}
}

func TestLoadCases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cases.jsonl")
	content := strings.Join([]string{
		`{"id":"c1","agent":"coding","prompt":"create file","grader":{"type":"contains","contains":["ok"]}}`,
		``,
		`# comment line`,
		`{"prompt":"second case","grader":{"type":"regex","pattern":"done"}}`,
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cases, err := LoadCases(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cases) != 2 || cases[0].ID != "c1" || cases[1].ID != "case-4" {
		t.Errorf("unexpected cases: %#v", cases)
	}
}
