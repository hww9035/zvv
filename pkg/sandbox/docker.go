package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DockerConfig 是 Docker 沙箱后端的配置，零值字段在 NewDockerSandbox 中填充默认值。
type DockerConfig struct {
	Image           string        // 默认沙箱镜像
	WorkRoot        string        // 宿主机工作区根目录，默认为系统临时目录下的 zvv-sandbox
	DefaultTimeout  time.Duration // 命令默认超时，默认 2 分钟
	MemoryMB        int           // 默认内存上限（MB），默认 1024
	CPUCores        float64       // 默认 CPU 核数，默认 1
	PidsLimit       int           // 默认进程数上限，默认 256
	NetworkDisabled bool          // 是否默认禁用容器网络
	User            string        // 容器内运行用户（uid:gid），默认 65534:65534
	Logger          *slog.Logger  // 日志器，默认 slog.Default()
}

// DockerSandbox 是基于 docker CLI 的 Sandbox 实现。
type DockerSandbox struct {
	cfg       DockerConfig         // 生效后的配置（已填充默认值）
	logger    *slog.Logger         // 日志器
	mu        sync.RWMutex         // 保护 instances 的读写锁
	instances map[string]*Instance // 实例 ID 到实例信息的映射
}

// NewDockerSandbox 创建 Docker 沙箱后端，并为未设置的配置项填充默认值。
func NewDockerSandbox(cfg DockerConfig) *DockerSandbox {
	if cfg.Image == "" {
		cfg.Image = "zvv-sandbox-go:1.27"
	}
	if cfg.WorkRoot == "" {
		cfg.WorkRoot = filepath.Join(os.TempDir(), "zvv-sandbox")
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 2 * time.Minute
	}
	if cfg.MemoryMB <= 0 {
		cfg.MemoryMB = 1024
	}
	if cfg.CPUCores <= 0 {
		cfg.CPUCores = 1
	}
	if cfg.PidsLimit <= 0 {
		cfg.PidsLimit = 256
	}
	if cfg.User == "" {
		cfg.User = "65534:65534"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &DockerSandbox{
		cfg:       cfg,
		logger:    cfg.Logger,
		instances: map[string]*Instance{},
	}
}

// randomID 生成 12 位十六进制的随机 ID，用作实例 ID。
func randomID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// sanitize 将字符串清洗为安全的目录名：仅保留字母、数字、- _ .，
// 其余字符替换为下划线；结果为空或包含 ".." 时退回随机 ID。
func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || strings.Contains(out, "..") {
		out = randomID()
	}
	return out
}

// workspaceDir 返回工作区的宿主机目录约定：指定会话时放在 sessions/<sessionID>
// 以便跨轮次共享，否则放在 instances/<id> 且随实例销毁而清理。
func (d *DockerSandbox) workspaceDir(id, sessionID string) string {
	if sessionID != "" {
		return filepath.Join(d.cfg.WorkRoot, "sessions", sanitize(sessionID))
	}
	return filepath.Join(d.cfg.WorkRoot, "instances", id)
}

// get 按 ID 查找实例，返回实例指针与是否存在。
func (d *DockerSandbox) get(id string) (*Instance, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	inst, ok := d.instances[id]
	return inst, ok
}

// sortedKeys 返回 map 的有序键切片，用于构造确定性的 docker 参数顺序。
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// runDocker 执行 docker CLI 命令并返回去除首尾空白的标准输出；
// 命令失败时优先用标准错误文本作为 error 内容。
func runDocker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), errors.New(msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Create 启动一个常驻 sleep infinity 的容器作为沙箱实例，并登记到实例表。
// 容器启用了安全约束：丢弃全部 capability、禁止提权、非 root 用户、资源配额与可选禁网；
// 工作区目录按会话或实例 ID 挂载到容器 WorkDir。创建失败时清理已建立的工作区目录。
func (d *DockerSandbox) Create(ctx context.Context, spec CreateSpec) (*Instance, error) {
	id := randomID()
	image := spec.Image
	if image == "" {
		image = d.cfg.Image
	}
	workDir := spec.WorkDir
	if workDir == "" {
		workDir = "/workspace"
	}
	hostDir := d.workspaceDir(id, spec.SessionID)
	if err := os.MkdirAll(hostDir, 0o777); err != nil {
		return nil, fmt.Errorf("sandbox: create workspace: %w", err)
	}
	_ = os.Chmod(hostDir, 0o777)
	name := "zvv-sbx-" + id

	quotas := spec.Quotas
	mem := d.cfg.MemoryMB
	if quotas.MemoryMB > 0 {
		mem = quotas.MemoryMB
	}
	cpus := d.cfg.CPUCores
	if quotas.CPUCores > 0 {
		cpus = quotas.CPUCores
	}
	pids := d.cfg.PidsLimit
	if quotas.PidsLimit > 0 {
		pids = quotas.PidsLimit
	}
	networkDisabled := d.cfg.NetworkDisabled || quotas.NetworkDisabled

	args := []string{
		"run", "-d", "--name", name,
		"--label", "zvv.sandbox=true",
		"--label", "zvv.sandbox.id=" + id,
		"--memory", fmt.Sprintf("%dm", mem),
		"--cpus", strconv.FormatFloat(cpus, 'f', -1, 64),
		"--pids-limit", strconv.Itoa(pids),
		"--security-opt", "no-new-privileges:true",
		"--cap-drop", "ALL",
		"--user", d.cfg.User,
		"-w", workDir,
		"-v", hostDir + ":" + workDir,
		"-e", "HOME=/tmp",
		"-e", "GOCACHE=/tmp/go-cache",
		"-e", "GOPATH=/tmp/go",
	}
	if networkDisabled {
		args = append(args, "--network", "none")
	}
	for _, k := range sortedKeys(spec.Env) {
		args = append(args, "-e", k+"="+spec.Env[k])
	}
	args = append(args, image, "sleep", "infinity")

	if _, err := runDocker(ctx, args...); err != nil {
		_ = os.RemoveAll(hostDir)
		return nil, fmt.Errorf("sandbox: create container: %w", err)
	}
	inst := &Instance{
		ID:        id,
		Name:      name,
		WorkDir:   workDir,
		HostDir:   hostDir,
		CreatedAt: time.Now().UTC(),
	}
	d.mu.Lock()
	d.instances[id] = inst
	d.mu.Unlock()
	d.logger.Info("sandbox created", "id", id, "name", name, "image", image, "workspace", workDir)
	return inst, nil
}

// execArgs 组装 docker exec 参数：指定工作目录、按序注入环境变量，再拼接容器名与命令。
func (d *DockerSandbox) execArgs(inst *Instance, cmd []string, opts ExecOptions) []string {
	workDir := opts.WorkDir
	if workDir == "" {
		workDir = inst.WorkDir
	}
	args := []string{"exec", "-w", workDir}
	for _, k := range sortedKeys(opts.Env) {
		args = append(args, "-e", k+"="+opts.Env[k])
	}
	args = append(args, inst.Name)
	args = append(args, cmd...)
	return args
}

// Exec 通过 docker exec 在实例内同步执行命令并收集完整输出。
// 实例不存在或命令为空时返回错误；非零退出码写入 ExecResult 而非 error；
// 执行超时时返回 TimedOut=true、ExitCode=-1 且 error 为 nil；外层 ctx 取消则返回 ctx.Err()。
func (d *DockerSandbox) Exec(ctx context.Context, id string, cmd []string, opts ExecOptions) (*ExecResult, error) {
	inst, ok := d.get(id)
	if !ok {
		return nil, fmt.Errorf("sandbox: instance %q not found", id)
	}
	if len(cmd) == 0 {
		return nil, errors.New("sandbox: empty command")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = d.cfg.DefaultTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	c := exec.CommandContext(execCtx, "docker", d.execArgs(inst, cmd, opts)...)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	res := &ExecResult{
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		DurationMs: time.Since(start).Milliseconds(),
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if execCtx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
		return res, nil
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.ExitCode = ee.ExitCode()
			return res, nil
		}
		return res, fmt.Errorf("sandbox exec: %w", err)
	}
	return res, nil
}

// ExecStream 通过 docker exec 在实例内执行命令，将 stdout/stderr 逐行回调给 h。
// 回调返回错误会取消执行并优先返回该错误；超时语义同 Exec（TimedOut=true、ExitCode=-1）。
// 注意返回的 ExecResult 不包含 Stdout/Stderr 汇总内容。
func (d *DockerSandbox) ExecStream(ctx context.Context, id string, cmd []string, opts ExecOptions, h ExecHandler) (*ExecResult, error) {
	inst, ok := d.get(id)
	if !ok {
		return nil, fmt.Errorf("sandbox: instance %q not found", id)
	}
	if len(cmd) == 0 {
		return nil, errors.New("sandbox: empty command")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = d.cfg.DefaultTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := exec.CommandContext(execCtx, "docker", d.execArgs(inst, cmd, opts)...)
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := c.StderrPipe()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("sandbox exec stream: %w", err)
	}

	chunks := make(chan StreamChunk, 64)
	var wg sync.WaitGroup
	read := func(r io.Reader, stream string) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			select {
			case chunks <- StreamChunk{Stream: stream, Data: sc.Text()}:
			case <-execCtx.Done():
				return
			}
		}
	}
	wg.Add(2)
	go read(stdout, "stdout")
	go read(stderr, "stderr")
	go func() {
		wg.Wait()
		close(chunks)
	}()

	var handlerErr error
	for chunk := range chunks {
		if h != nil && handlerErr == nil {
			if err := h(chunk); err != nil {
				handlerErr = err
				cancel()
			}
		}
	}
	waitErr := c.Wait()
	res := &ExecResult{DurationMs: time.Since(start).Milliseconds()}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if handlerErr != nil {
		return res, handlerErr
	}
	if execCtx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
		return res, nil
	}
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			res.ExitCode = ee.ExitCode()
			return res, nil
		}
		return res, fmt.Errorf("sandbox exec stream: %w", waitErr)
	}
	return res, nil
}

// validateContainerPath 校验容器内路径：必须非空、为绝对路径、不含 ".." 且为规范形式。
func validateContainerPath(p string) error {
	if p == "" {
		return errors.New("sandbox: empty path")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("sandbox: path must be absolute: %q", p)
	}
	if strings.Contains(p, "..") {
		return fmt.Errorf("sandbox: path traversal not allowed: %q", p)
	}
	if clean := path.Clean(p); clean != p && clean+"/" != p {
		return fmt.Errorf("sandbox: non-canonical path: %q", p)
	}
	return nil
}

// WriteFile 通过 docker exec -i 将 r 的内容写入容器内绝对路径 p，
// 写入前自动创建父目录；路径非法或实例不存在时返回错误。
func (d *DockerSandbox) WriteFile(ctx context.Context, id, p string, r io.Reader) error {
	inst, ok := d.get(id)
	if !ok {
		return fmt.Errorf("sandbox: instance %q not found", id)
	}
	if err := validateContainerPath(p); err != nil {
		return err
	}
	c := exec.CommandContext(ctx, "docker", "exec", "-i", inst.Name,
		"sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "sh", p)
	c.Stdin = r
	out, err := c.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sandbox write %s: %v: %s", p, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ReadFile 通过 docker exec cat 一次性读取容器内绝对路径 p 的全部内容，
// 返回读完即结束的 ReadCloser；文件不存在或路径非法时返回错误。
func (d *DockerSandbox) ReadFile(ctx context.Context, id, p string) (io.ReadCloser, error) {
	inst, ok := d.get(id)
	if !ok {
		return nil, fmt.Errorf("sandbox: instance %q not found", id)
	}
	if err := validateContainerPath(p); err != nil {
		return nil, err
	}
	c := exec.CommandContext(ctx, "docker", "exec", inst.Name, "cat", p)
	out, err := c.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("sandbox read %s: %s", p, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("sandbox read %s: %w", p, err)
	}
	return io.NopCloser(bytes.NewReader(out)), nil
}

// Destroy 强制删除实例容器并从实例表移除；实例不存在时仍尝试按 ID 清理容器。
// 非会话工作区目录会被一并删除，会话工作区保留以支持多轮连续使用。
func (d *DockerSandbox) Destroy(ctx context.Context, id string) error {
	inst, ok := d.get(id)
	name := id
	hostDir := ""
	if ok {
		name = inst.Name
		hostDir = inst.HostDir
	}
	d.mu.Lock()
	delete(d.instances, id)
	d.mu.Unlock()

	if _, err := runDocker(ctx, "rm", "-f", name); err != nil && !strings.Contains(err.Error(), "No such container") {
		return fmt.Errorf("sandbox destroy %s: %w", id, err)
	}
	// Session workspaces are persisted across runs for multi-turn continuity.
	if hostDir != "" && !strings.Contains(hostDir, string(filepath.Separator)+"sessions"+string(filepath.Separator)) {
		if rel, err := filepath.Rel(d.cfg.WorkRoot, hostDir); err == nil && !strings.HasPrefix(rel, "..") {
			_ = os.RemoveAll(hostDir)
		}
	}
	return nil
}

// Health 通过 docker version 探测 Docker 服务端是否可用，超时限制为 5 秒。
func (d *DockerSandbox) Health(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := runDocker(cctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("docker health: %w", err)
	}
	return nil
}

// CleanupStale removes sandbox containers older than maxAge (leaked by crashed workers).
func (d *DockerSandbox) CleanupStale(ctx context.Context, maxAge time.Duration) (int, error) {
	out, err := runDocker(ctx, "ps", "-aq", "--filter", "label=zvv.sandbox=true",
		"--filter", "status=created", "--filter", "status=running", "--filter", "status=exited")
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, cid := range strings.Fields(out) {
		createdRaw, err := runDocker(ctx, "inspect", "-f", "{{.Created}}", cid)
		if err != nil {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, createdRaw)
		if err != nil || !t.Before(cutoff) {
			continue
		}
		if _, err := runDocker(ctx, "rm", "-f", cid); err == nil {
			removed++
		}
	}
	return removed, nil
}
