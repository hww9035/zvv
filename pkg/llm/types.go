package llm

import "encoding/json"

// Role 表示对话消息的角色，取值与 Anthropic/OpenAI 协议中的角色对应。
type Role string

const (
	// RoleSystem 系统提示消息，提供模型行为指令，不属于普通对话轮次。
	RoleSystem Role = "system"
	// RoleUser 用户消息。
	RoleUser Role = "user"
	// RoleAssistant 模型（助手）回复消息。
	RoleAssistant Role = "assistant"
	// RoleTool 工具结果消息，用于回传工具执行结果。
	RoleTool Role = "tool"
)

// BlockType 表示 ContentBlock 的内容块类型。
type BlockType string

const (
	// BlockText 文本内容块。
	BlockText BlockType = "text"
	// BlockThinking 思考过程内容块（扩展思考/推理内容）。
	BlockThinking BlockType = "thinking"
	// BlockToolUse 模型发起的工具调用内容块。
	BlockToolUse BlockType = "tool_use"
	// BlockToolResult 工具调用结果内容块。
	BlockToolResult BlockType = "tool_result"
)

// ContentBlock 是消息中的一个内容块，同一结构体复用于文本、思考、工具调用和工具结果。
// 不同 Type 只使用其对应的字段子集，其余字段留空。
type ContentBlock struct {
	Type      BlockType       `json:"type"`                  // 内容块类型，决定其余字段的解释方式
	Text      string          `json:"text,omitempty"`        // BlockText 的正文；在 RoleTool 消息中也可承载工具结果文本
	Thinking  string          `json:"thinking,omitempty"`    // BlockThinking 的思考正文
	Signature string          `json:"signature,omitempty"`   // BlockThinking 的完整性签名，回传模型时需原样带上
	ToolUseID string          `json:"tool_use_id,omitempty"` // 工具调用 ID：ToolUse 时为本次调用 ID，ToolResult 时为对应调用的 ID
	ToolName  string          `json:"name,omitempty"`        // 被调用工具名称，仅 BlockToolUse 使用
	Input     json.RawMessage `json:"input,omitempty"`       // 工具调用参数 JSON，仅 BlockToolUse 使用，必须为合法 JSON
	Content   string          `json:"content,omitempty"`     // 工具结果文本，仅 BlockToolResult 使用
	IsError   bool            `json:"is_error,omitempty"`    // 工具结果是否表示失败，仅 BlockToolResult 使用
}

// TextBlock 构造一个文本内容块。
func TextBlock(text string) ContentBlock {
	return ContentBlock{Type: BlockText, Text: text}
}

// ThinkingBlock 构造一个思考内容块，signature 为模型返回的完整性签名，可为空。
func ThinkingBlock(text, signature string) ContentBlock {
	return ContentBlock{Type: BlockThinking, Thinking: text, Signature: signature}
}

// ToolUseBlock 构造一个模型发起的工具调用内容块，input 为参数 JSON。
func ToolUseBlock(id, name string, input json.RawMessage) ContentBlock {
	return ContentBlock{Type: BlockToolUse, ToolUseID: id, ToolName: name, Input: input}
}

// ToolResultBlock 构造一个工具结果内容块，isError 标记该结果是否为执行错误。
func ToolResultBlock(toolUseID, content string, isError bool) ContentBlock {
	return ContentBlock{Type: BlockToolResult, ToolUseID: toolUseID, Content: content, IsError: isError}
}

// Message 表示一条对话消息，由角色和若干有序内容块组成。
type Message struct {
	Role    Role           `json:"role"`    // 消息角色
	Content []ContentBlock `json:"content"` // 按顺序排列的内容块
}

// UserMessage 构造一条用户消息。
func UserMessage(blocks ...ContentBlock) Message {
	return Message{Role: RoleUser, Content: blocks}
}

// AssistantMessage 构造一条助手消息。
func AssistantMessage(blocks ...ContentBlock) Message {
	return Message{Role: RoleAssistant, Content: blocks}
}

// TextMessage 构造一条只含单个文本块、指定角色的消息。
func TextMessage(role Role, text string) Message {
	return Message{Role: role, Content: []ContentBlock{TextBlock(text)}}
}

// ToolSpec 描述一个可调用工具，用于向模型声明工具的名称、说明和 JSON Schema 参数定义。
type ToolSpec struct {
	Name        string          `json:"name"`         // 工具名称，模型调用时通过该名称引用
	Description string          `json:"description"`  // 工具用途说明
	InputSchema json.RawMessage `json:"input_schema"` // 参数 JSON Schema，需为合法 JSON 对象
}

// RequestMetadata 携带用于观测和追踪的请求元信息，不发送给模型供应商。
type RequestMetadata struct {
	TenantID  string // 租户标识，用于日志/链路归属
	SessionID string // 会话标识，写入 span 属性 zvv.session_id
	RunID     string // 单次运行标识，写入 span 属性 zvv.run_id
	Agent     string // 发起请求的 Agent 名称
}

// Request 是对 provider 发起一次对话请求的统一入参。
type Request struct {
	Model             string          // 模型别名或 provider 前缀形式，由网关解析路由
	System            string          // 系统提示词；若 Messages 中含 system 角色消息会被合并
	Messages          []Message       // 对话消息序列（不含系统消息时为完整上下文）
	Tools             []ToolSpec      // 可调用工具列表，为空表示不启用工具
	MaxTokens         int             // 最大输出 token 数，<=0 时使用路由或 provider 默认值
	Temperature       *float64        // 采样温度，nil 表示不传该参数
	StopSequences     []string        // 停止序列
	EnablePromptCache bool            // 是否启用提示词缓存（如 Anthropic cache_control）
	Metadata          RequestMetadata // 观测元信息
}

// Usage 记录一次请求的 token 消耗口径。
type Usage struct {
	InputTokens      int `json:"input_tokens"`                 // 输入 token 总数，含缓存读取与缓存写入部分
	OutputTokens     int `json:"output_tokens"`                // 输出 token 数
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`  // 命中提示词缓存的输入 token 数（已计入 InputTokens）
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"` // 写入提示词缓存的输入 token 数（已计入 InputTokens）
}

// Add 返回两个 Usage 逐项相加的结果，用于多轮/流式累计。
func (u Usage) Add(o Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + o.InputTokens,
		OutputTokens:     u.OutputTokens + o.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + o.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + o.CacheWriteTokens,
	}
}

const (
	// StopReasonEndTurn 模型自然结束回复。
	StopReasonEndTurn = "end_turn"
	// StopReasonToolUse 模型因发起工具调用而停止。
	StopReasonToolUse = "tool_use"
	// StopReasonMaxTokens 达到最大输出 token 限制而截断。
	StopReasonMaxTokens = "max_tokens"
	// StopReasonStopSequence 命中停止序列。
	StopReasonStopSequence = "stop_sequence"
	// StopReasonRefusal 模型因内容安全策略拒绝继续生成。
	StopReasonRefusal = "refusal"
)

// Response 是一次非流式对话的完整结果。
type Response struct {
	ID         string         `json:"id"`          // 供应商返回的响应 ID
	Model      string         `json:"model"`       // 对外返回的模型别名（网关已改写为路由名）
	StopReason string         `json:"stop_reason"` // 归一化后的停止原因，见 StopReason* 常量
	Content    []ContentBlock `json:"content"`     // 模型生成的按序内容块
	Usage      Usage          `json:"usage"`       // token 用量
	CostUSD    float64        `json:"cost_usd"`    // 按路由定价计算的费用（美元）
}

// StreamEventType 表示流式事件类型，是 provider 无关的统一事件模型。
type StreamEventType string

const (
	// StreamMessageStart 消息开始，可携带初始 Usage。
	StreamMessageStart StreamEventType = "message_start"
	// StreamTextDelta 文本增量，Text 字段为新片段。
	StreamTextDelta StreamEventType = "text_delta"
	// StreamThinkingDelta 思考增量，Thinking 字段为新片段。
	StreamThinkingDelta StreamEventType = "thinking_delta"
	// StreamToolUseStart 工具调用开始，携带 ToolUseID 与 ToolName。
	StreamToolUseStart StreamEventType = "tool_use_start"
	// StreamToolUseDelta 工具调用参数增量，InputDelta 为 JSON 片段。
	StreamToolUseDelta StreamEventType = "tool_use_delta"
	// StreamToolUseEnd 工具调用参数完整结束，Input 为解析后的完整参数 JSON。
	StreamToolUseEnd StreamEventType = "tool_use_end"
	// StreamUsage 用量更新，Usage 为当前累计用量快照。
	StreamUsage StreamEventType = "usage"
	// StreamMessageEnd 消息结束，Response 为按流式内容拼装出的完整响应。
	StreamMessageEnd StreamEventType = "message_end"
	// StreamError 流式处理出错，Err 为错误详情。
	StreamError StreamEventType = "error"
)

// StreamEvent 是流式对话中的一个事件，仅使用与 Type 相关的字段。
type StreamEvent struct {
	Type       StreamEventType // 事件类型
	Text       string          // 文本增量或消息相关文本
	Thinking   string          // 思考增量
	Signature  string          // 思考内容签名
	ToolUseID  string          // 工具调用 ID
	ToolName   string          // 工具名称
	InputDelta string          // 工具参数 JSON 增量片段
	Input      json.RawMessage // 工具调用结束时解析出的完整参数 JSON
	Usage      *Usage          // 用量快照，可能为 nil
	Response   *Response       // 完整响应，仅 StreamMessageEnd 携带
	Err        error           // 错误，仅 StreamError 携带
}
