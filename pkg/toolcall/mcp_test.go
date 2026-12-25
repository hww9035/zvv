package toolcall

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type greetArgs struct {
	Name string `json:"name" jsonschema:"who to greet"`
}

type emptyArgs struct{}

func TestMCPClientRegistersAndCallsTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	serverT, clientT := mcp.NewInMemoryTransports()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-mcp", Version: "1.0.0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "greet", Description: "greet someone"},
		func(_ context.Context, _ *mcp.CallToolRequest, in greetArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "hello " + in.Name}},
			}, nil, nil
		})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "read_only_info",
		Description: "read-only lookup",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ emptyArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "info"}}}, nil, nil
	})
	go func() { _ = srv.Run(ctx, serverT) }()

	client, err := NewMCPClient(ctx, clientT, "ext")
	if err != nil {
		t.Fatalf("mcp client: %v", err)
	}
	defer client.Close()

	m := NewManager(ManagerOptions{Approver: &fixedApprover{allow: true}})
	if err := client.RegisterTools(ctx, m, nil); err != nil {
		t.Fatalf("register tools: %v", err)
	}

	tools := m.List()
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d: %#v", len(tools), tools)
	}
	greet, ok := m.Get("ext_greet")
	if !ok || greet.Source != SourceMCP || greet.Risk != RiskConfirm {
		t.Errorf("unexpected greet tool: %#v ok=%v", greet, ok)
	}
	ro, ok := m.Get("ext_read_only_info")
	if !ok || ro.Source != SourceMCP || ro.Risk != RiskSafe {
		t.Errorf("read-only tool should be RiskSafe: %#v ok=%v", ro, ok)
	}

	res, err := m.Execute(ctx, Call{Name: "ext_greet", Input: json.RawMessage(`{"name":"zvv"}`)})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.IsError || strings.TrimSpace(res.Content) != "hello zvv" {
		t.Fatalf("unexpected result: %#v", res)
	}
}

func newInMemoryClientAfterServer(t *testing.T, ctx context.Context) mcp.Transport {
	t.Helper()
	serverT, clientT := mcp.NewInMemoryTransports()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-mcp-2", Version: "1.0.0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "a", Description: "tool a"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ emptyArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "a"}}}, nil, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "b", Description: "tool b"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ emptyArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "b"}}}, nil, nil
		})
	go func() { _ = srv.Run(ctx, serverT) }()
	return clientT
}

func TestMCPClientAllowedFilter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := NewMCPClient(ctx, newInMemoryClientAfterServer(t, ctx), "f")
	if err != nil {
		t.Fatalf("mcp client: %v", err)
	}
	defer client.Close()

	m := NewManager(ManagerOptions{Approver: &fixedApprover{allow: true}})
	if err := client.RegisterTools(ctx, m, []string{"a"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, ok := m.Get("f_a"); !ok {
		t.Errorf("allowed tool f_a should be registered")
	}
	if _, ok := m.Get("f_b"); ok {
		t.Errorf("disallowed tool f_b should not be registered")
	}
}

func TestMCPClientUnregisterTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := NewMCPClient(ctx, newInMemoryClientAfterServer(t, ctx), "u")
	if err != nil {
		t.Fatalf("mcp client: %v", err)
	}
	defer client.Close()

	m := NewManager(ManagerOptions{Approver: &fixedApprover{allow: true}})
	if err := client.RegisterTools(ctx, m, nil); err != nil {
		t.Fatalf("register: %v", err)
	}
	if got := len(client.RegisteredTools()); got != 2 {
		t.Fatalf("registered tools = %d, want 2", got)
	}
	if errs := client.UnregisterTools(m); len(errs) != 0 {
		t.Fatalf("unregister errors: %v", errs)
	}
	if tools := m.List(); len(tools) != 0 {
		t.Fatalf("tools after unregister = %d, want 0", len(tools))
	}
	// 重复注销应幂等无错误
	if errs := client.UnregisterTools(m); len(errs) != 0 {
		t.Fatalf("second unregister errors: %v", errs)
	}
}
