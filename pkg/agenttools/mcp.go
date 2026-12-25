package agenttools

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"zvv/pkg/toolcall"
)

// MCPServerSpec 描述一个待连接的 MCP 服务器配置。
type MCPServerSpec struct {
	// Name 为服务器名称（必填），在未指定 Prefix 时用于生成工具名前缀。
	Name string
	// Prefix 为注册工具时使用的前缀，为空时由 Name 清洗得到。
	Prefix string
	// Transport 为传输方式：stdio、streamable_http（或 http）或 sse；为空时按 Command 是否存在自动推断。
	Transport string // stdio | streamable_http | sse
	// Command 为 stdio 传输方式下要启动的可执行程序及参数。
	Command string
	// Args 为启动 Command 时传入的参数。
	Args []string
	// Env 为追加到当前进程环境变量之上的额外环境变量（KEY=VALUE 形式）。
	Env []string
	// URL 为 streamable_http/sse 传输方式下的服务端地址。
	URL string
	// AllowedTools 为允许注册的远端工具名白名单；为空表示注册全部工具。
	AllowedTools []string
}

// MCPConnection 表示一个已成功连接并完成工具注册的 MCP 服务器。
type MCPConnection struct {
	// Name 为服务器名称。
	Name string
	// Client 为可调用及关闭的 MCP 客户端。
	Client *toolcall.MCPClient
}

// ConnectMCPServers connects to each configured MCP server and registers its tools.
// Failures on individual servers are returned as errors so callers can continue
// with the remaining servers.
func ConnectMCPServers(ctx context.Context, reg toolcall.Registry, specs []MCPServerSpec, logger *slog.Logger) ([]*MCPConnection, []error) {
	if logger == nil {
		logger = slog.Default()
	}
	var (
		conns []*MCPConnection
		errs  []error
	)
	for _, spec := range specs {
		conn, err := connectMCPServer(ctx, reg, spec, logger)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		conns = append(conns, conn)
	}
	return conns, errs
}

// connectMCPServer 连接单个 MCP 服务器并把其工具注册到 reg（成功后记录已注册工具名，便于后续注销）。
func connectMCPServer(ctx context.Context, reg toolcall.Registry, spec MCPServerSpec, logger *slog.Logger) (*MCPConnection, error) {
	if spec.Name == "" {
		return nil, fmt.Errorf("mcp: server name is required")
	}
	transport, err := buildMCPTransport(spec)
	if err != nil {
		return nil, fmt.Errorf("mcp %s: %w", spec.Name, err)
	}
	prefix := spec.Prefix
	if prefix == "" {
		prefix = sanitizePrefix(spec.Name)
	}
	client, err := toolcall.NewMCPClient(ctx, transport, prefix)
	if err != nil {
		return nil, fmt.Errorf("mcp %s: %w", spec.Name, err)
	}
	if err := client.RegisterTools(ctx, reg, spec.AllowedTools); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("mcp %s: %w", spec.Name, err)
	}
	logger.Info("mcp server connected", "name", spec.Name, "prefix", prefix, "transport", mcpTransportName(spec))
	return &MCPConnection{Name: spec.Name, Client: client}, nil
}

// mcpTransportName 返回生效的传输方式名称：未显式指定时，有 Command 视为 stdio，否则视为 streamable_http。
func mcpTransportName(spec MCPServerSpec) string {
	if spec.Transport == "" {
		if spec.Command != "" {
			return "stdio"
		}
		return "streamable_http"
	}
	return spec.Transport
}

// buildMCPTransport 按配置构造对应的 MCP 传输层，缺少 Command/URL 或传输方式不支持时返回错误。
func buildMCPTransport(spec MCPServerSpec) (mcp.Transport, error) {
	switch mcpTransportName(spec) {
	case "stdio":
		if spec.Command == "" {
			return nil, fmt.Errorf("stdio transport requires command")
		}
		cmd := exec.Command(spec.Command, spec.Args...)
		cmd.Env = append(os.Environ(), spec.Env...)
		return &mcp.CommandTransport{Command: cmd}, nil
	case "streamable_http", "http":
		if spec.URL == "" {
			return nil, fmt.Errorf("streamable_http transport requires url")
		}
		return &mcp.StreamableClientTransport{Endpoint: spec.URL}, nil
	case "sse":
		if spec.URL == "" {
			return nil, fmt.Errorf("sse transport requires url")
		}
		return &mcp.SSEClientTransport{Endpoint: spec.URL}, nil
	default:
		return nil, fmt.Errorf("unsupported transport %q", spec.Transport)
	}
}

// sanitizePrefix 将字符串转换为可用作工具名前缀的形式：仅保留字母、数字、下划线与连字符，其余替换为下划线；
// 结果为空时返回 "mcp"。
func sanitizePrefix(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "mcp"
	}
	return string(out)
}
