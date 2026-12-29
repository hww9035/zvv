package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"zvv/pkg/llm"
	"zvv/pkg/memory"
	"zvv/pkg/retrieval"
	"zvv/pkg/sandbox"
	"zvv/pkg/toolcall"
)

// RunStatus 表示一次 Agent 运行对外可见的总体状态。
type RunStatus string

const (
	// RunStatusQueued 表示运行已入队，尚未开始执行。
	RunStatusQueued RunStatus = "queued"
	// RunStatusRunning 表示运行正在执行中。
	RunStatusRunning RunStatus = "running"
	// RunStatusCompleted 表示运行已成功结束并产出结果。
	RunStatusCompleted RunStatus = "completed"
	// RunStatusFailed 表示运行因错误中止。
	RunStatusFailed RunStatus = "failed"
	// RunStatusCancelled 表示运行被调用方取消。
	RunStatusCancelled RunStatus = "cancelled"
)

// Budget 定义单次运行在步数、token、费用和时长上的上限；零值表示不限制。
type Budget struct {
	MaxSteps        int           // 模型调用与工具执行的轮次上限
	MaxInputTokens  int           // 累计输入 token 上限
	MaxOutputTokens int           // 累计输出 token 上限
	MaxCostUSD      float64       // 累计费用上限（美元）
	MaxDuration     time.Duration // 运行总时长上限
}

// Checkpoint 是运行过程的可恢复快照，用于暂停后续跑或断点重试。
type Checkpoint struct {
	RunID     string        `json:"run_id"`
	SessionID string        `json:"session_id,omitempty"`
	TenantID  string        `json:"tenant_id,omitempty"`
	Step      int           `json:"step"`  // 已完成的模型调用轮次
	State     RunState      `json:"state"` // 保存时的状态机状态
	Messages  []llm.Message `json:"messages,omitempty"`
	Usage     llm.Usage     `json:"usage"`    // 累计 token 用量
	CostUSD   float64       `json:"cost_usd"` // 累计费用（美元）
	Output    string        `json:"output,omitempty"`
}

// RunInput 描述一次运行的全部输入参数。
type RunInput struct {
	TenantID         string
	SessionID        string
	RunID            string
	Agent            string
	Prompt           string
	Model            string
	History          []llm.Message
	Resume           *Checkpoint // 非空时从该检查点续跑，忽略 History 与 Prompt
	Budget           Budget
	Metadata         map[string]string
	MaxContextTokens int // 传给模型前的上下文 token 预算，0 表示不启用上下文压缩
}

// RunContext 在一次运行中向 Agent 注入输入、事件回调和检查点保存逻辑。
type RunContext struct {
	Input      RunInput
	Emit       EventSink                                      // 可选的事件输出回调，nil 时丢弃事件
	Checkpoint func(ctx context.Context, cp Checkpoint) error // 可选的检查点保存回调
}

// RunResult 汇总一次运行的结果、消息历史、用量与费用。
type RunResult struct {
	Status   RunStatus
	Output   string
	Messages []llm.Message
	Usage    llm.Usage
	CostUSD  float64
	Steps    int
}

// Agent 是可由运行器调度的具体 Agent 实现。
type Agent interface {
	// Name 返回 Agent 的唯一名称，用于注册表查找与日志标识。
	Name() string
	// Description 返回 Agent 的能力说明。
	Description() string
	// Run 执行一次完整运行并返回结果；出错时返回 error。
	Run(ctx context.Context, rc *RunContext) (*RunResult, error)
}

// Resolver 按名称查找已注册的 Agent，供子 Agent 调度使用。
type Resolver interface {
	// Resolve 按名称返回对应 Agent；不存在时返回 error。
	Resolve(name string) (Agent, error)
}

// Deps 是构造 Agent 时注入的外部依赖集合。
type Deps struct {
	LLM       llm.Gateway
	Tools     toolcall.Registry
	Sandbox   sandbox.Sandbox
	Memory    memory.Store
	Retrieval retrieval.Client
	Agents    Resolver
	SubRuns   SubRunStore // 子运行生命周期持久化，未注入时子 Agent 不落库、不可续跑
}

// Factory 根据依赖集合构造一个 Agent 实例。
type Factory func(deps Deps) (Agent, error)

var (
	// regMu 保护 factories 的并发读写。
	regMu sync.RWMutex
	// factories 记录已注册的 Agent 构造函数，键为 Agent 名称。
	factories = map[string]Factory{}
)

// Register 注册名为 name 的 Agent 工厂；重复注册会 panic。
func Register(name string, f Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := factories[name]; dup {
		panic(fmt.Sprintf("agent %q already registered", name))
	}
	factories[name] = f
}

// Build 使用已注册的工厂构造指定名称的 Agent；未注册或构造失败时返回 error。
func Build(name string, deps Deps) (Agent, error) {
	regMu.RLock()
	f, ok := factories[name]
	regMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("agent %q not registered", name)
	}
	return f(deps)
}

// Registered 返回当前所有已注册 Agent 的名称列表（顺序不固定）。
func Registered() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(factories))
	for name := range factories {
		out = append(out, name)
	}
	return out
}

// mapResolver 是基于名称到 Agent 映射的 Resolver 实现。
type mapResolver struct {
	agents map[string]Agent
}

// NewResolver 根据给定的 Agent 列表构造一个 Resolver，同名后者覆盖前者。
func NewResolver(agents ...Agent) Resolver {
	m := make(map[string]Agent, len(agents))
	for _, a := range agents {
		m[a.Name()] = a
	}
	return &mapResolver{agents: m}
}

// Resolve 按名称查找子 Agent；未找到时返回 error。
func (r *mapResolver) Resolve(name string) (Agent, error) {
	a, ok := r.agents[name]
	if !ok {
		return nil, fmt.Errorf("sub-agent %q not found", name)
	}
	return a, nil
}
