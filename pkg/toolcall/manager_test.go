package toolcall

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestManager(approver Approver, audit AuditSink) *Manager {
	return NewManager(ManagerOptions{Approver: approver, Audit: audit})
}

func TestManagerRegisterAndExecute(t *testing.T) {
	m := newTestManager(nil, nil)
	ctx := context.Background()
	tool := Tool{
		Name:        "echo",
		Description: "echo text",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`),
		Handler: func(_ context.Context, call Call) (*Result, error) {
			var in struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(call.Input, &in); err != nil {
				return nil, err
			}
			return &Result{Content: "echo: " + in.Text}, nil
		},
	}
	if err := m.Register(ctx, tool); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := m.Register(ctx, tool); err == nil {
		t.Errorf("expected duplicate register error")
	}

	res, err := m.Execute(ctx, Call{Name: "echo", Input: json.RawMessage(`{"text":"hi"}`)})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.IsError || res.Content != "echo: hi" {
		t.Errorf("unexpected result: %#v", res)
	}

	res, _ = m.Execute(ctx, Call{Name: "echo", Input: json.RawMessage(`{"text":123}`)})
	if !res.IsError || !strings.Contains(res.Content, "expected string") {
		t.Errorf("expected validation error, got %#v", res)
	}
	res, _ = m.Execute(ctx, Call{Name: "echo", Input: json.RawMessage(`{"text":"hi","x":1}`)})
	if !res.IsError || !strings.Contains(res.Content, "additional property") {
		t.Errorf("expected additionalProperties error, got %#v", res)
	}
	res, _ = m.Execute(ctx, Call{Name: "echo", Input: json.RawMessage(`{}`)})
	if !res.IsError || !strings.Contains(res.Content, "missing required") {
		t.Errorf("expected required error, got %#v", res)
	}
	res, _ = m.Execute(ctx, Call{Name: "missing", Input: json.RawMessage(`{}`)})
	if !res.IsError || !strings.Contains(res.Content, "unknown tool") {
		t.Errorf("expected unknown tool, got %#v", res)
	}

	specs := m.Specs()
	if len(specs) != 1 || specs[0].Name != "echo" {
		t.Errorf("specs = %#v", specs)
	}
	if err := m.Unregister("echo"); err != nil {
		t.Errorf("unregister: %v", err)
	}
	if err := m.Unregister("echo"); !errors.Is(err, ErrToolNotFound) {
		t.Errorf("expected ErrToolNotFound, got %v", err)
	}
}

func TestManagerTimeoutAndPanic(t *testing.T) {
	m := newTestManager(nil, nil)
	ctx := context.Background()

	_ = m.Register(ctx, Tool{
		Name:    "slow",
		Timeout: 50 * time.Millisecond,
		Handler: func(ctx context.Context, _ Call) (*Result, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	_ = m.Register(ctx, Tool{
		Name: "panic",
		Handler: func(context.Context, Call) (*Result, error) {
			panic("boom")
		},
	})

	res, _ := m.Execute(ctx, Call{Name: "slow", Input: json.RawMessage(`{}`)})
	if !res.IsError || !strings.Contains(res.Content, "timed out") {
		t.Errorf("expected timeout, got %#v", res)
	}
	res, _ = m.Execute(ctx, Call{Name: "panic", Input: json.RawMessage(`{}`)})
	if !res.IsError || !strings.Contains(res.Content, "panicked") {
		t.Errorf("expected panic recovery, got %#v", res)
	}
}

type fixedApprover struct {
	allow bool
	calls int
}

func (a *fixedApprover) Approve(_ context.Context, req ApprovalRequest) (bool, error) {
	a.calls++
	return a.allow, nil
}

type memAudit struct {
	mu      sync.Mutex
	entries []AuditEntry
}

func (a *memAudit) RecordToolAudit(_ context.Context, e AuditEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func TestManagerApprovalAndAudit(t *testing.T) {
	approver := &fixedApprover{allow: false}
	audit := &memAudit{}
	m := newTestManager(approver, audit)
	ctx := context.Background()

	_ = m.Register(ctx, Tool{
		Name: "danger",
		Risk: RiskConfirm,
		Handler: func(context.Context, Call) (*Result, error) {
			return &Result{Content: "done"}, nil
		},
	})

	res, _ := m.Execute(ctx, Call{Name: "danger", RunID: "r1", Input: json.RawMessage(`{}`)})
	if !res.IsError || !strings.Contains(res.Content, "denied") {
		t.Errorf("expected denial, got %#v", res)
	}
	if approver.calls != 1 {
		t.Errorf("approver calls = %d", approver.calls)
	}

	approver.allow = true
	res, _ = m.Execute(ctx, Call{Name: "danger", RunID: "r1", Input: json.RawMessage(`{}`)})
	if res.IsError || res.Content != "done" {
		t.Errorf("expected success, got %#v", res)
	}
	if len(audit.entries) != 2 {
		t.Fatalf("audit entries = %d", len(audit.entries))
	}
	if !audit.entries[0].IsError || audit.entries[0].Risk != RiskConfirm || audit.entries[1].IsError {
		t.Errorf("unexpected audit entries: %#v", audit.entries)
	}

	// no approver configured => deny non-safe tools
	m2 := newTestManager(nil, nil)
	_ = m2.Register(ctx, Tool{Name: "confirm", Risk: RiskConfirm, Handler: func(context.Context, Call) (*Result, error) {
		return &Result{Content: "ok"}, nil
	}})
	res, _ = m2.Execute(ctx, Call{Name: "confirm", Input: json.RawMessage(`{}`)})
	if !res.IsError || !strings.Contains(res.Content, "no approver") {
		t.Errorf("expected missing approver denial, got %#v", res)
	}
}

func TestValidateJSONSchema(t *testing.T) {
	schema := json.RawMessage(`{
		"type":"object",
		"properties":{
			"n":{"type":"integer","minimum":1,"maximum":10},
			"mode":{"type":"string","enum":["a","b"]},
			"items":{"type":"array","items":{"type":"string"},"minItems":1},
			"nested":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}
		},
		"required":["n"]
	}`)
	valid := []string{
		`{"n":5}`,
		`{"n":10,"mode":"b","items":["x"],"nested":{"ok":true}}`,
		`{"n":1,"extra":"allowed"}`,
	}
	for _, in := range valid {
		if err := ValidateJSONSchema(schema, json.RawMessage(in)); err != nil {
			t.Errorf("expected valid %s, got %v", in, err)
		}
	}
	invalid := map[string]string{
		`{"n":1.5}`:                       "expected integer",
		`{"n":0}`:                         "minimum",
		`{"n":11}`:                        "maximum",
		`{"n":3,"mode":"c"}`:              "enum",
		`{"n":3,"items":[]}`:              "minItems",
		`{"n":3,"items":[1]}`:             "expected string",
		`{"n":3,"nested":{}}`:             "missing required",
		`{"n":3,"nested":{"ok":"yes"}}`:   "expected boolean",
		`not json`:                        "not valid JSON",
		`{"n":"str"}`:                     "expected integer",
	}
	for in, want := range invalid {
		err := ValidateJSONSchema(schema, json.RawMessage(in))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("input %s: expected error containing %q, got %v", in, want, err)
		}
	}
}
