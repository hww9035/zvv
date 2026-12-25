package toolcall

import (
	"context"

	"zvv/pkg/memory"
	"zvv/pkg/retrieval"
	"zvv/pkg/sandbox"
)

// ExecEnv carries per-run runtime handles that tool handlers can access via context.
type ExecEnv struct {
	// TenantID 为当前执行所属的租户标识。
	TenantID string
	// SessionID 为当前执行所属的会话标识。
	SessionID string
	// RunID 为当前 agent 运行标识。
	RunID string
	// Agent 为当前执行所属的 agent 名称。
	Agent string

	// Sandbox 为可供工具使用的沙箱实例，可能为 nil。
	Sandbox sandbox.Sandbox
	// SandboxID 为沙箱实例标识。
	SandboxID string
	// WorkDir 为工具在沙箱内的工作目录。
	WorkDir string

	// Memory 为记忆存储句柄，未配置时为 nil。
	Memory memory.Store
	// Retrieval 为检索服务客户端，未配置时为 nil。
	Retrieval retrieval.Client

	// Extra 为调用方自定义的附加运行时数据。
	Extra map[string]any
}

// envKey 是 context 中存放 *ExecEnv 的私有键类型，避免与其他键冲突。
type envKey struct{}

// WithEnv 将 ExecEnv 注入 context，供工具 handler 通过 EnvFrom 取回。
func WithEnv(ctx context.Context, env *ExecEnv) context.Context {
	return context.WithValue(ctx, envKey{}, env)
}

// EnvFrom 从 context 中取出 ExecEnv；未注入时返回 nil。
func EnvFrom(ctx context.Context) *ExecEnv {
	env, _ := ctx.Value(envKey{}).(*ExecEnv)
	return env
}
