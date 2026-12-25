package agenttools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"zvv/pkg/toolcall"
)

// DefaultMCPRefreshInterval 是 worker 轮询 mcp_servers 表并热更新 MCP 连接的默认周期。
const DefaultMCPRefreshInterval = 30 * time.Second

// mcpActiveEntry 记录一个当前活跃连接及其配置指纹，用于判断配置是否变化。
type mcpActiveEntry struct {
	key  string         // 配置文件指纹（specKey 结果）
	conn *MCPConnection // 已建立并通过工具注册的连接
}

// MCPReloader 管理 MCP 服务器连接的热更新：Apply 按目标配置集合与当前活跃连接做差量，
// 断开已删除或配置变化的旧连接（注销其工具并关闭会话），再连接新增/变化的服务器并注册工具。
// 连接失败不会中断其他服务器，也不会被记为活跃，下一次 Apply 会自动重试。
type MCPReloader struct {
	reg    toolcall.Registry
	logger *slog.Logger
	mu     sync.Mutex
	active map[string]*mcpActiveEntry // 服务器名 -> 活跃连接
}

// NewMCPReloader 创建 MCP 连接热更新管理器；logger 为 nil 时使用 slog.Default。
func NewMCPReloader(reg toolcall.Registry, logger *slog.Logger) *MCPReloader {
	if logger == nil {
		logger = slog.Default()
	}
	return &MCPReloader{
		reg:    reg,
		logger: logger,
		active: map[string]*mcpActiveEntry{},
	}
}

// Apply 使当前连接与 specs 保持一致：
//  1. 遍历活跃连接，服务器被移除或配置指纹变化的，断开连接并注销其注册的全部工具；
//  2. 遍历目标配置，未连接或指纹变化的重新建立连接并注册工具；
//  3. 配置未变的连接保持不动（不产生任何重连）。
//
// 返回本次处理中遇到的错误列表（配置非法或连接失败）；失败的服务器不进入活跃表，下次 Apply 重试。
func (r *MCPReloader) Apply(ctx context.Context, specs []MCPServerSpec) []error {
	r.mu.Lock()
	defer r.mu.Unlock()

	var errs []error
	desired := make(map[string]MCPServerSpec, len(specs))
	for _, s := range specs {
		if s.Name == "" {
			errs = append(errs, fmt.Errorf("mcp: server name is required"))
			continue
		}
		desired[s.Name] = s
	}

	// 1. 断开被删除或配置变化的旧连接。
	for _, name := range sortedEntryNames(r.active) {
		entry := r.active[name]
		if spec, ok := desired[name]; ok && specKey(spec) == entry.key {
			continue
		}
		r.disconnectLocked(name, entry)
	}

	// 2. 连接新增或配置变化的服务器（按名称有序处理，日志可预期）。
	names := make([]string, 0, len(desired))
	for name := range desired {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		spec := desired[name]
		key := specKey(spec)
		if entry, ok := r.active[name]; ok && entry.key == key {
			continue
		}
		conn, err := connectMCPServer(ctx, r.reg, spec, r.logger)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		r.active[name] = &mcpActiveEntry{key: key, conn: conn}
	}
	return errs
}

// Close 断开全部活跃连接并注销其工具（worker 退出时调用）。
func (r *MCPReloader) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range sortedEntryNames(r.active) {
		r.disconnectLocked(name, r.active[name])
	}
}

// disconnectLocked 注销连接注册的工具并关闭 MCP 会话，然后从活跃表移除；调用方必须持有 r.mu。
func (r *MCPReloader) disconnectLocked(name string, entry *mcpActiveEntry) {
	delete(r.active, name)
	if entry == nil || entry.conn == nil || entry.conn.Client == nil {
		return
	}
	for _, err := range entry.conn.Client.UnregisterTools(r.reg) {
		r.logger.Warn("mcp unregister tool failed", "name", name, "err", err)
	}
	if err := entry.conn.Client.Close(); err != nil {
		r.logger.Warn("mcp client close failed", "name", name, "err", err)
	}
	r.logger.Info("mcp server disconnected", "name", name)
}

// StartRefresher 周期性调用 load 拉取最新 MCP 配置并 Apply 热更新，直到 ctx 取消；
// load 或单个服务器失败只记录日志并沿用现有连接，下一次轮询自动重试。
func (r *MCPReloader) StartRefresher(ctx context.Context, interval time.Duration, load func(context.Context) ([]MCPServerSpec, error)) {
	if interval <= 0 {
		interval = DefaultMCPRefreshInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// 每次刷新独立 30s 超时，避免慢服务器拖住后续轮询。
			tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			specs, err := load(tctx)
			if err != nil {
				r.logger.Warn("load mcp servers failed", "err", err)
				cancel()
				continue
			}
			for _, err := range r.Apply(tctx, specs) {
				r.logger.Error("mcp server setup failed", "err", err)
			}
			cancel()
		}
	}
}

// specKey 生成用于判断配置是否变化的规范化指纹：归一化传输方式（空/ http）后序列化为 JSON。
// AllowedTools 顺序不影响语义，排序后参与指纹以避免无意义重连。
func specKey(s MCPServerSpec) string {
	transport := mcpTransportName(s)
	if transport == "http" {
		transport = "streamable_http"
	}
	allowed := append([]string(nil), s.AllowedTools...)
	sort.Strings(allowed)
	raw, _ := json.Marshal(struct {
		Name         string   `json:"name"`
		Prefix       string   `json:"prefix"`
		Transport    string   `json:"transport"`
		Command      string   `json:"command"`
		Args         []string `json:"args"`
		Env          []string `json:"env"`
		URL          string   `json:"url"`
		AllowedTools []string `json:"allowed_tools"`
	}{
		Name:         s.Name,
		Prefix:       s.Prefix,
		Transport:    transport,
		Command:      s.Command,
		Args:         s.Args,
		Env:          s.Env,
		URL:          s.URL,
		AllowedTools: allowed,
	})
	return string(raw)
}

// sortedEntryNames 返回活跃连接名称的有序切片，保证断开/日志顺序确定。
func sortedEntryNames(m map[string]*mcpActiveEntry) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
