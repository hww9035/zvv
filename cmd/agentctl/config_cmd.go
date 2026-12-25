package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"zvv/pkg/config"
	"zvv/pkg/session"
)

// tenantCmd 分派 tenant 子命令（list/set/delete），管理数据库 tenants 表中的网关租户配置。
func tenantCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: agentctl tenant <list|set|delete> [flags]")
	}
	switch args[0] {
	case "list":
		return tenantList()
	case "set":
		return tenantSet(args[1:])
	case "delete":
		return tenantDelete(args[1:])
	default:
		return fmt.Errorf("unknown tenant subcommand %q (want list|set|delete)", args[0])
	}
}

// mcpCmd 分派 mcp 子命令（list/set/delete），管理数据库 mcp_servers 表中的 MCP 服务配置。
func mcpCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: agentctl mcp <list|set|delete> [flags]")
	}
	switch args[0] {
	case "list":
		return mcpList()
	case "set":
		return mcpSet(args[1:])
	case "delete":
		return mcpDelete(args[1:])
	default:
		return fmt.Errorf("unknown mcp subcommand %q (want list|set|delete)", args[0])
	}
}

// openStore 加载配置并连接 Postgres（自动执行迁移），供 agentctl 配置类子命令使用。
func openStore(ctx context.Context) (*session.PostgresStore, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return session.NewPostgresStore(ctx, cfg.Postgres.DSN, 2)
}

// tenantList 实现 `agentctl tenant list`：打印全部租户配置（含禁用项）。
func tenantList() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	tenants, err := store.ListTenants(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("%-16s %-16s %-24s %6s %14s %8s\n", "ID", "NAME", "API_KEY", "RPM", "DAILY_TOKENS", "ENABLED")
	for _, t := range tenants {
		fmt.Printf("%-16s %-16s %-24s %6d %14d %8v\n", t.ID, t.Name, t.APIKey, t.RPM, t.DailyTokens, t.Enabled)
	}
	fmt.Printf("\ntotal=%d\n", len(tenants))
	return nil
}

// tenantSet 实现 `agentctl tenant set`：按 id 插入或更新租户（upsert）。
func tenantSet(args []string) error {
	fs := flag.NewFlagSet("tenant set", flag.ExitOnError)
	id := fs.String("id", "", "tenant id (required)")
	name := fs.String("name", "", "tenant display name")
	apiKey := fs.String("api-key", "", "API key used for gateway auth (required)")
	rpm := fs.Int("rpm", 0, "requests per minute limit, 0 = unlimited")
	dailyTokens := fs.Int64("daily-tokens", 0, "daily token quota, 0 = unlimited")
	enabled := fs.Bool("enabled", true, "whether the tenant is enabled")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id == "" || *apiKey == "" {
		return fmt.Errorf("-id and -api-key are required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	t := &session.Tenant{
		ID:          *id,
		Name:        *name,
		APIKey:      *apiKey,
		RPM:         *rpm,
		DailyTokens: *dailyTokens,
		Enabled:     *enabled,
	}
	if err := store.UpsertTenant(ctx, t); err != nil {
		return err
	}
	fmt.Printf("tenant %s saved (enabled=%v)\n", t.ID, t.Enabled)
	return nil
}

// tenantDelete 实现 `agentctl tenant delete`：按 id 删除租户。
func tenantDelete(args []string) error {
	fs := flag.NewFlagSet("tenant delete", flag.ExitOnError)
	id := fs.String("id", "", "tenant id (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id == "" {
		return fmt.Errorf("-id is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	if err := store.DeleteTenant(ctx, *id); err != nil {
		return err
	}
	fmt.Printf("tenant %s deleted\n", *id)
	return nil
}

// mcpList 实现 `agentctl mcp list`：打印全部 MCP 服务配置（含禁用项）。
func mcpList() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	servers, err := store.ListMCPServers(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("%-16s %-8s %-18s %8s  %s\n", "NAME", "PREFIX", "TRANSPORT", "ENABLED", "TARGET")
	for _, s := range servers {
		target := s.URL
		if s.Command != "" {
			target = strings.TrimSpace(s.Command + " " + strings.Join(s.Args, " "))
		}
		fmt.Printf("%-16s %-8s %-18s %8v  %s\n", s.Name, s.Prefix, s.Transport, s.Enabled, target)
	}
	fmt.Printf("\ntotal=%d\n", len(servers))
	return nil
}

// mcpSet 实现 `agentctl mcp set`：按 name 插入或更新 MCP 服务配置（upsert）。
// 列表参数（-args/-env/-allowed-tools）用逗号分隔，空串表示空列表。
func mcpSet(args []string) error {
	fs := flag.NewFlagSet("mcp set", flag.ExitOnError)
	name := fs.String("name", "", "server name (required)")
	prefix := fs.String("prefix", "", "tool name prefix (empty = derived from name)")
	transport := fs.String("transport", "", "stdio | streamable_http | sse (empty = infer from command)")
	command := fs.String("command", "", "executable command for stdio transport")
	cmdArgs := fs.String("args", "", "comma-separated command args")
	env := fs.String("env", "", "comma-separated KEY=VALUE env pairs")
	url := fs.String("url", "", "endpoint url for streamable_http / sse transport")
	allowedTools := fs.String("allowed-tools", "", "comma-separated allowed remote tool names (empty = all)")
	enabled := fs.Bool("enabled", true, "whether the server is enabled")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("-name is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	s := &session.MCPServer{
		Name:         *name,
		Prefix:       *prefix,
		Transport:    *transport,
		Command:      *command,
		Args:         splitCSV(*cmdArgs),
		Env:          splitCSV(*env),
		URL:          *url,
		AllowedTools: splitCSV(*allowedTools),
		Enabled:      *enabled,
	}
	if err := store.UpsertMCPServer(ctx, s); err != nil {
		return err
	}
	fmt.Printf("mcp server %s saved (enabled=%v); agent-worker will apply within 30s\n", s.Name, s.Enabled)
	return nil
}

// mcpDelete 实现 `agentctl mcp delete`：按 name 删除 MCP 服务配置。
func mcpDelete(args []string) error {
	fs := flag.NewFlagSet("mcp delete", flag.ExitOnError)
	name := fs.String("name", "", "server name (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("-name is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	if err := store.DeleteMCPServer(ctx, *name); err != nil {
		return err
	}
	fmt.Printf("mcp server %s deleted; agent-worker will apply within 30s\n", *name)
	return nil
}

// splitCSV 按逗号拆分字符串并去掉空白项与首尾空格，空串返回 nil。
func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
