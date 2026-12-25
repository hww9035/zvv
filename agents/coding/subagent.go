package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	"zvv/pkg/agent"
	"zvv/pkg/toolcall"
)

const (
	spawnAgentToolName = "spawn_agent" // 子 Agent 委派工具的名称
	maxSubAgentDepth   = 2             // 子 Agent 最大嵌套深度，达到后禁止继续委派
)

// spawnAgentTool 构造 spawn_agent 工具：根据输入解析子 Agent（默认 explorer），
// 以隔离上下文和独立子 RunID 运行并返回简明报告。子运行深度加一并记录 parent_run_id，
// 超过 maxSubAgentDepth 时拒绝委派；事件通过 parent_emit 转发并改写为子 RunID。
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
			subRunID := call.RunID + "-sub-" + uuid.NewString()[:8]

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
					Budget:    agent.Budget{MaxSteps: steps},
					Metadata: map[string]string{
						"depth":         strconv.Itoa(depth + 1),
						"parent_run_id": call.RunID,
					},
				},
				Emit: childEmit,
			}
			res, err := sub.Run(ctx, subRC)
			if err != nil {
				return &toolcall.Result{Content: fmt.Sprintf("sub-agent %s failed: %v", in.Agent, err), IsError: true}, nil
			}
			if res == nil {
				return &toolcall.Result{Content: "sub-agent returned no result", IsError: true}, nil
			}
			if res.Status != agent.RunStatusCompleted {
				return &toolcall.Result{Content: fmt.Sprintf("sub-agent %s ended with status %s", in.Agent, res.Status), IsError: true}, nil
			}
			return &toolcall.Result{
				Content: fmt.Sprintf("[sub-agent %s result]\n%s", in.Agent, res.Output),
				Metadata: map[string]any{
					"sub_run_id": subRunID,
					"steps":      res.Steps,
					"usage":      res.Usage,
					"cost_usd":   res.CostUSD,
				},
			}, nil
		},
	}
}
