package toolcall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// mcpClientName 为连接 MCP 服务器时上报的客户端名称。
	mcpClientName = "zvv-agent"
	// mcpClientVersion 为连接 MCP 服务器时上报的客户端版本。
	mcpClientVersion = "0.1.0"
)

// MCPClient adapts an MCP server's tools into the tool registry (official MCP Go SDK).
type MCPClient struct {
	// session 为已建立的 MCP 客户端会话。
	session *mcp.ClientSession
	// prefix 为注册工具名时添加的前缀（非空时格式为 prefix_toolName）。
	prefix string
	// registered 记录本客户端成功注册到 Registry 的工具名，用于热更新时注销。
	registered []string
}

// NewMCPClient 通过给定传输层连接 MCP 服务器，返回可列取、注册并调用其工具的客户端。
func NewMCPClient(ctx context.Context, t mcp.Transport, prefix string) (*MCPClient, error) {
	client := mcp.NewClient(&mcp.Implementation{
		Name:    mcpClientName,
		Version: mcpClientVersion,
	}, nil)
	session, err := client.Connect(ctx, t, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp: connect: %w", err)
	}
	return &MCPClient{session: session, prefix: prefix}, nil
}

// Close 关闭底层 MCP 会话。
func (c *MCPClient) Close() error { return c.session.Close() }

// UnregisterTools 从 reg 注销本客户端已注册的全部工具并清空记录；
// 工具已不存在时忽略，其他注销错误通过返回值报告。用于 MCP 配置热更新时断开旧连接。
func (c *MCPClient) UnregisterTools(reg Registry) []error {
	if reg == nil || len(c.registered) == 0 {
		c.registered = nil
		return nil
	}
	var errs []error
	for _, name := range c.registered {
		if err := reg.Unregister(name); err != nil && !errors.Is(err, ErrToolNotFound) {
			errs = append(errs, fmt.Errorf("mcp: unregister tool %s: %w", name, err))
		}
	}
	c.registered = nil
	return errs
}

// RegisteredTools 返回本客户端当前已注册的工具名副本。
func (c *MCPClient) RegisteredTools() []string {
	out := make([]string, len(c.registered))
	copy(out, c.registered)
	return out
}

// RegisterTools lists tools from the MCP server and registers them in reg.
// If allowed is non-empty, only tools whose remote names are in allowed are registered.
func (c *MCPClient) RegisterTools(ctx context.Context, reg Registry, allowed []string) error {
	var (
		cursor string
		all    []*mcp.Tool
	)
	for {
		res, err := c.session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return fmt.Errorf("mcp: list tools: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}

	// 记录本次新增的名称，注册中途失败时回滚已注册部分，避免残留半套工具。
	rollback := func() {
		if len(c.registered) == 0 {
			return
		}
		for _, name := range c.registered {
			_ = reg.Unregister(name)
		}
		c.registered = nil
	}

	for _, t := range all {
		// 仅注册白名单内的工具（allowed 为空表示不过滤）
		if len(allowed) > 0 && !containsString(allowed, t.Name) {
			continue
		}
		name := t.Name
		if c.prefix != "" {
			name = c.prefix + "_" + name
		}
		schema, err := json.Marshal(t.InputSchema)
		if err != nil || len(schema) == 0 || string(schema) == "null" {
			schema = []byte(`{"type":"object","properties":{}}`)
		}
		// 默认按需审批；服务端声明只读的工具降级为安全
		risk := RiskConfirm
		if t.Annotations != nil && t.Annotations.ReadOnlyHint {
			risk = RiskSafe
		}
		remoteName := t.Name
		tool := Tool{
			Name:        name,
			Description: t.Description,
			InputSchema: schema,
			Risk:        risk,
			Source:      SourceMCP,
			Handler: func(ctx context.Context, call Call) (*Result, error) {
				var args map[string]any
				if len(call.Input) > 0 && string(call.Input) != "null" {
					if err := json.Unmarshal(call.Input, &args); err != nil {
						return nil, fmt.Errorf("mcp: invalid input for %s: %w", remoteName, err)
					}
				}
				res, err := c.session.CallTool(ctx, &mcp.CallToolParams{Name: remoteName, Arguments: args})
				if err != nil {
					return nil, err
				}
				return mcpResult(res), nil
			},
		}
		if err := reg.Register(ctx, tool); err != nil {
			rollback()
			return fmt.Errorf("mcp: register tool %s: %w", name, err)
		}
		c.registered = append(c.registered, name)
	}
	return nil
}

// mcpResult 将 MCP 调用结果转换为工具结果：按顺序拼接各 Content 项（文本取 Text，其余序列化为 JSON，以换行连接）；
// 无 Content 时回退使用 StructuredContent 的 JSON；IsError 原样透传。
func mcpResult(res *mcp.CallToolResult) *Result {
	var parts []string
	for _, content := range res.Content {
		switch v := content.(type) {
		case *mcp.TextContent:
			parts = append(parts, v.Text)
		default:
			if raw, err := json.Marshal(content); err == nil {
				parts = append(parts, string(raw))
			}
		}
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			parts = append(parts, string(raw))
		}
	}
	return &Result{Content: strings.Join(parts, "\n"), IsError: res.IsError}
}

// containsString 判断字符串切片 list 中是否包含 s。
func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
