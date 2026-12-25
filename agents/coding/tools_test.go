package coding

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"zvv/pkg/sandbox"
	"zvv/pkg/toolcall"
)

func setupToolTest(t *testing.T) (context.Context, *toolcall.Manager, *sandbox.Instance, *sandbox.DockerSandbox) {
	t.Helper()
	sb := sandbox.NewDockerSandbox(sandbox.DockerConfig{WorkRoot: t.TempDir()})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	if err := sb.Health(ctx); err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	inst, err := sb.Create(ctx, sandbox.CreateSpec{SessionID: "tools-test"})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() { _ = sb.Destroy(context.Background(), inst.ID) })

	reg := toolcall.NewManager(toolcall.ManagerOptions{})
	if err := RegisterTools(ctx, reg); err != nil {
		t.Fatalf("register tools: %v", err)
	}
	return toolcall.WithEnv(ctx, &toolcall.ExecEnv{
		Sandbox: sb, SandboxID: inst.ID, WorkDir: inst.WorkDir,
	}), reg, inst, sb
}

func execTool(t *testing.T, ctx context.Context, reg *toolcall.Manager, name, input string) *toolcall.Result {
	t.Helper()
	res, err := reg.Execute(ctx, toolcall.Call{
		Name: name, Input: json.RawMessage(input), TenantID: "t", SessionID: "tools-test", RunID: "r1",
	})
	if err != nil {
		t.Fatalf("execute %s: %v", name, err)
	}
	return res
}

func TestCodingTools(t *testing.T) {
	ctx, reg, _, _ := setupToolTest(t)

	if specs := reg.Specs(codingToolNames...); len(specs) != len(codingToolNames) {
		t.Fatalf("expected %d tool specs, got %d", len(codingToolNames), len(specs))
	}

	// write_file
	res := execTool(t, ctx, reg, "write_file", `{"path":"pkg/hello/hello.go","content":"package hello\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"}`)
	if res.IsError || !strings.Contains(res.Content, "wrote") {
		t.Fatalf("write_file: %#v", res)
	}

	// read_file
	res = execTool(t, ctx, reg, "read_file", `{"path":"pkg/hello/hello.go"}`)
	if res.IsError || !strings.Contains(res.Content, "func Add") {
		t.Fatalf("read_file: %#v", res)
	}
	res = execTool(t, ctx, reg, "read_file", `{"path":"pkg/hello/hello.go","offset":4,"limit":1}`)
	if res.IsError || !strings.Contains(res.Content, "return a + b") || strings.Contains(res.Content, "package hello") {
		t.Fatalf("read_file range: %#v", res)
	}

	// edit_file
	res = execTool(t, ctx, reg, "edit_file", `{"path":"pkg/hello/hello.go","old_string":"return a + b","new_string":"return b + a"}`)
	if res.IsError || !strings.Contains(res.Content, "replaced 1") {
		t.Fatalf("edit_file: %#v", res)
	}
	res = execTool(t, ctx, reg, "read_file", `{"path":"pkg/hello/hello.go"}`)
	if !strings.Contains(res.Content, "return b + a") {
		t.Fatalf("edit not applied: %#v", res)
	}
	res = execTool(t, ctx, reg, "edit_file", `{"path":"pkg/hello/hello.go","old_string":"not-present","new_string":"x"}`)
	if !res.IsError {
		t.Fatalf("expected edit_file error for missing anchor: %#v", res)
	}

	// list_files
	res = execTool(t, ctx, reg, "list_files", `{"path":"pkg","max_depth":2}`)
	if res.IsError || !strings.Contains(res.Content, "./hello/hello.go") {
		t.Fatalf("list_files: %#v", res)
	}

	// search_files
	res = execTool(t, ctx, reg, "search_files", `{"pattern":"func Add","include":"*.go"}`)
	if res.IsError || !strings.Contains(res.Content, "./pkg/hello/hello.go:3:func Add") {
		t.Fatalf("search_files: %#v", res)
	}

	// path escapes are rejected
	res = execTool(t, ctx, reg, "read_file", `{"path":"/etc/passwd"}`)
	if !res.IsError {
		t.Fatalf("expected traversal rejection: %#v", res)
	}
	res = execTool(t, ctx, reg, "read_file", `{"path":"../etc/passwd"}`)
	if !res.IsError {
		t.Fatalf("expected relative traversal rejection: %#v", res)
	}

	// run_command
	res = execTool(t, ctx, reg, "run_command", `{"command":"echo hi && exit 2"}`)
	if !res.IsError || !strings.Contains(res.Content, "exit_code: 2") || !strings.Contains(res.Content, "hi") {
		t.Fatalf("run_command: %#v", res)
	}

	// go test inside sandbox
	execTool(t, ctx, reg, "write_file", `{"path":"go.mod","content":"module example.com/demo\n\ngo 1.25\n"}`)
	execTool(t, ctx, reg, "write_file", `{"path":"pkg/hello/hello_test.go","content":"package hello\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal(\"bad add\")\n\t}\n}\n"}`)
	res = execTool(t, ctx, reg, "run_tests", `{}`)
	if res.IsError || !strings.Contains(res.Content, "ok") {
		t.Fatalf("run_tests: %#v", res)
	}

	// git
	res = execTool(t, ctx, reg, "git", `{"args":["init","-q"]}`)
	if res.IsError {
		t.Fatalf("git init: %#v", res)
	}
	res = execTool(t, ctx, reg, "git", `{"args":["status","--short"]}`)
	if res.IsError || !strings.Contains(res.Content, "go.mod") {
		t.Fatalf("git status: %#v", res)
	}
}
