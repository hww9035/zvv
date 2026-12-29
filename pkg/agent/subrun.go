package agent

import (
	"context"
	"errors"

	"zvv/pkg/llm"
)

// ErrSubRunNotFound 表示按 ID 查询子运行记录或子运行检查点时未找到对应记录。
var ErrSubRunNotFound = errors.New("sub-run not found")

// SubRunRecord 是子运行的持久化记录，覆盖查询、结果复用与断点续跑所需的最小字段。
type SubRunRecord struct {
	// ID 为子运行标识，由父运行 ID、步序号与任务内容哈希确定性生成。
	ID string
	// ParentRunID 为派发该子运行的父运行标识。
	ParentRunID string
	// SessionID 为子运行所属会话标识。
	SessionID string
	// TenantID 为子运行所属租户标识。
	TenantID string
	// Agent 为子 Agent 注册名（如 explorer）。
	Agent string
	// Prompt 为派发给子 Agent 的任务描述。
	Prompt string
	// Status 为子运行当前状态。
	Status RunStatus
	// Output 为子运行最终报告（仅 completed 时有意义）。
	Output string
	// Usage 为子运行累计 token 用量。
	Usage llm.Usage
	// CostUSD 为子运行累计费用（美元）。
	CostUSD float64
	// Steps 为子运行的模型调用步数。
	Steps int
}

// SubRunStore 是子运行生命周期持久化的窄接口，由 runtime 用 session.Store 适配注入到 Deps；
// 未注入时 spawn_agent 退化为不落库、不可续跑的单次进程内执行。
type SubRunStore interface {
	// GetSubRun 按 ID 查询子运行记录；不存在时返回 ErrSubRunNotFound。
	GetSubRun(ctx context.Context, id string) (*SubRunRecord, error)
	// CreateSubRun 创建子运行记录（通常为 running 状态）。
	CreateSubRun(ctx context.Context, rec SubRunRecord) error
	// FinishSubRun 更新子运行记录的终态、输出与用量统计。
	FinishSubRun(ctx context.Context, rec SubRunRecord) error
	// SaveCheckpoint 保存子运行检查点（按 run_id upsert）。
	SaveCheckpoint(ctx context.Context, cp Checkpoint) error
	// LoadCheckpoint 加载子运行检查点；不存在时返回 ErrSubRunNotFound。
	LoadCheckpoint(ctx context.Context, runID string) (*Checkpoint, error)
}
