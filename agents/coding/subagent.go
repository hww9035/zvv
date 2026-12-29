package coding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
	"zvv/pkg/toolcall"
)

const (
	spawnAgentToolName = "spawn_agent" // 子 Agent 委派工具的名称
	maxSubAgentDepth   = 2             // 子 Agent 最大嵌套深度，达到后禁止继续委派
)

// spawnAgentTool 构造 spawn_agent 工具：根据输入解析子 Agent（默认 explorer），
// 以隔离上下文和确定性 sub_run_id 运行并返回简明报告。子运行深度加一并记录 parent_run_id，
// 超过 maxSubAgentDepth 时拒绝委派；事件通过 parent_emit 转发并改写为子 RunID。
// 注入 deps.SubRuns 时子运行具备持久化生命周期：相同 step/序号/任务的委派命中已完成子运行
// 直接复用结果，命中子运行检查点则断点续跑；未注入时退化为不落库的单次执行。
// 成功结果包含 sub_run_id/steps/usage/cost_usd 元数据；子 Agent 失败或非完成状态以 IsError 返回。
func spawnAgentTool(deps agent.Deps) toolcall.Tool {
	return toolcall.Tool{
		Name: spawnAgentToolName,
		Description: "Delegate a focused subtask to another agent (for example 'explorer' for read-only codebase exploration). " +
			"The sub-agent runs with isolated context and returns a concise report. Use it for broad investigations so the main context stays clean.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"agent":{"type":"string","description":"Sub-agent name, e.g. 'explorer'"},
				"prompt":{"type":"string","description":"Task description for the sub-agent"},
				"max_steps":{"type":"integer","minimum":1,"maximum":20,"description":"Step budget for the sub-agent (default 12)"}
			},
			"required":["agent","prompt"]
		}`),
		Risk:    toolcall.RiskSafe,
		Source:  toolcall.SourceBuiltin,
		Timeout: 5 * time.Minute,
		Handler: func(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
			env := toolcall.EnvFrom(ctx)
			if env == nil {
				return nil, errors.New("spawn_agent: missing execution environment")
			}
			depth := 0
			if v, ok := env.Extra["depth"].(int); ok {
				depth = v
			}
			if depth >= maxSubAgentDepth {
				return &toolcall.Result{Content: "spawn_agent: maximum sub-agent depth reached", IsError: true}, nil
			}
			var in struct {
				Agent    string `json:"agent"`     // 子 Agent 名称，空时默认 explorer
				Prompt   string `json:"prompt"`    // 子任务描述，必填
				MaxSteps int    `json:"max_steps"` // 子 Agent 步数预算，<=0 或 >20 时取默认 12
			}
			if err := json.Unmarshal(call.Input, &in); err != nil {
				return nil, err
			}
			if in.Agent == "" {
				in.Agent = "explorer"
			}
			if in.Prompt == "" {
				return &toolcall.Result{Content: "prompt must not be empty", IsError: true}, nil
			}
			sub, err := deps.Agents.Resolve(in.Agent)
			if err != nil {
				return &toolcall.Result{Content: err.Error(), IsError: true}, nil
			}
			steps := in.MaxSteps
			if steps <= 0 || steps > 20 {
				steps = 12
			}
			subRunID := deterministicSubRunID(call.RunID, env, in.Agent, in.Prompt)

			record := agent.SubRunRecord{
				ID:          subRunID,
				ParentRunID: call.RunID,
				SessionID:   call.SessionID,
				TenantID:    call.TenantID,
				Agent:       in.Agent,
				Prompt:      in.Prompt,
			}
			store := deps.SubRuns
			var resume *agent.Checkpoint
			if store != nil {
				rec, err := store.GetSubRun(ctx, subRunID)
				switch {
				case err == nil && rec.Status == agent.RunStatusCompleted:
					// 上次已完成的子运行：直接复用结果，避免重放时重复执行。
					return subRunResult(rec.ID, rec.Agent, rec.Output, rec.Steps, rec.Usage, rec.CostUSD), nil
				case err == nil:
					// 已有未完成记录：尝试从子运行检查点断点续跑。
					if cp, cpErr := store.LoadCheckpoint(ctx, subRunID); cpErr == nil && cp != nil {
						resume = cp
					} else if cpErr != nil && !errors.Is(cpErr, agent.ErrSubRunNotFound) {
						slog.Default().Warn("spawn_agent: load sub-run checkpoint failed", "sub_run_id", subRunID, "err", cpErr)
					}
				case errors.Is(err, agent.ErrSubRunNotFound):
					record.Status = agent.RunStatusRunning
					if err := store.CreateSubRun(ctx, record); err != nil {
						slog.Default().Warn("spawn_agent: create sub-run record failed, continue unpersisted", "sub_run_id", subRunID, "err", err)
						store = nil // 记录创建失败时退化为不落库执行
					}
				default:
					slog.Default().Warn("spawn_agent: get sub-run record failed, continue unpersisted", "sub_run_id", subRunID, "err", err)
					store = nil
				}
			}

			var parentEmit agent.EventSink
			if v, ok := env.Extra["parent_emit"].(agent.EventSink); ok {
				parentEmit = v
			}
			var childEmit agent.EventSink
			if parentEmit != nil {
				childEmit = func(cctx context.Context, ev agent.Event) error {
					ev.RunID = subRunID
					return parentEmit(cctx, ev)
				}
			}
			model, _ := env.Extra["model"].(string)
			subRC := &agent.RunContext{
				Input: agent.RunInput{
					TenantID:  call.TenantID,
					SessionID: call.SessionID,
					RunID:     subRunID,
					Agent:     in.Agent,
					Prompt:    in.Prompt,
					Model:     model,
					Resume:    resume,
					Budget:    agent.Budget{MaxSteps: steps},
					Metadata: map[string]string{
						"depth":         strconv.Itoa(depth + 1),
						"parent_run_id": call.RunID,
					},
				},
				Emit: childEmit,
			}
			if store != nil {
				subRC.Checkpoint = func(cctx context.Context, cp agent.Checkpoint) error {
					return store.SaveCheckpoint(cctx, cp)
				}
			}
			res, err := sub.Run(ctx, subRC)
			if err != nil {
				finishSubRun(store, record, agent.RunStatusFailed, "", llm.Usage{}, 0, 0)
				return &toolcall.Result{Content: fmt.Sprintf("sub-agent %s failed: %v", in.Agent, err), IsError: true}, nil
			}
			if res == nil {
				finishSubRun(store, record, agent.RunStatusFailed, "", llm.Usage{}, 0, 0)
				return &toolcall.Result{Content: "sub-agent returned no result", IsError: true}, nil
			}
			finishSubRun(store, record, res.Status, res.Output, res.Usage, res.CostUSD, res.Steps)
			if res.Status != agent.RunStatusCompleted {
				return &toolcall.Result{Content: fmt.Sprintf("sub-agent %s ended with status %s", in.Agent, res.Status), IsError: true}, nil
			}
			return subRunResult(subRunID, in.Agent, res.Output, res.Steps, res.Usage, res.CostUSD), nil
		},
	}
}

// deterministicSubRunID 生成确定性 sub_run_id：<parent>-sub-<step>-<toolIndex>-<hash8(agent+prompt)>。
// step 与 tool_index 取自 Loop 注入的 ExecEnv.Extra（缺失按 0 处理）；哈希保证模型重放后
// 改了委派决策时不会误复用旧子运行，step/序号保证同一运行内重复委派相同任务不冲突。
func deterministicSubRunID(parentRunID string, env *toolcall.ExecEnv, agentName, prompt string) string {
	step, _ := env.Extra[agent.ExtraStepKey].(int)
	idx, _ := env.Extra[agent.ExtraToolIndexKey].(int)
	sum := sha256.Sum256([]byte(agentName + "\x00" + prompt))
	return fmt.Sprintf("%s-sub-%d-%d-%s", parentRunID, step, idx, hex.EncodeToString(sum[:])[:8])
}

// subRunResult 构造子运行的 tool_result：内容为子 Agent 报告，
// Metadata 携带 sub_run_id/steps/usage/cost_usd（usage/cost 由父 Loop 累加进父运行计量与预算）。
func subRunResult(subRunID, agentName, output string, steps int, usage llm.Usage, costUSD float64) *toolcall.Result {
	return &toolcall.Result{
		Content: fmt.Sprintf("[sub-agent %s result]\n%s", agentName, output),
		Metadata: map[string]any{
			"sub_run_id":       subRunID,
			"steps":            steps,
			agent.MetaUsageKey: usage,
			agent.MetaCostKey:  costUSD,
		},
	}
}

// finishSubRun 尽力更新子运行记录终态；store 为 nil 或更新失败仅记录告警，不影响委派结果。
// 使用脱离父取消的独立超时上下文，确保父运行被取消时也能写入终态。
func finishSubRun(store agent.SubRunStore, record agent.SubRunRecord, status agent.RunStatus, output string, usage llm.Usage, costUSD float64, steps int) {
	if store == nil {
		return
	}
	record.Status = status
	record.Output = output
	record.Usage = usage
	record.CostUSD = costUSD
	record.Steps = steps
	fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := store.FinishSubRun(fctx, record); err != nil {
		slog.Default().Warn("spawn_agent: finish sub-run record failed", "sub_run_id", record.ID, "err", err)
	}
}
