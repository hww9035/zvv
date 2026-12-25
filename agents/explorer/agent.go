package explorer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"zvv/agents/coding"
	"zvv/pkg/agent"
	"zvv/pkg/sandbox"
	"zvv/pkg/toolcall"
)

// Name 是 explorer Agent 在注册表中的唯一名称。
const Name = "explorer"

// init 在包加载时把 explorer Agent 的构造函数注册到全局 Agent 注册表。
func init() {
	agent.Register(Name, New)
}

// readOnlyTools 是 explorer 允许使用的只读工具白名单：列出/读取/搜索文件与 git，
// 不含任何写操作工具。
var readOnlyTools = []string{"list_files", "read_file", "search_files", "git"}

// systemPrompt 是 explorer 子 Agent 的系统提示词，强调只读探索、
// 基于证据回答并以简洁报告结尾。
const systemPrompt = `You are a codebase exploration sub-agent working inside an isolated Linux sandbox.
The repository workspace is at /workspace. All file paths used with tools are relative to the workspace root.

Your job: investigate the codebase and answer the question you were given with concrete evidence.
- Use list_files, search_files, read_file and git to find relevant code.
- You are read-only: you cannot modify files. Do not attempt to.
- Finish with a concise report: key findings, file paths and line references, and anything the caller should know.

The sandbox has no network access.`

// New 构造 explorer Agent：若配置了工具注册表，则复用 coding 包注册内置工具集
// （运行时会通过白名单限制为只读工具）。
func New(deps agent.Deps) (agent.Agent, error) {
	if deps.Tools != nil {
		if err := coding.RegisterTools(context.Background(), deps.Tools); err != nil {
			return nil, err
		}
	}
	return &ExplorerAgent{deps: deps}, nil
}

// ExplorerAgent 是只读代码库探索子 Agent，通常由主 Agent 通过 spawn_agent 调用。
type ExplorerAgent struct {
	deps agent.Deps // 运行依赖：LLM、工具注册表、沙箱等
}

// Name 返回 Agent 名称 "explorer"。
func (a *ExplorerAgent) Name() string { return Name }

// Description 返回 Agent 用途说明，供注册表展示。
func (a *ExplorerAgent) Description() string {
	return "Read-only codebase exploration sub-agent"
}

// Run 执行一次只读探索任务：校验 LLM 与沙箱依赖，创建临时沙箱并在结束时销毁，
// 仅在 readOnlyTools 白名单内调用工具；MaxSteps 未设置时默认为 12，上下文上限 80000 tokens。
func (a *ExplorerAgent) Run(ctx context.Context, rc *agent.RunContext) (*agent.RunResult, error) {
	if a.deps.LLM == nil {
		return nil, errors.New("explorer agent: llm gateway not configured")
	}
	if a.deps.Sandbox == nil {
		return nil, errors.New("explorer agent: sandbox not configured")
	}
	sbx, err := a.deps.Sandbox.Create(ctx, sandbox.CreateSpec{SessionID: rc.Input.SessionID})
	if err != nil {
		return nil, fmt.Errorf("explorer agent: create sandbox: %w", err)
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := a.deps.Sandbox.Destroy(dctx, sbx.ID); err != nil {
			slog.Default().Warn("explorer agent: destroy sandbox failed", "id", sbx.ID, "err", err)
		}
	}()

	env := &toolcall.ExecEnv{
		TenantID:  rc.Input.TenantID,
		SessionID: rc.Input.SessionID,
		RunID:     rc.Input.RunID,
		Agent:     rc.Input.Agent,
		Sandbox:   a.deps.Sandbox,
		SandboxID: sbx.ID,
		WorkDir:   sbx.WorkDir,
		Memory:    a.deps.Memory,
		Retrieval: a.deps.Retrieval,
		Extra:     map[string]any{"model": rc.Input.Model},
	}

	in := rc.Input
	if in.Budget.MaxSteps <= 0 {
		in.Budget.MaxSteps = 12
	}
	rcCopy := *rc
	rcCopy.Input = in

	loop := agent.NewLoop(a.deps.LLM, a.deps.Tools, slog.Default())
	// 模型透传：沿用父任务/请求传入的模型别名（空值由网关使用默认模型），不单独指定。
	cfg := agent.LoopConfig{
		Model:             rc.Input.Model,
		SystemPrompt:      systemPrompt,
		Tools:             a.deps.Tools.Specs(readOnlyTools...),
		AllowedTools:      readOnlyTools,
		MaxContextTokens:  80000,
		EnablePromptCache: true,
	}
	return loop.Run(toolcall.WithEnv(ctx, env), &rcCopy, cfg)
}
