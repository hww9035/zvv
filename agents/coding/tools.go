package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"zvv/pkg/sandbox"
	"zvv/pkg/toolcall"
)

const (
	maxReadBytes   = 512 * 1024        // read_file 单次读取的最大字节数，超出部分截断
	maxCommandOut  = 20000             // 命令输出（stdout）最大保留字节数
	defaultTimeout = 120 * time.Second // run_command 未指定超时时的默认超时
)

// codingToolNames 是 coding Agent 默认启用的内置工具名列表，
// 顺序即 toolSpecs 暴露给模型及 AllowedTools 白名单的顺序。
var codingToolNames = []string{
	"list_files", "read_file", "write_file", "edit_file",
	"search_files", "run_command", "run_tests", "git",
}

// RegisterTools 将编码工具集（文件读写/搜索、命令执行、测试、git）注册到注册表；
// 已存在的同名工具会被跳过而不覆盖，注册失败时返回带工具名的错误。
func RegisterTools(ctx context.Context, reg toolcall.Registry) error {
	for _, t := range toolSet() {
		if _, exists := reg.Get(t.Name); exists {
			continue
		}
		if err := reg.Register(ctx, t); err != nil {
			return fmt.Errorf("coding: register tool %s: %w", t.Name, err)
		}
	}
	return nil
}

// toolSet 构造内置编码工具的完整定义列表（含 JSON schema、风险级别、超时与 handler）。
// 所有工具均标记为 RiskSafe，实际隔离由沙箱与工作区路径校验保证。
func toolSet() []toolcall.Tool {
	return []toolcall.Tool{
		{
			Name:        "list_files",
			Description: "List files and directories in the workspace. Use this to explore the repository structure.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"path":{"type":"string","description":"Directory relative to the workspace root (default '.')"},
					"max_depth":{"type":"integer","minimum":1,"maximum":6,"description":"Maximum recursion depth (default 3)"}
				}
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 30 * time.Second,
			Handler: handleListFiles,
		},
		{
			Name:        "read_file",
			Description: "Read a text file from the workspace. Returns raw file content (optionally a line range).",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"path":{"type":"string","description":"File path relative to the workspace root"},
					"offset":{"type":"integer","minimum":1,"description":"1-based starting line number"},
					"limit":{"type":"integer","minimum":1,"maximum":2000,"description":"Maximum number of lines to return"}
				},
				"required":["path"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 30 * time.Second,
			Handler: handleReadFile,
		},
		{
			Name:        "write_file",
			Description: "Create or overwrite a file in the workspace with the given content. Parent directories are created automatically.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"path":{"type":"string","description":"File path relative to the workspace root"},
					"content":{"type":"string","description":"Complete file content"}
				},
				"required":["path","content"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 30 * time.Second,
			Handler: handleWriteFile,
		},
		{
			Name:        "edit_file",
			Description: "Replace an exact string in a file. old_string must match exactly. If old_string occurs multiple times, provide more context or set replace_all=true.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"path":{"type":"string","description":"File path relative to the workspace root"},
					"old_string":{"type":"string","description":"Exact text to replace"},
					"new_string":{"type":"string","description":"Replacement text"},
					"replace_all":{"type":"boolean","description":"Replace all occurrences (default false)"}
				},
				"required":["path","old_string","new_string"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 30 * time.Second,
			Handler: handleEditFile,
		},
		{
			Name:        "search_files",
			Description: "Search file contents using a regular expression (grep -E). Returns matching path:line:text entries.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"pattern":{"type":"string","description":"Extended regular expression to search for"},
					"path":{"type":"string","description":"Directory to search relative to workspace root (default '.')"},
					"include":{"type":"string","description":"Filename glob to filter, e.g. '*.go' (default all files)"}
				},
				"required":["pattern"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 60 * time.Second,
			Handler: handleSearchFiles,
		},
		{
			Name:        "run_command",
			Description: "Run a shell command inside the sandbox workspace. Returns exit code, stdout and stderr.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"command":{"type":"string","description":"Shell command to execute"},
					"cwd":{"type":"string","description":"Working directory relative to workspace root"},
					"timeout_seconds":{"type":"integer","minimum":1,"maximum":600,"description":"Timeout in seconds (default 120)"}
				},
				"required":["command"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 600 * time.Second,
			Handler: handleRunCommand,
		},
		{
			Name:        "run_tests",
			Description: "Run the project's tests in the sandbox. Defaults to 'go test ./...'.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"command":{"type":"string","description":"Test command (default 'go test ./...')"},
					"timeout_seconds":{"type":"integer","minimum":1,"maximum":600,"description":"Timeout in seconds (default 120)"}
				}
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 600 * time.Second,
			Handler: handleRunTests,
		},
		{
			Name:        "git",
			Description: "Run git with the given arguments in the workspace, e.g. {\"args\":[\"status\",\"--short\"]} or {\"args\":[\"diff\"]}.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"args":{"type":"array","items":{"type":"string"},"minItems":1,"description":"Arguments passed to git"}
				},
				"required":["args"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 60 * time.Second,
			Handler: handleGit,
		},
	}
}

// envFrom 从 context 取出工具执行环境；缺少沙箱或 SandboxID 时返回错误，
// WorkDir 未设置时回退为 /workspace。
func envFrom(ctx context.Context) (*toolcall.ExecEnv, error) {
	env := toolcall.EnvFrom(ctx)
	if env == nil || env.Sandbox == nil || env.SandboxID == "" {
		return nil, errors.New("sandbox environment is not available")
	}
	if env.WorkDir == "" {
		env.WorkDir = "/workspace"
	}
	return env, nil
}

// resolveWorkspacePath 清理并解析路径，保证结果位于工作区根目录内：
// 空路径返回工作区根；绝对路径按原样清理，相对路径相对根拼接；
// 若结果越出工作区（如 .. 逃逸）则返回错误，防止沙箱外访问。
func resolveWorkspacePath(env *toolcall.ExecEnv, p string) (string, error) {
	root := env.WorkDir
	if root == "" {
		root = "/workspace"
	}
	if p == "" {
		return root, nil
	}
	var full string
	if strings.HasPrefix(p, "/") {
		full = path.Clean(p)
	} else {
		full = path.Clean(path.Join(root, p))
	}
	if full != root && !strings.HasPrefix(full, root+"/") {
		return "", fmt.Errorf("path %q is outside the workspace %s", p, root)
	}
	return full, nil
}

// handleListFiles 实现 list_files 工具：在沙箱内列出工作区指定目录的文件树
// （排除 .git，最多列出 300 条），路径经工作区约束校验，max_depth 默认 3。
// 结果以换行分隔的相对路径文本返回，空目录返回占位文本。
func handleListFiles(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := envFrom(ctx)
	if err != nil {
		return nil, err
	}
	var in struct {
		Path     string `json:"path"`      // 相对工作区根目录的目录路径，空表示根
		MaxDepth int    `json:"max_depth"` // 递归深度上限，<=0 时取默认值 3
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	dir, err := resolveWorkspacePath(env, in.Path)
	if err != nil {
		return nil, err
	}
	depth := in.MaxDepth
	if depth <= 0 {
		depth = 3
	}
	script := `cd "$1" && find . -maxdepth "$2" -not -path './.git/*' -not -path './.git' | sort | head -n 300`
	res, err := env.Sandbox.Exec(ctx, env.SandboxID, []string{"sh", "-c", script, "sh", dir, fmt.Sprintf("%d", depth)}, sandbox.ExecOptions{Timeout: 30 * time.Second})
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 && res.Stdout == "" {
		return &toolcall.Result{Content: fmt.Sprintf("list_files failed: %s", strings.TrimSpace(res.Stderr)), IsError: true}, nil
	}
	out := strings.TrimSpace(res.Stdout)
	if out == "" {
		out = "(empty directory)"
	}
	return &toolcall.Result{Content: out}, nil
}

// handleReadFile 实现 read_file 工具：读取工作区内指定文件（最多 512KB，超出截断并标注），
// 支持从 1 起始的 offset 与 limit 行号范围；越界 offset 返回提示文本。
// 返回文本在部分行范围或截断时附带行号/截断标记。
func handleReadFile(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := envFrom(ctx)
	if err != nil {
		return nil, err
	}
	var in struct {
		Path   string `json:"path"`   // 相对工作区根的文件路径
		Offset int    `json:"offset"` // 起始行号（1 起始），<=0 时从第 1 行开始
		Limit  int    `json:"limit"`  // 最多返回的行数，<=0 或超出文件时取剩余全部
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	full, err := resolveWorkspacePath(env, in.Path)
	if err != nil {
		return nil, err
	}
	rc, err := env.Sandbox.ReadFile(ctx, env.SandboxID, full)
	if err != nil {
		return &toolcall.Result{Content: err.Error(), IsError: true}, nil
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, maxReadBytes+1))
	if err != nil {
		return nil, err
	}
	truncated := false
	if len(raw) > maxReadBytes {
		raw = raw[:maxReadBytes]
		truncated = true
	}
	content := string(raw)
	lines := strings.Split(content, "\n")
	offset := in.Offset
	if offset <= 0 {
		offset = 1
	}
	if offset > len(lines) {
		return &toolcall.Result{Content: fmt.Sprintf("offset %d is beyond end of file (%d lines)", offset, len(lines))}, nil
	}
	limit := in.Limit
	if limit <= 0 || offset-1+limit > len(lines) {
		limit = len(lines) - (offset - 1)
	}
	selected := strings.Join(lines[offset-1:offset-1+limit], "\n")
	if truncated {
		selected += "\n...[file truncated at 512KB]"
	}
	if offset > 1 || offset-1+limit < len(lines) {
		selected = fmt.Sprintf("[lines %d-%d of %d]\n%s", offset, offset-1+limit, len(lines), selected)
	}
	return &toolcall.Result{Content: selected}, nil
}

// handleWriteFile 实现 write_file 工具：在工作区内创建或覆盖写入完整文件内容
// （父目录自动创建），路径必须位于工作区内；写入失败时以 IsError 文本返回。
func handleWriteFile(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := envFrom(ctx)
	if err != nil {
		return nil, err
	}
	var in struct {
		Path    string `json:"path"`    // 相对工作区根的文件路径
		Content string `json:"content"` // 完整的文件内容
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	full, err := resolveWorkspacePath(env, in.Path)
	if err != nil {
		return nil, err
	}
	if err := env.Sandbox.WriteFile(ctx, env.SandboxID, full, strings.NewReader(in.Content)); err != nil {
		return &toolcall.Result{Content: err.Error(), IsError: true}, nil
	}
	return &toolcall.Result{Content: fmt.Sprintf("wrote %d bytes to %s", len(in.Content), in.Path)}, nil
}

// handleEditFile 实现 edit_file 工具：按精确字符串替换工作区文件内容。
// old_string 为空、未找到或出现多次但未设置 replace_all 时返回错误提示；
// 成功时返回替换次数。
func handleEditFile(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := envFrom(ctx)
	if err != nil {
		return nil, err
	}
	var in struct {
		Path       string `json:"path"`        // 相对工作区根的文件路径
		OldString  string `json:"old_string"`  // 必须精确匹配的原文
		NewString  string `json:"new_string"`  // 替换后的文本
		ReplaceAll bool   `json:"replace_all"` // 为 true 时替换所有匹配，否则仅替换首个
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	if in.OldString == "" {
		return &toolcall.Result{Content: "old_string must not be empty", IsError: true}, nil
	}
	full, err := resolveWorkspacePath(env, in.Path)
	if err != nil {
		return nil, err
	}
	rc, err := env.Sandbox.ReadFile(ctx, env.SandboxID, full)
	if err != nil {
		return &toolcall.Result{Content: err.Error(), IsError: true}, nil
	}
	raw, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return nil, err
	}
	content := string(raw)
	count := strings.Count(content, in.OldString)
	if count == 0 {
		return &toolcall.Result{Content: fmt.Sprintf("old_string was not found in %s", in.Path), IsError: true}, nil
	}
	if count > 1 && !in.ReplaceAll {
		return &toolcall.Result{Content: fmt.Sprintf("old_string occurs %d times in %s; provide more context or set replace_all=true", count, in.Path), IsError: true}, nil
	}
	var updated string
	replaced := 1
	if in.ReplaceAll {
		updated = strings.ReplaceAll(content, in.OldString, in.NewString)
		replaced = count
	} else {
		updated = strings.Replace(content, in.OldString, in.NewString, 1)
	}
	if err := env.Sandbox.WriteFile(ctx, env.SandboxID, full, strings.NewReader(updated)); err != nil {
		return &toolcall.Result{Content: err.Error(), IsError: true}, nil
	}
	return &toolcall.Result{Content: fmt.Sprintf("replaced %d occurrence(s) in %s", replaced, in.Path)}, nil
}

// handleSearchFiles 实现 search_files 工具：在沙箱内用 grep -E 递归搜索文件内容
// （排除 .git，最多扫描 2000 个文件、返回 200 条匹配），pattern 为空时报错，
// include 为文件名 glob 过滤（默认 *）。返回 path:line:text 列表，无匹配返回 "no matches"。
func handleSearchFiles(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := envFrom(ctx)
	if err != nil {
		return nil, err
	}
	var in struct {
		Pattern string `json:"pattern"` // 扩展正则表达式搜索模式，必填
		Path    string `json:"path"`    // 相对工作区根的搜索目录，空表示根
		Include string `json:"include"` // 文件名 glob 过滤，如 *.go，空表示全部
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	if in.Pattern == "" {
		return &toolcall.Result{Content: "pattern must not be empty", IsError: true}, nil
	}
	dir, err := resolveWorkspacePath(env, in.Path)
	if err != nil {
		return nil, err
	}
	include := in.Include
	if include == "" {
		include = "*"
	}
	script := `cd "$1" && find . -type f -name "$2" -not -path './.git/*' -print | head -n 2000 | while IFS= read -r f; do grep -n -E -H -e "$3" "$f" 2>/dev/null; done | head -n 200`
	res, err := env.Sandbox.Exec(ctx, env.SandboxID,
		[]string{"sh", "-c", script, "sh", dir, include, in.Pattern},
		sandbox.ExecOptions{Timeout: 60 * time.Second})
	if err != nil {
		return nil, err
	}
	out := strings.TrimSpace(res.Stdout)
	if out == "" {
		out = "no matches"
	}
	return &toolcall.Result{Content: out}, nil
}

// handleRunCommand 实现 run_command 工具：在沙箱内执行 shell 命令，cwd 相对于工作区根
// 且必须位于工作区内；超时默认 120s、上限 600s。返回 exit_code/stdout/stderr 文本，
// 退出码非零或超时标记为 IsError。命令为空或越界路径返回错误。
func handleRunCommand(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := envFrom(ctx)
	if err != nil {
		return nil, err
	}
	var in struct {
		Command        string `json:"command"`         // 要执行的 shell 命令，必填
		Cwd            string `json:"cwd"`             // 相对工作区根的运行目录，空表示工作区根
		TimeoutSeconds int    `json:"timeout_seconds"` // 超时秒数，默认 120，最大 600
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Command) == "" {
		return &toolcall.Result{Content: "command must not be empty", IsError: true}, nil
	}
	workDir := env.WorkDir
	if in.Cwd != "" {
		wd, err := resolveWorkspacePath(env, in.Cwd)
		if err != nil {
			return nil, err
		}
		workDir = wd
	}
	timeout := defaultTimeout
	if in.TimeoutSeconds > 0 {
		timeout = time.Duration(in.TimeoutSeconds) * time.Second
		if timeout > 600*time.Second {
			timeout = 600 * time.Second
		}
	}
	res, err := env.Sandbox.Exec(ctx, env.SandboxID, []string{"sh", "-c", in.Command}, sandbox.ExecOptions{
		WorkDir: workDir,
		Timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	return &toolcall.Result{Content: formatExecResult(res), IsError: res.ExitCode != 0 || res.TimedOut}, nil
}

// handleRunTests 实现 run_tests 工具：在工作区根目录执行测试命令，command 为空时默认
// "go test ./..."；超时默认 180s、上限 600s。返回 exit_code/stdout/stderr 文本，
// 退出码非零或超时标记为 IsError。
func handleRunTests(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := envFrom(ctx)
	if err != nil {
		return nil, err
	}
	var in struct {
		Command        string `json:"command"`         // 测试命令，空表示默认的 go test ./...
		TimeoutSeconds int    `json:"timeout_seconds"` // 超时秒数，默认 180，最大 600
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	cmd := in.Command
	if strings.TrimSpace(cmd) == "" {
		cmd = "go test ./..."
	}
	timeout := 180 * time.Second
	if in.TimeoutSeconds > 0 {
		timeout = time.Duration(in.TimeoutSeconds) * time.Second
		if timeout > 600*time.Second {
			timeout = 600 * time.Second
		}
	}
	res, err := env.Sandbox.Exec(ctx, env.SandboxID, []string{"sh", "-c", cmd}, sandbox.ExecOptions{
		WorkDir: env.WorkDir,
		Timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	return &toolcall.Result{Content: formatExecResult(res), IsError: res.ExitCode != 0 || res.TimedOut}, nil
}

// handleGit 实现 git 工具：在工作区根目录以参数列表形式执行 git 子命令（不走 shell），
// 超时 60s，禁用交互提示与分页器；args 为空时返回错误。返回 exit_code/stdout/stderr 文本，
// 退出码非零或超时标记为 IsError。
func handleGit(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := envFrom(ctx)
	if err != nil {
		return nil, err
	}
	var in struct {
		Args []string `json:"args"` // 传给 git 的参数列表，如 ["status","--short"]
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	if len(in.Args) == 0 {
		return &toolcall.Result{Content: "args must not be empty", IsError: true}, nil
	}
	cmd := append([]string{"git"}, in.Args...)
	res, err := env.Sandbox.Exec(ctx, env.SandboxID, cmd, sandbox.ExecOptions{
		WorkDir: env.WorkDir,
		Timeout: 60 * time.Second,
		Env:     map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_PAGER": "cat"},
	})
	if err != nil {
		return nil, err
	}
	return &toolcall.Result{Content: formatExecResult(res), IsError: res.ExitCode != 0 || res.TimedOut}, nil
}

// formatExecResult 将沙箱执行结果格式化为模型可读文本：首行为 exit_code，
// 超时时附加 timed_out: true，随后按段落输出截断后的 stdout（上限 maxCommandOut）
// 与 stderr（上限 maxCommandOut/2）；输出为空时省略对应段落。
func formatExecResult(res *sandbox.ExecResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	if res.TimedOut {
		b.WriteString("timed_out: true\n")
	}
	if res.Stdout != "" {
		b.WriteString("stdout:\n")
		b.WriteString(truncateOutput(res.Stdout, maxCommandOut))
		if !strings.HasSuffix(res.Stdout, "\n") {
			b.WriteString("\n")
		}
	}
	if res.Stderr != "" {
		b.WriteString("stderr:\n")
		b.WriteString(truncateOutput(res.Stderr, maxCommandOut/2))
		if !strings.HasSuffix(res.Stderr, "\n") {
			b.WriteString("\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// truncateOutput 在字符串长度超过 max 时保留头部约 1/3 与尾部约 2/3 字节，
// 中间以 "...[truncated]..." 标记替代；未超长时原样返回。
func truncateOutput(s string, max int) string {
	if len(s) <= max {
		return s
	}
	head := max / 3
	tail := max - head
	return s[:head] + "\n...[truncated]...\n" + s[len(s)-tail:]
}
