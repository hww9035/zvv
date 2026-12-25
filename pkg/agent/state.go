package agent

// RunState 表示 Agent 运行状态机中的单个状态。
type RunState string

const (
	// StateQueued 表示运行处于初始排队状态。
	StateQueued RunState = "queued"
	// StatePlanning 表示运行已开始并进入规划阶段。
	StatePlanning RunState = "planning"
	// StateCallingModel 表示正在调用模型。
	StateCallingModel RunState = "calling_model"
	// StateToolCall 表示正在执行工具调用。
	StateToolCall RunState = "tool_call"
	// StateWaitingApproval 表示等待人工或策略审批。
	StateWaitingApproval RunState = "waiting_approval"
	// StateVerifying 表示正在校验模型输出。
	StateVerifying RunState = "verifying"
	// StateCompleted 表示运行成功完成（终态）。
	StateCompleted RunState = "completed"
	// StateFailed 表示运行失败（终态）。
	StateFailed RunState = "failed"
	// StateCancelled 表示运行被取消（终态）。
	StateCancelled RunState = "cancelled"
)

// allowedTransitions 定义状态机中合法的状态迁移关系，键为当前状态，值为可到达状态列表。
var allowedTransitions = map[RunState][]RunState{
	StateQueued:          {StatePlanning, StateCancelled, StateFailed},
	StatePlanning:        {StateCallingModel, StateCancelled, StateFailed},
	StateCallingModel:    {StateToolCall, StateVerifying, StateCompleted, StateWaitingApproval, StateCancelled, StateFailed},
	StateToolCall:        {StateCallingModel, StateWaitingApproval, StateCancelled, StateFailed},
	StateWaitingApproval: {StateToolCall, StateCallingModel, StateFailed, StateCancelled},
	StateVerifying:       {StateCallingModel, StateCompleted, StateFailed, StateCancelled},
	StateCompleted:       {},
	StateFailed:          {},
	StateCancelled:       {},
}

// CanTransition 判断从 from 状态迁移到 to 状态在状态机中是否合法。
func CanTransition(from, to RunState) bool {
	for _, s := range allowedTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Terminal 报告该状态是否为终态（completed/failed/cancelled）。
func (s RunState) Terminal() bool {
	return s == StateCompleted || s == StateFailed || s == StateCancelled
}
