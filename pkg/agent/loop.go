package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"zvv/pkg/llm"
	"zvv/pkg/toolcall"
)

// BudgetExceededError 表示运行因超出预算（步数、token 或费用）而中止。
type BudgetExceededError struct{ Reason string }

// Error 返回包含超限原因的预算错误信息。
func (e *BudgetExceededError) Error() string { return "budget exceeded: " + e.Reason }

// 工具结果 Metadata 中回报子运行用量的约定键：携带这些键的工具（例如 spawn_agent）
// 所回报的 token 用量与费用会被 Loop 累加到父运行的 Usage/CostUSD，并纳入 Budget 校验。
const (
	// MetaUsageKey 是子运行 token 用量（llm.Usage）在 Result.Metadata 中的键。
	MetaUsageKey = "usage"
	// MetaCostKey 是子运行费用（float64，美元）在 Result.Metadata 中的键。
	MetaCostKey = "cost_usd"
)

// ExecEnv.Extra 中由 Loop 在执行工具前写入的位置键，供工具（例如 spawn_agent）
// 构造跨重放可复现的幂等标识；直接调用工具（无 Loop）时这些键可能缺失。
const (
	// ExtraStepKey 是当前工具调用所属模型步序号（Loop 内已完成的模型调用次数）在 ExecEnv.Extra 中的键。
	ExtraStepKey = "step"
	// ExtraToolIndexKey 是本步内工具调用序号（从 0 开始）在 ExecEnv.Extra 中的键。
	ExtraToolIndexKey = "tool_index"
)

// LoopConfig 配置一次 Loop.Run 的模型请求、工具与上下文策略。
type LoopConfig struct {
	Model             string
	SystemPrompt      string
	Tools             []llm.ToolSpec
	EnablePromptCache bool
	AllowedTools      []string   // 非空时仅允许调用其中的工具，其余返回错误结果
	MaxContextTokens  int        // 上下文压缩预算，<=0 时回退到 RunInput.MaxContextTokens
	Summarizer        Summarizer // 压缩旧消息时可选使用的摘要器
}

// Loop is the reusable agent loop: model call -> tool execution -> repeat until final answer.
type Loop struct {
	LLM    llm.Gateway
	Tools  toolcall.Registry
	Logger *slog.Logger
}

// NewLoop 创建 Loop；logger 为 nil 时使用 slog.Default()。
func NewLoop(llmGateway llm.Gateway, tools toolcall.Registry, logger *slog.Logger) *Loop {
	if logger == nil {
		logger = slog.Default()
	}
	return &Loop{LLM: llmGateway, Tools: tools, Logger: logger}
}

// Run 执行模型调用与工具执行循环，直到模型给出最终文本、运行被取消或超出预算。
// 支持从 rc.Input.Resume 指定的检查点续跑；每次状态变化与工具调用都会通过 rc.Emit 发出事件。
// 返回结果中的 Output 为模型最终文本输出；预算超限返回 *BudgetExceededError，其他错误返回 error。
func (l *Loop) Run(ctx context.Context, rc *RunContext, cfg LoopConfig) (*RunResult, error) {
	if rc == nil {
		return nil, errors.New("agent loop: nil run context")
	}
	if l.LLM == nil {
		return nil, errors.New("agent loop: llm gateway not configured")
	}

	in := rc.Input
	emit := func(et EventType, payload any) {
		if rc.Emit == nil {
			return
		}
		raw, _ := json.Marshal(payload)
		if err := rc.Emit(ctx, Event{Type: et, Payload: raw}); err != nil {
			l.Logger.Debug("emit event failed", "type", et, "err", err)
		}
	}

	var (
		messages []llm.Message
		usage    llm.Usage
		cost     float64
		steps    int
		current  = StateQueued
		output   string
	)
	if in.Resume != nil {
		messages = append(messages, in.Resume.Messages...)
		usage = in.Resume.Usage
		cost = in.Resume.CostUSD
		steps = in.Resume.Step
		current = in.Resume.State
		output = in.Resume.Output
		if current == "" {
			current = StateQueued
		}
	} else {
		messages = append(messages, in.History...)
		messages = append(messages, llm.UserMessage(llm.TextBlock(in.Prompt)))
	}

	cancelledResult := func() *RunResult {
		return &RunResult{
			Status:   RunStatusCancelled,
			Output:   output,
			Messages: messages,
			Usage:    usage,
			CostUSD:  cost,
			Steps:    steps,
		}
	}

	setState := func(to RunState, reason string) {
		if to == current {
			return
		}
		if !CanTransition(current, to) {
			l.Logger.Debug("non-standard state transition", "from", current, "to", to, "reason", reason)
		}
		emit(EventStateChanged, StateChangedPayload{From: current, To: to, Reason: reason})
		current = to
	}

	saveCheckpoint := func() {
		if rc.Checkpoint == nil {
			return
		}
		cp := Checkpoint{
			RunID:     in.RunID,
			SessionID: in.SessionID,
			TenantID:  in.TenantID,
			Step:      steps,
			State:     current,
			Messages:  messages,
			Usage:     usage,
			CostUSD:   cost,
			Output:    output,
		}
		if err := rc.Checkpoint(ctx, cp); err != nil {
			l.Logger.Warn("save checkpoint failed", "run_id", in.RunID, "err", err)
		}
	}

	checkBudget := func() error {
		b := in.Budget
		if b.MaxSteps > 0 && steps >= b.MaxSteps {
			return &BudgetExceededError{Reason: fmt.Sprintf("max steps %d reached", b.MaxSteps)}
		}
		if b.MaxInputTokens > 0 && usage.InputTokens >= b.MaxInputTokens {
			return &BudgetExceededError{Reason: fmt.Sprintf("max input tokens %d reached", b.MaxInputTokens)}
		}
		if b.MaxOutputTokens > 0 && usage.OutputTokens >= b.MaxOutputTokens {
			return &BudgetExceededError{Reason: fmt.Sprintf("max output tokens %d reached", b.MaxOutputTokens)}
		}
		if b.MaxCostUSD > 0 && cost >= b.MaxCostUSD {
			return &BudgetExceededError{Reason: fmt.Sprintf("max cost %.4f USD reached", b.MaxCostUSD)}
		}
		return nil
	}

	if in.Resume == nil {
		setState(StatePlanning, "run started")
		saveCheckpoint()
	}

	for {
		if errors.Is(ctx.Err(), context.Canceled) {
			return cancelledResult(), nil
		}
		if err := checkBudget(); err != nil {
			return nil, err
		}
		setState(StateCallingModel, "calling model")

		reqMessages := messages
		maxCtx := cfg.MaxContextTokens
		if maxCtx <= 0 {
			maxCtx = in.MaxContextTokens
		}
		if maxCtx > 0 {
			reqMessages = CompactMessages(ctx, messages, maxCtx, cfg.Summarizer)
		}
		// 模型选择：Loop 每次都把 LoopConfig.Model（源自 RunInput.Model：请求指定的模型别名，
		// 为空则交由 LLM 网关回落到默认模型）原样传入，自身不感知 fallback；路由、重试、
		// 熔断与备用模型切换全部由 pkg/llm.Gateway 内部完成。
		req := &llm.Request{
			Model:             cfg.Model,
			System:            cfg.SystemPrompt,
			Messages:          reqMessages,
			Tools:             cfg.Tools,
			EnablePromptCache: cfg.EnablePromptCache,
			Metadata: llm.RequestMetadata{
				TenantID:  in.TenantID,
				SessionID: in.SessionID,
				RunID:     in.RunID,
				Agent:     in.Agent,
			},
		}
		stream, err := l.LLM.ChatStream(ctx, req)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return cancelledResult(), nil
			}
			return nil, fmt.Errorf("llm call failed: %w", err)
		}

		var (
			resp      *llm.Response
			streamErr error
		)
		for ev := range stream {
			switch ev.Type {
			case llm.StreamTextDelta:
				emit(EventTextDelta, TextDeltaPayload{Text: ev.Text})
			case llm.StreamThinkingDelta:
				emit(EventThinkingDelta, TextDeltaPayload{Text: ev.Thinking})
			case llm.StreamError:
				streamErr = ev.Err
			case llm.StreamMessageEnd:
				resp = ev.Response
			}
		}
		if streamErr != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return cancelledResult(), nil
			}
			return nil, fmt.Errorf("llm stream failed: %w", streamErr)
		}
		if resp == nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return cancelledResult(), nil
			}
			return nil, errors.New("llm stream ended without a response")
		}

		steps++
		usage = usage.Add(resp.Usage)
		cost += resp.CostUSD
		// resp.Model 是网关回填的实际命中路由模型别名（发生 fallback 后是备用模型别名），
		// resp.CostUSD 按该路由单价计算；llm.usage 事件据此对外暴露真实用量与费用。
		emit(EventUsage, UsagePayload{Model: resp.Model, Usage: resp.Usage, CostUSD: resp.CostUSD})
		messages = append(messages, llm.AssistantMessage(resp.Content...))

		var toolUses []llm.ContentBlock
		for _, b := range resp.Content {
			if b.Type == llm.BlockToolUse {
				toolUses = append(toolUses, b)
			}
		}
		if len(toolUses) == 0 {
			output = ExtractText(resp.Content)
			setState(StateCompleted, "model finished")
			saveCheckpoint()
			return &RunResult{
				Status:   RunStatusCompleted,
				Output:   output,
				Messages: messages,
				Usage:    usage,
				CostUSD:  cost,
				Steps:    steps,
			}, nil
		}

		setState(StateToolCall, "executing tool calls")
		// 把当前 step 与工具序号写入 ExecEnv.Extra，供 spawn_agent 等工具生成确定性幂等标识。
		env := toolcall.EnvFrom(ctx)
		if env != nil {
			if env.Extra == nil {
				env.Extra = map[string]any{}
			}
			env.Extra[ExtraStepKey] = steps
		}
		resultBlocks := make([]llm.ContentBlock, 0, len(toolUses))
		for i, tu := range toolUses {
			if env != nil {
				env.Extra[ExtraToolIndexKey] = i
			}
			if errors.Is(ctx.Err(), context.Canceled) {
				return cancelledResult(), nil
			}
			input := tu.Input
			if len(input) == 0 || !json.Valid(input) {
				input = json.RawMessage(`{}`)
			}
			call := toolcall.Call{
				ID:        tu.ToolUseID,
				Name:      tu.ToolName,
				Input:     input,
				TenantID:  in.TenantID,
				SessionID: in.SessionID,
				RunID:     in.RunID,
				Agent:     in.Agent,
			}
			emit(EventToolCallStart, ToolCallPayload{CallID: call.ID, ToolName: call.Name, Input: input})
			start := time.Now()
			var res *toolcall.Result
			if len(cfg.AllowedTools) > 0 && !slices.Contains(cfg.AllowedTools, call.Name) {
				res = &toolcall.Result{Content: fmt.Sprintf("tool %s is not allowed in this agent", call.Name), IsError: true}
			} else {
				res = l.executeTool(ctx, call)
			}
			// 累加工具回报的子运行用量（如 spawn_agent），使父运行的 Usage/CostUSD
			// 与下一轮 Budget 校验都包含子 Agent 开销。
			if res.Metadata != nil {
				if u, ok := res.Metadata[MetaUsageKey].(llm.Usage); ok {
					usage = usage.Add(u)
				}
				if c, ok := res.Metadata[MetaCostKey].(float64); ok {
					cost += c
				}
			}
			emit(EventToolCallEnd, ToolCallPayload{
				CallID:     call.ID,
				ToolName:   call.Name,
				Input:      input,
				Output:     res.Content,
				IsError:    res.IsError,
				DurationMs: time.Since(start).Milliseconds(),
			})
			resultBlocks = append(resultBlocks, llm.ToolResultBlock(call.ID, res.Content, res.IsError))
		}
		messages = append(messages, llm.UserMessage(resultBlocks...))
		saveCheckpoint()
	}
}

// executeTool 通过工具注册表执行工具调用，并将各类失败包装为 IsError 结果而非返回 error。
func (l *Loop) executeTool(ctx context.Context, call toolcall.Call) *toolcall.Result {
	if l.Tools == nil {
		return &toolcall.Result{Content: "tool registry not configured", IsError: true}
	}
	res, err := l.Tools.Execute(ctx, call)
	if err != nil {
		return &toolcall.Result{Content: err.Error(), IsError: true}
	}
	if res == nil {
		return &toolcall.Result{Content: "(empty result)", IsError: true}
	}
	return res
}

// ExtractText 拼接内容块中所有非空文本块，以换行分隔。
func ExtractText(blocks []llm.ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == llm.BlockText && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}
