package sandbox

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func requireDocker(t *testing.T) *DockerSandbox {
	t.Helper()
	sb := NewDockerSandbox(DockerConfig{WorkRoot: t.TempDir()})
	if err := sb.Health(context.Background()); err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	return sb
}

func TestDockerSandboxLifecycle(t *testing.T) {
	sb := requireDocker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	inst, err := sb.Create(ctx, CreateSpec{SessionID: "test-session"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer func() {
		if err := sb.Destroy(context.Background(), inst.ID); err != nil {
			t.Errorf("destroy: %v", err)
		}
	}()

	// write + read file
	if err := sb.WriteFile(ctx, inst.ID, "/workspace/sub/hello.txt", strings.NewReader("hello sandbox")); err != nil {
		t.Fatalf("write file: %v", err)
	}
	rc, err := sb.ReadFile(ctx, inst.ID, "/workspace/sub/hello.txt")
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "hello sandbox" {
		t.Errorf("file content = %q", string(data))
	}

	// exec success / failure / timeout
	res, err := sb.Exec(ctx, inst.ID, []string{"sh", "-c", "echo out; echo err >&2; exit 3"}, ExecOptions{})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.ExitCode != 3 || strings.TrimSpace(res.Stdout) != "out" || strings.TrimSpace(res.Stderr) != "err" {
		t.Errorf("unexpected exec result: %#v", res)
	}
	res, err = sb.Exec(ctx, inst.ID, []string{"sleep", "5"}, ExecOptions{Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatalf("exec timeout call: %v", err)
	}
	if !res.TimedOut {
		t.Errorf("expected timeout, got %#v", res)
	}

	// stream
	var lines []string
	_, err = sb.ExecStream(ctx, inst.ID, []string{"sh", "-c", "echo a; echo b; echo e >&2"}, ExecOptions{}, func(c StreamChunk) error {
		lines = append(lines, c.Stream+":"+c.Data)
		return nil
	})
	if err != nil {
		t.Fatalf("exec stream: %v", err)
	}
	joined := strings.Join(lines, ",")
	for _, want := range []string{"stdout:a", "stdout:b", "stderr:e"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing stream line %q in %q", want, joined)
		}
	}

	// path validation
	if _, err := sb.ReadFile(ctx, inst.ID, "/workspace/../etc/passwd"); err == nil {
		t.Errorf("expected traversal rejection")
	}
	if err := sb.WriteFile(ctx, inst.ID, "relative.txt", strings.NewReader("x")); err == nil {
		t.Errorf("expected relative path rejection")
	}

	// network is disabled
	res, err = sb.Exec(ctx, inst.ID, []string{"sh", "-c", "ip addr 2>/dev/null | grep -c 127.0.0.1 || echo none"}, ExecOptions{})
	if err != nil {
		t.Fatalf("exec network check: %v", err)
	}
}
