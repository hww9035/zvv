package toolcall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"zvv/pkg/llm"
)

// ErrToolNotFound 表示按名称查找或移除的工具不存在。
var ErrToolNotFound = errors.New("tool not found")

// AuditEntry 是一次工具调用的审计记录，由 AuditSink 持久化。
type AuditEntry struct {
	// TenantID 为调用所属租户标识。
	TenantID string
	// SessionID 为调用所属会话标识。
	SessionID string
	// RunID 为调用所属的运行标识。
	RunID string
	// CallID 为本次调用的唯一标识。
	CallID string
	// ToolName 为被调用的工具名。
	ToolName string
	// Input 为调用传入的原始 JSON 参数。
	Input json.RawMessage
	// Output 为工具返回的文本内容。
	Output string
	// IsError 表示本次调用是否失败。
	IsError bool
	// Risk 为工具的已注册风险等级（未找到工具时为 RiskSafe）。
	Risk RiskLevel
	// DurationMs 为调用总耗时（毫秒）。
	DurationMs int64
	// StartedAt 为调用开始时间。
	StartedAt time.Time
}

// AuditSink 接收工具审计记录；记录失败不会影响工具调用本身。
type AuditSink interface {
	// RecordToolAudit 持久化一条审计记录。
	RecordToolAudit(ctx context.Context, e AuditEntry) error
}

// ManagerOptions 是构造 Manager 的配置项，零值字段会使用默认值。
type ManagerOptions struct {
	// Approver 用于审批非 RiskSafe 工具；为 nil 时此类工具一律被拒绝。
	Approver Approver
	// Audit 用于记录工具调用审计；为 nil 时不记录。
	Audit AuditSink
	// Logger 用于日志输出；为 nil 时使用 slog.Default()。
	Logger *slog.Logger
	// DefaultTimeout 为默认工具超时（<=0 时取 30s）。
	DefaultTimeout time.Duration
	// MaxOutputBytes 为工具输出截断上限（字节，<=0 时取 64KB）。
	MaxOutputBytes int
}

// Manager 是线程安全的工具注册表实现，负责注册、查找、参数校验、审批、超时执行与审计。
type Manager struct {
	// mu 保护 tools 的并发读写。
	mu sync.RWMutex
	// tools 保存已注册工具，键为工具名。
	tools map[string]Tool
	// approver 为审批器，可为 nil。
	approver Approver
	// audit 为审计记录器，可为 nil。
	audit AuditSink
	// logger 为日志器。
	logger *slog.Logger
	// defaultTimeout 为工具未指定超时时的默认值。
	defaultTimeout time.Duration
	// maxOutputBytes 为输出内容的最大字节数。
	maxOutputBytes int
	// tracer 用于创建执行链路的 OpenTelemetry span。
	tracer trace.Tracer
	// calls 为工具调用计数器，指标创建失败时可为 nil。
	calls metric.Int64Counter
}

// NewManager 使用给定配置创建 Manager，并补齐默认值及初始化 OpenTelemetry tracer/指标。
func NewManager(opts ManagerOptions) *Manager {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.DefaultTimeout <= 0 {
		opts.DefaultTimeout = 30 * time.Second
	}
	if opts.MaxOutputBytes <= 0 {
		opts.MaxOutputBytes = 64 * 1024
	}
	m := &Manager{
		tools:          map[string]Tool{},
		approver:       opts.Approver,
		audit:          opts.Audit,
		logger:         opts.Logger,
		defaultTimeout: opts.DefaultTimeout,
		maxOutputBytes: opts.MaxOutputBytes,
		tracer:         otel.Tracer("zvv/toolcall"),
	}
	if counter, err := otel.Meter("zvv/toolcall").Int64Counter("tool_calls"); err == nil {
		m.calls = counter
	}
	return m
}

// Register 校验并注册工具：名称/Handler/InputSchema 非法或重名时返回错误；缺省字段按默认值填充。
func (m *Manager) Register(_ context.Context, t Tool) error {
	if t.Name == "" {
		return errors.New("toolcall: tool name is required")
	}
	if t.Handler == nil {
		return fmt.Errorf("toolcall: tool %q has nil handler", t.Name)
	}
	if t.Description == "" {
		t.Description = t.Name
	}
	if t.Risk == "" {
		t.Risk = RiskSafe
	}
	if t.Source == "" {
		t.Source = SourceBuiltin
	}
	if t.Timeout <= 0 {
		t.Timeout = m.defaultTimeout
	}
	if len(t.InputSchema) == 0 {
		t.InputSchema = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	if !json.Valid(t.InputSchema) {
		return fmt.Errorf("toolcall: tool %q has invalid input schema", t.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.tools[t.Name]; exists {
		return fmt.Errorf("toolcall: tool %q already registered", t.Name)
	}
	m.tools[t.Name] = t
	return nil
}

// Unregister 按名称移除已注册工具，工具不存在时返回 ErrToolNotFound。
func (m *Manager) Unregister(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tools[name]; !ok {
		return ErrToolNotFound
	}
	delete(m.tools, name)
	return nil
}

// Get 按名称查找工具，返回工具值及是否存在。
func (m *Manager) Get(name string) (Tool, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tools[name]
	return t, ok
}

// List 按名称升序返回全部已注册工具的副本。
func (m *Manager) List() []Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Tool, 0, len(m.tools))
	for _, t := range m.tools {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Specs 返回工具对应的 LLM ToolSpec 列表：names 为空时返回全部工具，否则仅返回存在的那部分（缺失名称被忽略）。
func (m *Manager) Specs(names ...string) []llm.ToolSpec {
	if len(names) == 0 {
		tools := m.List()
		out := make([]llm.ToolSpec, 0, len(tools))
		for _, t := range tools {
			out = append(out, t.Spec())
		}
		return out
	}
	out := make([]llm.ToolSpec, 0, len(names))
	for _, name := range names {
		if t, ok := m.Get(name); ok {
			out = append(out, t.Spec())
		}
	}
	return out
}

// Execute 执行一次工具调用的完整流程：创建 trace span、内部执行、记录指标，并在配置了审计时写入审计记录。
// 审计失败只打告警日志；返回值始终为非 nil 的 Result。
func (m *Manager) Execute(ctx context.Context, call Call) (*Result, error) {
	start := time.Now()
	ctx, span := m.tracer.Start(ctx, "tool.execute",
		trace.WithAttributes(
			attribute.String("tool.name", call.Name),
			attribute.String("zvv.session_id", call.SessionID),
			attribute.String("zvv.run_id", call.RunID),
		))
	defer span.End()

	res := m.execute(ctx, call)
	span.SetAttributes(attribute.Bool("tool.is_error", res.IsError))
	if m.calls != nil {
		m.calls.Add(ctx, 1, metric.WithAttributes(
			attribute.String("tool", call.Name),
			attribute.Bool("is_error", res.IsError),
		))
	}

	if m.audit != nil {
		risk := RiskSafe
		if t, ok := m.Get(call.Name); ok {
			risk = t.Risk
		}
		if err := m.audit.RecordToolAudit(ctx, AuditEntry{
			TenantID:   call.TenantID,
			SessionID:  call.SessionID,
			RunID:      call.RunID,
			CallID:     call.ID,
			ToolName:   call.Name,
			Input:      call.Input,
			Output:     res.Content,
			IsError:    res.IsError,
			Risk:       risk,
			DurationMs: time.Since(start).Milliseconds(),
			StartedAt:  start,
		}); err != nil {
			m.logger.Warn("tool audit failed", "tool", call.Name, "err", err)
		}
	}
	return res, nil
}

// execute 按“查找工具→校验参数→审批→带超时执行（含 panic 恢复）”顺序执行调用；
// 任何阶段失败都返回 IsError=true 的 Result，不向调用方返回 error。
func (m *Manager) execute(ctx context.Context, call Call) *Result {
	tool, ok := m.Get(call.Name)
	if !ok {
		return &Result{Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}
	}
	if err := ValidateJSONSchema(tool.InputSchema, call.Input); err != nil {
		return &Result{Content: fmt.Sprintf("invalid arguments for %s: %v", call.Name, err), IsError: true}
	}

	if tool.Risk != RiskSafe {
		if m.approver == nil {
			return &Result{
				Content: fmt.Sprintf("tool %s requires approval (risk=%s) but no approver is configured", call.Name, tool.Risk),
				IsError: true,
			}
		}
		approved, err := m.approver.Approve(ctx, ApprovalRequest{Call: call, Risk: tool.Risk, Reason: "tool requires approval"})
		if err != nil {
			return &Result{Content: fmt.Sprintf("approval failed for %s: %v", call.Name, err), IsError: true}
		}
		if !approved {
			return &Result{Content: fmt.Sprintf("tool %s was denied by approver", call.Name), IsError: true}
		}
	}

	timeout := tool.Timeout
	if timeout <= 0 {
		timeout = m.defaultTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type outcome struct {
		res *Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				m.logger.Error("tool panicked", "tool", call.Name, "panic", p, "stack", string(debug.Stack()))
				done <- outcome{res: &Result{Content: fmt.Sprintf("tool %s panicked: %v", call.Name, p), IsError: true}}
			}
		}()
		res, err := tool.Handler(execCtx, call)
		done <- outcome{res: res, err: err}
	}()

	select {
	case o := <-done:
		return m.finishResult(call.Name, o.res, o.err)
	case <-execCtx.Done():
		select {
		case o := <-done:
			return m.finishResult(call.Name, o.res, o.err)
		default:
		}
		if ctx.Err() != nil {
			return &Result{Content: fmt.Sprintf("tool %s cancelled: %v", call.Name, ctx.Err()), IsError: true}
		}
		return &Result{Content: fmt.Sprintf("tool %s timed out after %s", call.Name, timeout), IsError: true}
	}
}

// finishResult 规范化 handler 返回：err 转为错误结果、nil Result 转为空结果错误，并按 maxOutputBytes 截断过长内容。
func (m *Manager) finishResult(name string, res *Result, err error) *Result {
	if err != nil {
		return &Result{Content: fmt.Sprintf("tool %s failed: %v", name, err), IsError: true}
	}
	if res == nil {
		return &Result{Content: "(empty result)", IsError: true}
	}
	if len(res.Content) > m.maxOutputBytes {
		res.Content = truncateUTF8(res.Content, m.maxOutputBytes) + "\n...[truncated]"
	}
	return res
}

// truncateUTF8 将字符串截断到不超过 maxBytes 字节，且不会截断到 UTF-8 多字节字符中间。
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}
