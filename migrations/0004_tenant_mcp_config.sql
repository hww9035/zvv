-- 租户配置表：替代配置文件中的 gateway.tenants，网关启动/定时从此表加载 API Key 与配额。
CREATE TABLE IF NOT EXISTS tenants (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL DEFAULT '',
    api_key TEXT NOT NULL UNIQUE,
    rpm INT NOT NULL DEFAULT 0,
    daily_tokens BIGINT NOT NULL DEFAULT 0,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- MCP 服务配置表：替代配置文件中的 mcp.servers，worker 启动时从此表加载启用的服务。
CREATE TABLE IF NOT EXISTS mcp_servers (
    name TEXT PRIMARY KEY,
    prefix TEXT NOT NULL DEFAULT '',
    transport TEXT NOT NULL DEFAULT '',
    command TEXT NOT NULL DEFAULT '',
    args JSONB NOT NULL DEFAULT '[]'::jsonb,
    env JSONB NOT NULL DEFAULT '[]'::jsonb,
    url TEXT NOT NULL DEFAULT '',
    allowed_tools JSONB NOT NULL DEFAULT '[]'::jsonb,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 默认开发租户（与本地默认配置一致），可后续用 agentctl tenant set 覆盖。
INSERT INTO tenants (id, name, api_key, rpm, daily_tokens)
VALUES ('dev', 'dev', 'dev-key', 0, 0)
ON CONFLICT (id) DO NOTHING;
