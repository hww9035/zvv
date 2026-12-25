package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Tenant 表示 API 租户及其限流/配额配置，存储在 tenants 表（替代原配置文件的 gateway.tenants）。
type Tenant struct {
	ID          string    // 租户 ID
	Name        string    // 租户显示名
	APIKey      string    // 用于网关鉴权的 API Key（唯一）
	RPM         int       // 每分钟请求数上限，<=0 表示不限
	DailyTokens int64     // 每日 token 配额，<=0 表示不限
	Enabled     bool      // 是否启用；禁用后对应 API Key 鉴权失败
	CreatedAt   time.Time // 创建时间
	UpdatedAt   time.Time // 最后更新时间
}

// MCPServer 表示外部 MCP 服务配置，存储在 mcp_servers 表（替代原配置文件的 mcp.servers）。
type MCPServer struct {
	Name         string    // 服务名称（主键）
	Prefix       string    // 注册工具时的名称前缀，空时由 worker 按 Name 生成
	Transport    string    // 传输方式：stdio / streamable_http（http） / sse；空时按 Command 推断
	Command      string    // stdio 方式下的可执行命令
	Args         []string  // 命令参数
	Env          []string  // 追加的环境变量（KEY=VALUE）
	URL          string    // 远程方式下的服务地址
	AllowedTools []string  // 允许注册的远端工具白名单，空表示全部
	Enabled      bool      // 是否启用；worker 启动时只加载启用的记录
	CreatedAt    time.Time // 创建时间
	UpdatedAt    time.Time // 最后更新时间
}

// ListTenants 按 id 升序返回全部租户（含已在网关侧禁用的记录，调用方按 Enabled 过滤）。
func (s *PostgresStore) ListTenants(ctx context.Context) ([]*Tenant, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, api_key, rpm, daily_tokens, enabled, created_at, updated_at
		 FROM tenants ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	defer rows.Close()
	var out []*Tenant
	for rows.Next() {
		var t Tenant
		if err := rows.Scan(&t.ID, &t.Name, &t.APIKey, &t.RPM, &t.DailyTokens, &t.Enabled, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan tenant: %w", err)
		}
		out = append(out, &t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	return out, nil
}

// UpsertTenant 按 id 插入或更新租户；id 与 api_key 必填，api_key 冲突时返回错误。
func (s *PostgresStore) UpsertTenant(ctx context.Context, t *Tenant) error {
	if t == nil || t.ID == "" {
		return errors.New("tenant id is required")
	}
	if t.APIKey == "" {
		return errors.New("tenant api_key is required")
	}
	now := time.Now().UTC()
	_, err := s.pool.Exec(ctx,
		`INSERT INTO tenants (id, name, api_key, rpm, daily_tokens, enabled, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$7)
		 ON CONFLICT (id) DO UPDATE SET
		   name=EXCLUDED.name, api_key=EXCLUDED.api_key, rpm=EXCLUDED.rpm,
		   daily_tokens=EXCLUDED.daily_tokens, enabled=EXCLUDED.enabled, updated_at=EXCLUDED.updated_at`,
		t.ID, t.Name, t.APIKey, t.RPM, t.DailyTokens, t.Enabled, now)
	if err != nil {
		return fmt.Errorf("upsert tenant %s: %w", t.ID, err)
	}
	return nil
}

// DeleteTenant 按 id 删除租户；记录不存在时不报错。
func (s *PostgresStore) DeleteTenant(ctx context.Context, id string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM tenants WHERE id=$1`, id); err != nil {
		return fmt.Errorf("delete tenant %s: %w", id, err)
	}
	return nil
}

// ListMCPServers 按 name 升序返回全部 MCP 服务配置（含禁用记录，调用方按 Enabled 过滤）。
func (s *PostgresStore) ListMCPServers(ctx context.Context) ([]*MCPServer, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT name, prefix, transport, command, args, env, url, allowed_tools, enabled, created_at, updated_at
		 FROM mcp_servers ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list mcp servers: %w", err)
	}
	defer rows.Close()
	var out []*MCPServer
	for rows.Next() {
		var (
			m                       MCPServer
			args, env, allowedTools []byte
		)
		if err := rows.Scan(&m.Name, &m.Prefix, &m.Transport, &m.Command, &args, &env, &m.URL, &allowedTools, &m.Enabled, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan mcp server: %w", err)
		}
		if len(args) > 0 {
			_ = json.Unmarshal(args, &m.Args)
		}
		if len(env) > 0 {
			_ = json.Unmarshal(env, &m.Env)
		}
		if len(allowedTools) > 0 {
			_ = json.Unmarshal(allowedTools, &m.AllowedTools)
		}
		out = append(out, &m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list mcp servers: %w", err)
	}
	return out, nil
}

// UpsertMCPServer 按 name 插入或更新 MCP 服务配置；name 必填，切片字段以 JSONB 存储。
func (s *PostgresStore) UpsertMCPServer(ctx context.Context, m *MCPServer) error {
	if m == nil || m.Name == "" {
		return errors.New("mcp server name is required")
	}
	args, err := json.Marshal(nonNilStrings(m.Args))
	if err != nil {
		return fmt.Errorf("marshal args: %w", err)
	}
	env, err := json.Marshal(nonNilStrings(m.Env))
	if err != nil {
		return fmt.Errorf("marshal env: %w", err)
	}
	allowed, err := json.Marshal(nonNilStrings(m.AllowedTools))
	if err != nil {
		return fmt.Errorf("marshal allowed_tools: %w", err)
	}
	now := time.Now().UTC()
	_, err = s.pool.Exec(ctx,
		`INSERT INTO mcp_servers (name, prefix, transport, command, args, env, url, allowed_tools, enabled, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$10)
		 ON CONFLICT (name) DO UPDATE SET
		   prefix=EXCLUDED.prefix, transport=EXCLUDED.transport, command=EXCLUDED.command,
		   args=EXCLUDED.args, env=EXCLUDED.env, url=EXCLUDED.url, allowed_tools=EXCLUDED.allowed_tools,
		   enabled=EXCLUDED.enabled, updated_at=EXCLUDED.updated_at`,
		m.Name, m.Prefix, m.Transport, m.Command, args, env, m.URL, allowed, m.Enabled, now)
	if err != nil {
		return fmt.Errorf("upsert mcp server %s: %w", m.Name, err)
	}
	return nil
}

// DeleteMCPServer 按 name 删除 MCP 服务配置；记录不存在时不报错。
func (s *PostgresStore) DeleteMCPServer(ctx context.Context, name string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM mcp_servers WHERE name=$1`, name); err != nil {
		return fmt.Errorf("delete mcp server %s: %w", name, err)
	}
	return nil
}

// nonNilStrings 将 nil 切片转为空切片，保证写入 JSONB 时是 [] 而不是 null。
func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
