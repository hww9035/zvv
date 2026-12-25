package coding

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
	"zvv/pkg/sandbox"
	"zvv/pkg/toolcall"
)

// Name 是 coding Agent 在注册表中的唯一名称。
const Name = "coding"

// optionalToolNames 列出可选的增强工具名：首个为子 Agent 委派工具，
// 其余为记忆与知识检索工具。仅当注册表中已存在对应工具时才会启用，
// enabledTools 按此切片顺序追加，顺序即最终工具列表的追加顺序。
var optionalToolNames = []string{
	spawnAgentToolName, "remember", "recall",
	"search_knowledge", "recommend_knowledge", "feedback_knowledge",
}

// init 在包加载时把 coding Agent 的构造函数注册到全局 Agent 注册表。
func init() {
	agent.Register(Name, New)
}

// New 构造 coding Agent 实例：向工具注册表注册内置编码工具；若 deps.Agents 存在
// 且未注册 spawn_agent，则按需注册子 Agent 委派工具。随后根据实际可用工具生成系统提示词，
// 使提示词只描述已启用的记忆/检索/委派能力。
func New(deps agent.Deps) (agent.Agent, error) {
	if deps.Tools != nil {
		if err := RegisterTools(context.Background(), deps.Tools); err != nil {
			return nil, err
		}
		if deps.Agents != nil {
			if _, exists := deps.Tools.Get(spawnAgentToolName); !exists {
				if err := deps.Tools.Register(context.Background(), spawnAgentTool(deps)); err != nil {
					return nil, fmt.Errorf("coding: register %s: %w", spawnAgentToolName, err)
				}
			}
		}
	}

	hasSubAgent := false
	hasMemory := false
	hasRetrieval := false
	if deps.Tools != nil {
		_, hasSubAgent = deps.Tools.Get(spawnAgentToolName)
		_, hasMemory = deps.Tools.Get("remember")
		_, hasRetrieval = deps.Tools.Get("search_knowledge")
	}
	prompt, err := buildSystemPrompt(promptOptions{
		SubAgent:  hasSubAgent,
		Memory:    hasMemory,
		Retrieval: hasRetrieval,
	})
	if err != nil {
		return nil, fmt.Errorf("coding: build system prompt: %w", err)
	}
	return &CodingAgent{deps: deps, systemPrompt: prompt}, nil
}

// CodingAgent 是具备读写代码、执行命令与测试能力的 AI 编码 Agent。
type CodingAgent struct {
	deps         agent.Deps // 运行依赖：LLM、工具注册表、沙箱、记忆与检索
	systemPrompt string     // 启动时按可用工具能力拼装的系统提示词
}

// Name 返回 Agent 名称 "coding"。
func (a *CodingAgent) Name() string { return Name }

// Description 返回 Agent 能力的中文用途说明，供注册表展示。
func (a *CodingAgent) Description() string {
	return "AI coding agent: read code, edit code, verify, deliver"
}

// enabledTools 返回本次运行允许调用的工具名列表：始终包含内置编码工具，
// 并追加注册表中实际存在的可选工具；若未配置工具注册表则只返回内置列表。
func (a *CodingAgent) enabledTools() []string {
	names := append([]string{}, codingToolNames...)
	if a.deps.Tools != nil {
		for _, opt := range optionalToolNames {
			if _, ok := a.deps.Tools.Get(opt); ok {
				names = append(names, opt)
			}
		}
	}
	return names
}

// toolSpecs 按给定工具名从注册表取出工具规格；未配置注册表时返回 nil。
func (a *CodingAgent) toolSpecs(names []string) []llm.ToolSpec {
	if a.deps.Tools == nil {
		return nil
	}
	return a.deps.Tools.Specs(names...)
}

// Run 执行一次编码任务：校验 LLM 与沙箱依赖，解析当前子 Agent 深度
// （来自输入 Metadata["depth"]），达到 maxSubAgentDepth 时禁用 spawn_agent 以防递归委派；
// 创建临时沙箱并在结束时销毁，注入执行环境后以 agent.Loop 驱动工具调用循环。
// MaxSteps 未设置时默认为 40。
func (a *CodingAgent) Run(ctx context.Context, rc *agent.RunContext) (*agent.RunResult, error) {
	if a.deps.LLM == nil {
		return nil, errors.New("coding agent: llm gateway not configured")
	}
	if a.deps.Sandbox == nil {
		return nil, errors.New("coding agent: sandbox not configured")
	}

	depth := 0
	if rc.Input.Metadata != nil {
		if v, err := strconv.Atoi(rc.Input.Metadata["depth"]); err == nil {
			depth = v
		}
	}
	allowed := a.enabledTools()
	if depth >= maxSubAgentDepth {
		// prevent recursive delegation beyond the depth limit
		filtered := allowed[:0:0]
		for _, name := range allowed {
			if name != spawnAgentToolName {
				filtered = append(filtered, name)
			}
		}
		allowed = filtered
	}

	sbx, err := a.deps.Sandbox.Create(ctx, sandbox.CreateSpec{SessionID: rc.Input.SessionID})
	if err != nil {
		return nil, fmt.Errorf("coding agent: create sandbox: %w", err)
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := a.deps.Sandbox.Destroy(dctx, sbx.ID); err != nil {
			slog.Default().Warn("coding agent: destroy sandbox failed", "id", sbx.ID, "err", err)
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
		Extra: map[string]any{
			"parent_emit": rc.Emit,
			"depth":       depth,
			"model":       rc.Input.Model,
		},
	}
	runCtx := toolcall.WithEnv(ctx, env)

	in := rc.Input
	if in.Budget.MaxSteps <= 0 {
		in.Budget.MaxSteps = 40
	}
	rcCopy := *rc
	rcCopy.Input = in

	loop := agent.NewLoop(a.deps.LLM, a.deps.Tools, slog.Default())
	// 模型透传：rc.Input.Model 来自任务请求（空值由 LLM 网关回退到默认模型），
	// Loop 与上下文摘要器使用同一模型名；路由与 fallback 由网关按配置的 Models/Fallbacks 完成。
	cfg := agent.LoopConfig{
		Model:             rc.Input.Model,
		SystemPrompt:      a.systemPrompt,
		Tools:             a.toolSpecs(allowed),
		AllowedTools:      allowed,
		MaxContextTokens:  120000,
		EnablePromptCache: true,
		Summarizer:        agent.NewLLMSummarizer(a.deps.LLM, rc.Input.Model),
	}
	return loop.Run(runCtx, &rcCopy, cfg)
}
