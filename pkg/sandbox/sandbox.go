package sandbox

import (
	"context"
	"io"
	"time"
)

// Quotas 描述单个沙箱实例的资源配额与网络限制。
type Quotas struct {
	CPUCores        float64       // CPU 核数上限
	MemoryMB        int           // 内存上限（MB）
	DiskMB          int           // 磁盘配额（MB），当前实现未强制生效
	PidsLimit       int           // 容器内最大进程数
	Timeout         time.Duration // 默认命令超时时间
	NetworkDisabled bool          // 是否禁用容器网络
}

// CreateSpec 描述创建沙箱实例所需的参数。
type CreateSpec struct {
	Image     string            // 容器镜像，为空时使用服务端默认镜像
	WorkDir   string            // 容器内工作目录，为空时默认为 /workspace
	SessionID string            // 会话 ID；非空时工作区在会话间共享以便多轮延续
	Env       map[string]string // 注入容器的额外环境变量
	Quotas    Quotas            // 资源配额，零值字段回退到服务端默认配置
}

// Instance 表示一个已创建的沙箱实例。
type Instance struct {
	ID        string    // 实例唯一 ID
	Name      string    // Docker 容器名
	WorkDir   string    // 容器内挂载的工作目录
	HostDir   string    // 宿主机上对应的工作区目录
	CreatedAt time.Time // 创建时间（UTC）
}

// ExecOptions 描述单次命令执行的选项。
type ExecOptions struct {
	WorkDir string            // 执行目录，为空时使用实例的 WorkDir
	Env     map[string]string // 仅在本次执行生效的环境变量
	Timeout time.Duration     // 本次执行超时时间，<=0 时使用默认超时
}

// ExecResult 描述一次命令执行的结果。
type ExecResult struct {
	ExitCode   int    // 进程退出码；超时时为 -1
	Stdout     string // 标准输出内容
	Stderr     string // 标准错误内容
	DurationMs int64  // 执行耗时（毫秒）
	TimedOut   bool   // 是否因超时被终止
}

// StreamChunk 表示流式输出中的一行数据。
type StreamChunk struct {
	Stream string // 输出流标识，取值为 "stdout" 或 "stderr"
	Data   string // 该行文本内容（不含换行符）
}

// ExecHandler 是流式输出的回调函数，每个输出行触发一次；返回 error 会终止命令执行。
type ExecHandler func(chunk StreamChunk) error

// Sandbox 抽象沙箱生命周期与文件操作，便于替换不同后端实现。
type Sandbox interface {
	// Create 按规格创建沙箱实例，失败时返回错误。
	Create(ctx context.Context, spec CreateSpec) (*Instance, error)
	// Exec 在实例内执行一次性命令，非零退出码通过 ExecResult.ExitCode 返回而非 error。
	Exec(ctx context.Context, id string, cmd []string, opts ExecOptions) (*ExecResult, error)
	// ExecStream 以流式方式执行命令，逐行回调 ExecHandler；回调出错会中止命令并返回该错误。
	ExecStream(ctx context.Context, id string, cmd []string, opts ExecOptions, h ExecHandler) (*ExecResult, error)
	// WriteFile 将 r 的内容写入实例内指定绝对路径，必要时创建父目录。
	WriteFile(ctx context.Context, id, path string, r io.Reader) error
	// ReadFile 读取实例内指定文件，返回的 ReadCloser 读完即结束（不占用长连接）。
	ReadFile(ctx context.Context, id, path string) (io.ReadCloser, error)
	// Destroy 销毁实例：删除容器并清理实例工作区（会话工作区保留）。
	Destroy(ctx context.Context, id string) error
	// Health 检查沙箱后端是否可用。
	Health(ctx context.Context) error
}
