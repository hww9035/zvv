package agent

import (
	"context"
	"encoding/json"
	"time"

	"zvv/pkg/llm"
)

// EventType 标识运行过程中产生的事件类型。
type EventType string

const (
	// EventRunQueued 运行已入队。
	EventRunQueued EventType = "run.queued"
	// EventRunStarted 运行已开始。
	EventRunStarted EventType = "run.started"
	// EventStateChanged 状态机状态发生变化。
	EventStateChanged EventType = "state.changed"
	// EventTextDelta 模型流式输出的文本增量。
	EventTextDelta EventType = "text.delta"
	// EventThinkingDelta 模型流式输出的思考内容增量。
	EventThinkingDelta EventType = "thinking.delta"
	// EventToolCallStart 工具调用开始执行。
	EventToolCallStart EventType = "tool.call.started"
	// EventToolCallEnd 工具调用执行结束。
	EventToolCallEnd EventType = "tool.call.finished"
	// EventUsage 一次模型调用的用量与费用统计。
	EventUsage EventType = "llm.usage"
	// EventCheckpoint 保存了运行检查点。
	EventCheckpoint EventType = "run.checkpoint"
	// EventApprovalReq 请求审批（如工具调用授权）。
	EventApprovalReq EventType = "approval.requested"
	// EventApprovalDone 审批已有结果。
	EventApprovalDone EventType = "approval.resolved"
	// EventRunCompleted 运行成功完成。
	EventRunCompleted EventType = "run.completed"
	// EventRunFailed 运行失败。
	EventRunFailed EventType = "run.failed"
	// EventRunCancelled 运行被取消。
	EventRunCancelled EventType = "run.cancelled"
)

// Event 是运行过程中对外发布的一条事件，Payload 为按 Type 对应的 JSON 数据。
type Event struct {
	ID        string          `json:"id"`
	SessionID string          `json:"session_id"`
	RunID     string          `json:"run_id"`
	TenantID  string          `json:"tenant_id,omitempty"`
	Seq       int64           `json:"seq"` // 同一运行内的事件序号
	Type      EventType       `json:"type"`
	Time      time.Time       `json:"time"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// EventSink 接收运行产生的事件；返回 error 表示投递失败。
type EventSink func(ctx context.Context, ev Event) error

// StateChangedPayload 是 EventStateChanged 事件的负载。
type StateChangedPayload struct {
	From   RunState `json:"from"`
	To     RunState `json:"to"`
	Reason string   `json:"reason,omitempty"`
}

// TextDeltaPayload 是文本与思考增量事件的负载。
type TextDeltaPayload struct {
	Text string `json:"text"`
}

// ToolCallPayload 是工具调用开始/结束事件的负载；结束时填充输出、错误与耗时。
type ToolCallPayload struct {
	CallID     string          `json:"call_id"`
	ToolName   string          `json:"tool_name"`
	Input      json.RawMessage `json:"input,omitempty"`
	Output     string          `json:"output,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	DurationMs int64           `json:"duration_ms,omitempty"`
}

// UsagePayload 是 EventUsage 事件的负载。
type UsagePayload struct {
	Model   string    `json:"model,omitempty"`
	Usage   llm.Usage `json:"usage"`
	CostUSD float64   `json:"cost_usd"`
}

// RunCompletedPayload 是 EventRunCompleted 事件的负载。
type RunCompletedPayload struct {
	Output  string    `json:"output"`
	Usage   llm.Usage `json:"usage"`
	CostUSD float64   `json:"cost_usd"`
	Steps   int       `json:"steps"`
}

// RunFailedPayload 是 EventRunFailed 事件的负载。
type RunFailedPayload struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// RunCancelledPayload 是 EventRunCancelled 事件的负载。
type RunCancelledPayload struct {
	Reason string `json:"reason,omitempty"`
}
