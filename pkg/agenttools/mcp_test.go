package agenttools

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"zvv/pkg/toolcall"
)

func TestBuildMCPTransport(t *testing.T) {
	tr, err := buildMCPTransport(MCPServerSpec{Transport: "stdio", Command: "echo"})
	if err != nil {
		t.Fatalf("stdio: %v", err)
	}
	if _, ok := tr.(*mcp.CommandTransport); !ok {
		t.Errorf("stdio transport type = %T", tr)
	}

	tr, err = buildMCPTransport(MCPServerSpec{Transport: "streamable_http", URL: "http://localhost:9000/mcp"})
	if err != nil {
		t.Fatalf("streamable_http: %v", err)
	}
	if _, ok := tr.(*mcp.StreamableClientTransport); !ok {
		t.Errorf("streamable_http transport type = %T", tr)
	}

	tr, err = buildMCPTransport(MCPServerSpec{Transport: "sse", URL: "http://localhost:9000/sse"})
	if err != nil {
		t.Fatalf("sse: %v", err)
	}
	if _, ok := tr.(*mcp.SSEClientTransport); !ok {
		t.Errorf("sse transport type = %T", tr)
	}

	if _, err := buildMCPTransport(MCPServerSpec{Transport: "stdio"}); err == nil {
		t.Errorf("stdio without command should fail")
	}
	if _, err := buildMCPTransport(MCPServerSpec{Transport: "streamable_http"}); err == nil {
		t.Errorf("http without url should fail")
	}
	if _, err := buildMCPTransport(MCPServerSpec{Transport: "carrier_pigeon"}); err == nil {
		t.Errorf("unsupported transport should fail")
	}
}

func TestConnectMCPServersReportsPerServerErrors(t *testing.T) {
	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	conns, errs := ConnectMCPServers(context.Background(), reg, []MCPServerSpec{
		{Name: "", Transport: "stdio", Command: "echo"},
		{Name: "bad", Transport: "stdio"},
	}, nil)
	if len(conns) != 0 {
		t.Errorf("expected no connections, got %d", len(conns))
	}
	if len(errs) != 2 {
		t.Errorf("expected 2 errors, got %d: %v", len(errs), errs)
	}
}

func TestSpecKeyNormalization(t *testing.T) {
	a := MCPServerSpec{Name: "s", Command: "npx", AllowedTools: []string{"b", "a"}}
	b := MCPServerSpec{Name: "s", Command: "npx", Transport: "stdio", AllowedTools: []string{"a", "b"}}
	if specKey(a) != specKey(b) {
		t.Errorf("same effective config should share specKey:\n%s\n%s", specKey(a), specKey(b))
	}
	c := MCPServerSpec{Name: "s", Command: "npx", Args: []string{"-y"}}
	if specKey(a) == specKey(c) {
		t.Errorf("changed args should change specKey")
	}
	httpA := MCPServerSpec{Name: "h", URL: "http://x/mcp", Transport: "http"}
	httpB := MCPServerSpec{Name: "h", URL: "http://x/mcp", Transport: "streamable_http"}
	if specKey(httpA) != specKey(httpB) {
		t.Errorf("http should be normalized to streamable_http")
	}
}

func TestMCPReloaderApplyAndRemove(t *testing.T) {
	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	r := NewMCPReloader(reg, nil)
	defer r.Close()

	// 模拟一个已连接的服务，新配置不再包含它（视为删除/禁用）时会被断开并移除。
	r.active["old"] = &mcpActiveEntry{key: "k", conn: &MCPConnection{Name: "old"}}
	if errs := r.Apply(context.Background(), nil); len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if len(r.active) != 0 {
		t.Fatalf("active entries = %d, want 0", len(r.active))
	}

	// 非法/连接失败的配置返回错误且不进入活跃表（下次 Apply 重试）。
	errs := r.Apply(context.Background(), []MCPServerSpec{
		{Name: ""},
		{Name: "bad", Transport: "stdio"},
	})
	if len(errs) != 2 {
		t.Fatalf("errors = %d, want 2: %v", len(errs), errs)
	}
	if len(r.active) != 0 {
		t.Fatalf("failed servers should not be active")
	}
}
