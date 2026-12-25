package toolcall

import (
	"context"
	"encoding/json"
	"time"

	"zvv/pkg/llm"
)

// RiskLevel 表示工具的风险等级，决定执行前是否需要审批。
type RiskLevel string

const (
	// RiskSafe 表示安全工具，可直接执行而无需审批。
	RiskSafe RiskLevel = "safe"
	// RiskConfirm 表示需确认的工具，由审批器决定是否放行。
	RiskConfirm RiskLevel = "confirm"
	// RiskDangerous 表示高风险工具，通常应拒绝或严格审批。
	RiskDangerous RiskLevel = "dangerous"
)

const (
	// SourceBuiltin 标识内置工具（如记忆、检索类工具）。
	SourceBuiltin = "builtin"
	// SourceMCP 标识来自 MCP 服务器适配的工具。
	SourceMCP = "mcp"
	// SourceSkill 标识由 skill 定义并注册的工具。
	SourceSkill = "skill"
)

// Call 描述一次工具调用请求及其上下文信息。
type Call struct {
	// ID 是本次调用的唯一标识，用于审计与结果关联。
	ID string
	// Name 为要调用的工具名，须与注册名一致。
	Name string
	// Input 为工具的 JSON 参数，执行前会按 InputSchema 校验。
	Input json.RawMessage
	// TenantID 为调用所属租户标识。
	TenantID string
	// SessionID 为调用所属会话标识。
	SessionID string
	// RunID 为调用所属的 agent 运行标识。
	RunID string
	// Agent 为发起调用的 agent 名称。
	Agent string
}

// Result 是工具执行的结果，Content 会作为工具消息返回给 LLM。
type Result struct {
	// Content 为工具输出的文本内容。
	Content string `json:"content"`
	// IsError 为 true 表示执行失败，Content 中为错误说明。
	IsError bool `json:"is_error,omitempty"`
	// Metadata 为可选的附加信息（如结果统计），不展示给模型时可按需使用。
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Handler 是工具的执行函数；返回 error 时 Manager 会将其包装为错误结果。
type Handler func(ctx context.Context, call Call) (*Result, error)

// Tool 描述一个可注册、可调用的工具。
type Tool struct {
	// Name 为工具唯一名称，注册时不能为空且不可重复。
	Name string
	// Description 为提供给 LLM 的工具说明；注册时为空则回退为 Name。
	Description string
	// InputSchema 为工具参数的 JSON Schema；为空时使用空的 object schema。
	InputSchema json.RawMessage
	// Risk 为风险等级；为空时默认 RiskSafe。
	Risk RiskLevel
	// Timeout 为单次执行超时；<=0 时使用 Manager 的默认超时。
	Timeout time.Duration
	// Source 为工具来源，如 builtin/mcp/skill；为空时默认 SourceBuiltin。
	Source string
	// Handler 为工具执行逻辑，注册时不能为 nil。
	Handler Handler
}

// Spec 将工具转换为提供给 LLM 的 ToolSpec（仅包含名称、描述与参数 schema）。
func (t Tool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        t.Name,
		Description: t.Description,
		InputSchema: t.InputSchema,
	}
}

// ApprovalRequest 是向 Approver 请求审批时携带的上下文。
type ApprovalRequest struct {
	// Call 为待审批的工具调用。
	Call Call
	// Risk 为该工具的风险等级。
	Risk RiskLevel
	// Reason 为请求审批的原因说明。
	Reason string
}

// Approver 决定一次工具调用是否被允许执行。
type Approver interface {
	// Approve 返回 true 表示允许执行；返回 error 时调用失败。
	Approve(ctx context.Context, req ApprovalRequest) (bool, error)
}

// Registry 是工具注册表的抽象，供上层注册、查询与执行工具。
type Registry interface {
	// Register 注册一个工具，名称或 Handler 非法、或名称重复时返回错误。
	Register(ctx context.Context, t Tool) error
	// Unregister 按名称移除工具，工具不存在时返回 ErrToolNotFound。
	Unregister(name string) error
	// Get 按名称查找工具，返回工具及其是否存在。
	Get(name string) (Tool, bool)
	// List 按名称排序返回全部已注册工具。
	List() []Tool
	// Specs 返回指定工具的 ToolSpec；names 为空时返回全部工具。
	Specs(names ...string) []llm.ToolSpec
	// Execute 校验参数、审批并执行一次工具调用，始终返回 Result（失败时 IsError 为 true）。
	Execute(ctx context.Context, call Call) (*Result, error)
}
