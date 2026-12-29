package session

import (
	"context"
	"encoding/json"
	"time"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
)

// Session 表示一个会话，聚合某租户、某 Agent 下的一组运行。
type Session struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	Agent     string    `json:"agent"`
	Title     string    `json:"title"`
	Status    string    `json:"status"` // 会话状态，创建时默认为 active
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Run 表示会话中的一次 Agent 运行及其最终结果统计；ParentRunID 非空时表示由该父运行派发的子运行。
type Run struct {
	ID          string          `json:"id"`
	SessionID   string          `json:"session_id"`
	TenantID    string          `json:"tenant_id"`
	Agent       string          `json:"agent"`
	ParentRunID string          `json:"parent_run_id,omitempty"`
	Status      agent.RunStatus `json:"status"`
	Prompt      string          `json:"prompt"`
	Output      string          `json:"output,omitempty"`
	Error       string          `json:"error,omitempty"`
	Usage       llm.Usage       `json:"usage"`
	CostUSD     float64         `json:"cost_usd"`
	Steps       int             `json:"steps"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// ToolAudit 记录一次工具调用的审计信息（输入、输出、错误、风险与耗时）。
type ToolAudit struct {
	ID         string          `json:"id"`
	TenantID   string          `json:"tenant_id"`
	SessionID  string          `json:"session_id"`
	RunID      string          `json:"run_id"`
	CallID     string          `json:"call_id"`
	ToolName   string          `json:"tool_name"`
	Input      json.RawMessage `json:"input"`
	Output     string          `json:"output"`
	IsError    bool            `json:"is_error"`
	Risk       string          `json:"risk"`
	DurationMs int64           `json:"duration_ms"`
	CreatedAt  time.Time       `json:"created_at"`
}

// Store 定义会话、运行、事件、检查点、用量、工具审计与租约的持久化接口；
// 未找到记录时返回 ErrNotFound。
type Store interface {
	// CreateSession 创建会话，为空 ID 生成 UUID，为空状态设为 active，并刷新时间戳。
	CreateSession(ctx context.Context, s *Session) error
	// GetSession 按 ID 查询会话，不存在时返回 ErrNotFound。
	GetSession(ctx context.Context, id string) (*Session, error)
	// ListSessions 按租户列出最近的会话，limit 超出 1..200 时取默认 50。
	ListSessions(ctx context.Context, tenantID string, limit int) ([]*Session, error)
	// TouchSession 更新会话的 updated_at，title 非空时同时修改标题。
	TouchSession(ctx context.Context, id, title string) error

	// CreateRun 创建运行，为空 ID 生成 UUID，并刷新时间戳。
	CreateRun(ctx context.Context, r *Run) error
	// GetRun 按 ID 查询运行，不存在时返回 ErrNotFound。
	GetRun(ctx context.Context, id string) (*Run, error)
	// UpdateRun 更新运行的状态、输出、错误、用量与步数并刷新 updated_at。
	UpdateRun(ctx context.Context, r *Run) error
	// ListRuns 按创建时间升序列出会话的所有运行。
	ListRuns(ctx context.Context, sessionID string) ([]*Run, error)

	// AppendEvents 追加事件，为 Seq 为 0 的事件原子分配会话内递增序号，返回填充后的完整事件。
	AppendEvents(ctx context.Context, events []agent.Event) ([]agent.Event, error)
	// ListEvents 按序号升序返回会话中 seq 大于 afterSeq 的事件，limit 无效时取默认 1000。
	ListEvents(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]agent.Event, error)
	// NextSeq 返回会话下一个可用的最大事件序号（MAX(seq)+1）。
	NextSeq(ctx context.Context, sessionID string) (int64, error)

	// SaveCheckpoint 保存或覆盖运行的检查点（按 run_id upsert）。
	SaveCheckpoint(ctx context.Context, cp agent.Checkpoint) error
	// LoadCheckpoint 按运行 ID 加载检查点，不存在时返回 ErrNotFound。
	LoadCheckpoint(ctx context.Context, runID string) (*agent.Checkpoint, error)
	// DeleteCheckpoint 删除运行的检查点。
	DeleteCheckpoint(ctx context.Context, runID string) error
	// DeleteEventsByRun 删除某运行的全部事件。
	DeleteEventsByRun(ctx context.Context, runID string) error

	// TenantUsageSince 汇总租户自 since 之后创建的顶层运行所消耗的 token 用量（不含子运行，子用量已并入父运行）。
	TenantUsageSince(ctx context.Context, tenantID string, since time.Time) (llm.Usage, error)

	// AppendToolAudit 追加一条工具审计记录，为空 ID/时间自动补全。
	AppendToolAudit(ctx context.Context, a ToolAudit) error
	// ListToolAudit 按创建时间升序列出某运行的全部工具审计记录。
	ListToolAudit(ctx context.Context, runID string) ([]ToolAudit, error)

	// AcquireLease 尝试为 key 获取或抢占已过期的租约，成功返回 true，租约被他人持有时返回 false。
	AcquireLease(ctx context.Context, key, owner string, ttl time.Duration) (bool, error)
	// RenewLease 由持有者续期租约，成功返回 true，未持有或已失效返回 false。
	RenewLease(ctx context.Context, key, owner string, ttl time.Duration) (bool, error)
	// ReleaseLease 由持有者释放租约，未持有租约时不做任何事。
	ReleaseLease(ctx context.Context, key, owner string) error

	// ListTenants 按 id 升序列出全部租户配置（含禁用项）。
	ListTenants(ctx context.Context) ([]*Tenant, error)
	// UpsertTenant 按 id 插入或更新租户配置；id 与 api_key 必填。
	UpsertTenant(ctx context.Context, t *Tenant) error
	// DeleteTenant 按 id 删除租户配置。
	DeleteTenant(ctx context.Context, id string) error

	// ListMCPServers 按 name 升序列出全部 MCP 服务配置（含禁用项）。
	ListMCPServers(ctx context.Context) ([]*MCPServer, error)
	// UpsertMCPServer 按 name 插入或更新 MCP 服务配置；name 必填。
	UpsertMCPServer(ctx context.Context, m *MCPServer) error
	// DeleteMCPServer 按 name 删除 MCP 服务配置。
	DeleteMCPServer(ctx context.Context, name string) error
}
