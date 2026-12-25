package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration supports "30s" style strings and plain second counts in YAML.
type Duration time.Duration

// UnmarshalYAML 从 YAML 标量中解析 Duration，支持 time.ParseDuration 格式或纯整数秒数。
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar, got kind %v", node.Kind)
	}
	if v, err := time.ParseDuration(node.Value); err == nil {
		*d = Duration(v)
		return nil
	}
	if n, err := strconv.Atoi(node.Value); err == nil {
		*d = Duration(time.Duration(n) * time.Second)
		return nil
	}
	return fmt.Errorf("invalid duration %q", node.Value)
}

// Std 将 Duration 转换为标准库的 time.Duration。
func (d Duration) Std() time.Duration { return time.Duration(d) }

// Config 是服务的顶层配置，对应 YAML 文件中的所有配置段。
type Config struct {
	Env           string              `yaml:"env"`
	Gateway       GatewayConfig       `yaml:"gateway"`
	Worker        WorkerConfig        `yaml:"worker"`
	Postgres      PostgresConfig      `yaml:"postgres"`
	Redis         RedisConfig         `yaml:"redis"`
	Kafka         KafkaConfig         `yaml:"kafka"`
	LLM           LLMConfig           `yaml:"llm"`
	Embedding     EmbeddingConfig     `yaml:"embedding"`
	Retrieval     RetrievalConfig     `yaml:"retrieval"`
	Sandbox       SandboxConfig       `yaml:"sandbox"`
	Observability ObservabilityConfig `yaml:"observability"`
}

// EmbeddingConfig 配置向量化（embedding）服务的提供方与模型。
type EmbeddingConfig struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	BaseURL  string `yaml:"base_url"`
	APIKey   string `yaml:"api_key"`
	Dim      int    `yaml:"dim"` // 输出向量维度
}

// RetrievalConfig 配置检索服务的监听地址、外部地址与召回参数。
type RetrievalConfig struct {
	Addr           string  `yaml:"addr"`
	ServiceURL     string  `yaml:"service_url"` // 外部检索服务地址，为空时使用本地服务
	TopK           int     `yaml:"top_k"`       // 默认返回结果数
	RerankWeight   float64 `yaml:"rerank_weight"`
	EnableFeedback bool    `yaml:"enable_feedback"`
}

// GatewayConfig 配置 API 网关的监听地址与限流策略。
// 说明：租户（tenants）与 MCP 服务（mcp.servers）配置已迁移到数据库表
// （tenants / mcp_servers，见 migrations/0004_tenant_mcp_config.sql），不再从配置文件读取。
type GatewayConfig struct {
	Addr      string          `yaml:"addr"`
	RateLimit RateLimitConfig `yaml:"rate_limit"`
}

// RateLimitConfig 配置令牌桶限流参数。
type RateLimitConfig struct {
	RPS   float64 `yaml:"rps"`   // 每秒补充的令牌数
	Burst int     `yaml:"burst"` // 桶容量（允许的突发量）
}

// WorkerConfig 配置任务 worker 的并发、租约、超时与默认预算。
type WorkerConfig struct {
	HealthAddr        string   `yaml:"health_addr"`
	Concurrency       int      `yaml:"concurrency"`
	LeaseTTL          Duration `yaml:"lease_ttl"`          // 任务租约有效期
	HeartbeatInterval Duration `yaml:"heartbeat_interval"` // 租约续期心跳间隔
	RunTimeout        Duration `yaml:"run_timeout"`        // 单次运行超时时间
	MaxSteps          int      `yaml:"max_steps"`
	MaxCostUSD        float64  `yaml:"max_cost_usd"`
	MaxInputTokens    int      `yaml:"max_input_tokens"`
	MaxOutputTokens   int      `yaml:"max_output_tokens"`
	AutoApprove       bool     `yaml:"auto_approve"` // 为 true 时自动批准需要审批的操作
}

// PostgresConfig 配置 Postgres 连接串与连接池上限。
type PostgresConfig struct {
	DSN      string `yaml:"dsn"`
	MaxConns int    `yaml:"max_conns"`
}

// RedisConfig 配置 Redis 连接参数。
type RedisConfig struct {
	Addr     string `yaml:"addr"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
}

// KafkaConfig 配置 Kafka broker 及各消息主题。
type KafkaConfig struct {
	Brokers     []string `yaml:"brokers"`
	TaskTopic   string   `yaml:"task_topic"`   // 任务投递主题
	EventTopic  string   `yaml:"event_topic"`  // 事件发布主题
	DLQTopic    string   `yaml:"dlq_topic"`    // 死信队列主题
	WorkerGroup string   `yaml:"worker_group"` // worker 消费组
}

// LLMConfig 配置 LLM 网关的默认模型、提供方、模型路由与降级策略。
type LLMConfig struct {
	DefaultModel string                    `yaml:"default_model"`
	Providers    map[string]ProviderConfig `yaml:"providers"`
	Models       map[string]ModelRoute     `yaml:"models"`    // 模型别名到提供方及计费信息的映射
	Fallbacks    map[string][]string       `yaml:"fallbacks"` // 模型失败时按序尝试的备用模型
	Timeout      Duration                  `yaml:"timeout"`
	MaxRetries   int                       `yaml:"max_retries"`
}

// ProviderConfig 描述单个 LLM 提供方的连接参数。
type ProviderConfig struct {
	Type    string   `yaml:"type"`
	BaseURL string   `yaml:"base_url"`
	APIKey  string   `yaml:"api_key"`
	Timeout Duration `yaml:"timeout"`
}

// ModelRoute 描述一个模型别名的路由目标、输出上限与计费单价。
type ModelRoute struct {
	Provider             string  `yaml:"provider"`
	Model                string  `yaml:"model"` // 提供方侧的真实模型名
	MaxTokens            int     `yaml:"max_tokens"`
	InputCostPerMTok     float64 `yaml:"input_cost_per_mtok"`      // 每百万输入 token 费用（美元）
	OutputCostPerMTok    float64 `yaml:"output_cost_per_mtok"`     // 每百万输出 token 费用（美元）
	CacheReadCostPerMTok float64 `yaml:"cache_read_cost_per_mtok"` // 每百万缓存读取 token 费用（美元）
}

// SandboxConfig 配置代码执行沙箱的驱动与资源限制。
type SandboxConfig struct {
	Driver          string   `yaml:"driver"`
	Image           string   `yaml:"image"`
	WorkRoot        string   `yaml:"work_root"`
	DefaultTimeout  Duration `yaml:"default_timeout"`
	MemoryMB        int      `yaml:"memory_mb"`
	CPUCores        float64  `yaml:"cpu_cores"`
	PidsLimit       int      `yaml:"pids_limit"`
	NetworkDisabled bool     `yaml:"network_disabled"`
}

// ObservabilityConfig 配置日志/追踪等可观测性开关与 OTLP 导出参数。
type ObservabilityConfig struct {
	Enabled        bool    `yaml:"enabled"`
	ServiceName    string  `yaml:"service_name"`
	ServiceVersion string  `yaml:"service_version"`
	OTLPEndpoint   string  `yaml:"otlp_endpoint"`
	SampleRatio    float64 `yaml:"sample_ratio"`
}

// Default 返回带默认值（本地开发可直接使用）的 Config。
func Default() *Config {
	return &Config{
		Env: "dev",
		Gateway: GatewayConfig{
			Addr:      ":8081",
			RateLimit: RateLimitConfig{RPS: 50, Burst: 100},
		},
		Worker: WorkerConfig{
			HealthAddr:        ":8087",
			Concurrency:       4,
			LeaseTTL:          Duration(2 * time.Minute),
			HeartbeatInterval: Duration(15 * time.Second),
			RunTimeout:        Duration(15 * time.Minute),
			MaxSteps:          40,
			MaxCostUSD:        5,
			MaxInputTokens:    2_000_000,
			MaxOutputTokens:   200_000,
		},
		Postgres: PostgresConfig{
			DSN:      "postgres://postgres:123456@localhost:5432/postgres?sslmode=disable",
			MaxConns: 20,
		},
		Redis: RedisConfig{Addr: "localhost:6379"},
		Kafka: KafkaConfig{
			Brokers:     []string{"localhost:9092"},
			TaskTopic:   "agent.tasks",
			EventTopic:  "agent.events",
			DLQTopic:    "agent.tasks.dlq",
			WorkerGroup: "agent-worker",
		},
		LLM: LLMConfig{
			DefaultModel: "deepseek-flash",
			Timeout:      Duration(2 * time.Minute),
			MaxRetries:   2,
			Providers: map[string]ProviderConfig{
				"anthropic": {
					Type:    "anthropic",
					BaseURL: "https://api.anthropic.com",
					APIKey:  os.Getenv("ANTHROPIC_API_KEY"),
				},
				"openai": {
					Type:    "openai",
					BaseURL: "https://api.openai.com/v1",
					APIKey:  os.Getenv("OPENAI_API_KEY"),
				},
				"deepseek": {
					Type:    "openai",
					BaseURL: "https://api.deepseek.com/v1",
					APIKey:  os.Getenv("DEEPSEEK_API_KEY"),
				},
				"qwen": {
					Type:    "openai",
					BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1",
					APIKey:  firstEnv("DASHSCOPE_API_KEY", "QWEN_API_KEY"),
				},
				"kimi": {
					Type:    "openai",
					BaseURL: "https://api.moonshot.cn/v1",
					APIKey:  firstEnv("MOONSHOT_API_KEY", "KIMI_API_KEY"),
				},
				"gemini": {
					Type:    "openai",
					BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai",
					APIKey:  firstEnv("GEMINI_API_KEY", "GOOGLE_API_KEY"),
				},
			},
			Models: map[string]ModelRoute{
				"claude-sonnet-4-6": {
					Provider: "anthropic", Model: "claude-sonnet-4-6", MaxTokens: 8192,
					InputCostPerMTok: 3, OutputCostPerMTok: 15, CacheReadCostPerMTok: 0.3,
				},
				"claude-haiku-4-5": {
					Provider: "anthropic", Model: "claude-haiku-4-5", MaxTokens: 8192,
					InputCostPerMTok: 1, OutputCostPerMTok: 5, CacheReadCostPerMTok: 0.1,
				},
				"gpt-4.1": {
					Provider: "openai", Model: "gpt-4.1", MaxTokens: 8192,
					InputCostPerMTok: 2, OutputCostPerMTok: 8, CacheReadCostPerMTok: 0.5,
				},
				"gpt-4o-mini": {
					Provider: "openai", Model: "gpt-4o-mini", MaxTokens: 8192,
					InputCostPerMTok: 0.15, OutputCostPerMTok: 0.6, CacheReadCostPerMTok: 0.075,
				},
				"deepseek-flash": {
					Provider: "deepseek", Model: "deepseek-flash", MaxTokens: 8192,
					InputCostPerMTok: 0.30, OutputCostPerMTok: 1.20, CacheReadCostPerMTok: 0.03,
				},
				"deepseek-v4-pro": {
					Provider: "deepseek", Model: "deepseek-v4-pro", MaxTokens: 8192,
					InputCostPerMTok: 1.32, OutputCostPerMTok: 3.96, CacheReadCostPerMTok: 0.132,
				},
				"qwen-max": {
					Provider: "qwen", Model: "qwen-max", MaxTokens: 8192,
					InputCostPerMTok: 1.6, OutputCostPerMTok: 6.4, CacheReadCostPerMTok: 0.64,
				},
				"qwen-plus": {
					Provider: "qwen", Model: "qwen-plus", MaxTokens: 8192,
					InputCostPerMTok: 0.4, OutputCostPerMTok: 1.2, CacheReadCostPerMTok: 0.16,
				},
				"qwen-turbo": {
					Provider: "qwen", Model: "qwen-turbo", MaxTokens: 8192,
					InputCostPerMTok: 0.05, OutputCostPerMTok: 0.2, CacheReadCostPerMTok: 0.02,
				},
				"kimi-k2-turbo-preview": {
					Provider: "kimi", Model: "kimi-k2-turbo-preview", MaxTokens: 8192,
					InputCostPerMTok: 0.6, OutputCostPerMTok: 2.5, CacheReadCostPerMTok: 0.15,
				},
				"moonshot-v1-8k": {
					Provider: "kimi", Model: "moonshot-v1-8k", MaxTokens: 8192,
					InputCostPerMTok: 1.68, OutputCostPerMTok: 1.68,
				},
				"gemini-2.5-pro": {
					Provider: "gemini", Model: "gemini-2.5-pro", MaxTokens: 8192,
					InputCostPerMTok: 1.25, OutputCostPerMTok: 10, CacheReadCostPerMTok: 0.3125,
				},
				"gemini-2.5-flash": {
					Provider: "gemini", Model: "gemini-2.5-flash", MaxTokens: 8192,
					InputCostPerMTok: 0.3, OutputCostPerMTok: 2.5, CacheReadCostPerMTok: 0.075,
				},
			},
			Fallbacks: map[string][]string{
				"claude-sonnet-4-6":     {"gpt-4.1", "deepseek-flash"},
				"gpt-4.1":               {"claude-sonnet-4-6", "deepseek-flash"},
				"deepseek-flash":        {"gpt-4o-mini"},
				"deepseek-v4-pro":       {"deepseek-flash"},
				"qwen-max":              {"qwen-plus", "deepseek-flash"},
				"qwen-plus":             {"qwen-max", "deepseek-flash"},
				"kimi-k2-turbo-preview": {"qwen-plus", "deepseek-flash"},
				"gemini-2.5-pro":        {"gemini-2.5-flash", "gpt-4.1"},
				"gemini-2.5-flash":      {"gpt-4o-mini"},
			},
		},
		Embedding: EmbeddingConfig{
			Provider: "hash",
			Model:    "text-embedding-3-small",
			BaseURL:  "https://api.openai.com/v1",
			APIKey:   os.Getenv("OPENAI_API_KEY"),
			Dim:      1536,
		},
		Retrieval: RetrievalConfig{
			Addr:           ":8088",
			TopK:           8,
			RerankWeight:   0.15,
			EnableFeedback: true,
		},
		Sandbox: SandboxConfig{
			Driver:          "docker",
			Image:           "zvv-sandbox-go:1.27",
			WorkRoot:        "/tmp/zvv-sandbox",
			DefaultTimeout:  Duration(2 * time.Minute),
			MemoryMB:        1024,
			CPUCores:        1,
			PidsLimit:       256,
			NetworkDisabled: true,
		},
		Observability: ObservabilityConfig{
			Enabled:        false,
			ServiceName:    "zvv",
			ServiceVersion: "0.1.0",
			OTLPEndpoint:   "",
			SampleRatio:    1.0,
		},
	}
}

// Load 从默认值出发加载配置：若 ZVV_CONFIG 指定或当前目录存在 config.yaml 则解析覆盖
// （支持环境变量展开），最后应用 ZVV_* 环境变量覆盖。
func Load() (*Config, error) {
	cfg := Default()

	path := os.Getenv("ZVV_CONFIG")
	if path == "" {
		if _, err := os.Stat("config.yaml"); err == nil {
			path = "config.yaml"
		}
	}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := yaml.Unmarshal([]byte(os.ExpandEnv(string(raw))), cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	applyEnv(cfg)
	return cfg, nil
}

// applyEnv 读取 ZVV_* 等环境变量并覆盖配置中对应的非空项。
func applyEnv(c *Config) {
	if v := os.Getenv("ZVV_ENV"); v != "" {
		c.Env = v
	}
	if v := os.Getenv("ZVV_POSTGRES_DSN"); v != "" {
		c.Postgres.DSN = v
	}
	if v := os.Getenv("ZVV_REDIS_ADDR"); v != "" {
		c.Redis.Addr = v
	}
	if v := os.Getenv("ZVV_KAFKA_BROKERS"); v != "" {
		c.Kafka.Brokers = splitList(v)
	}
	if v := os.Getenv("ZVV_GATEWAY_ADDR"); v != "" {
		c.Gateway.Addr = v
	}
	if v := os.Getenv("ZVV_OBSERVABILITY_ENABLED"); v != "" {
		c.Observability.Enabled = parseBool(v)
	}
	if v := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); v != "" && c.Observability.OTLPEndpoint == "" {
		c.Observability.OTLPEndpoint = v
		c.Observability.Enabled = true
	}
	if v := os.Getenv("ZVV_WORKER_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Worker.Concurrency = n
		}
	}
	if v := os.Getenv("ZVV_RETRIEVAL_URL"); v != "" {
		c.Retrieval.ServiceURL = v
	}
	if v := os.Getenv("ZVV_RETRIEVAL_ADDR"); v != "" {
		c.Retrieval.Addr = v
	}
}

// splitList 按逗号拆分字符串并去掉空白项与首尾空格。
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseBool 解析布尔字符串；解析失败时返回 false。
func parseBool(s string) bool {
	b, err := strconv.ParseBool(s)
	return err == nil && b
}

// firstEnv 按顺序返回第一个非空环境变量的值，用于兼容同一供应商的多种密钥变量名。
func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}
