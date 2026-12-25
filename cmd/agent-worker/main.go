package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	_ "zvv/agents/coding"
	_ "zvv/agents/explorer"
	"zvv/pkg/agent"
	"zvv/pkg/agenttools"
	"zvv/pkg/config"
	"zvv/pkg/llm"
	"zvv/pkg/memory"
	"zvv/pkg/platform/obs"
	"zvv/pkg/queue"
	"zvv/pkg/retrieval"
	"zvv/pkg/runtime"
	"zvv/pkg/sandbox"
	"zvv/pkg/session"
	"zvv/pkg/toolcall"
)

// main 是 Agent 工作进程入口：依次加载配置与观测组件，连接 Postgres/Redis/Kafka
// 并确保主题存在，初始化 LLM 网关、工具管理注册表（审计+审批策略）、记忆与检索工具、
// 可选 MCP 服务、Docker 沙箱（启动时健康检查并清理过期容器），然后组装 runtime 并启动
// 任务消费循环；同时暴露 /healthz 健康检查端口。收到 SIGINT/SIGTERM 后优雅退出。
func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("load config failed", "err", err)
		os.Exit(1)
	}
	logger := obs.NewLogger("agent-worker", cfg.Env)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	providers, err := obs.Init(ctx, obs.Config{
		Enabled:        cfg.Observability.Enabled,
		ServiceName:    "zvv-agent-worker",
		ServiceVersion: cfg.Observability.ServiceVersion,
		Env:            cfg.Env,
		OTLPEndpoint:   cfg.Observability.OTLPEndpoint,
		SampleRatio:    cfg.Observability.SampleRatio,
	})
	if err != nil {
		logger.Error("init observability failed", "err", err)
		os.Exit(1)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = providers.Shutdown(sctx)
	}()

	store, err := session.NewPostgresStore(ctx, cfg.Postgres.DSN, cfg.Postgres.MaxConns)
	if err != nil {
		logger.Error("init postgres failed", "err", err)
		os.Exit(1)
	}
	defer store.Close()

	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	if err := rdb.Ping(ctx).Err(); err != nil {
		logger.Error("ping redis failed", "err", err)
		os.Exit(1)
	}
	defer rdb.Close()

	bus := queue.NewKafkaBus(cfg.Kafka.Brokers, logger)
	defer bus.Close()
	if err := bus.EnsureTopics(ctx, map[string]int{
		cfg.Kafka.TaskTopic:  12,
		cfg.Kafka.EventTopic: 6,
		cfg.Kafka.DLQTopic:   3,
	}); err != nil {
		logger.Error("ensure kafka topics failed", "err", err)
		os.Exit(1)
	}

	llmGateway, err := llm.NewGateway(cfg.LLM.ToLLM(), logger)
	if err != nil {
		logger.Error("init llm gateway failed", "err", err)
		os.Exit(1)
	}
	logger.Info("llm gateway ready", "default_model", llmGateway.DefaultModel(), "models", llmGateway.Models())

	// 工具管理器：按配置自动审批、写入审计日志
	registry := toolcall.NewManager(toolcall.ManagerOptions{
		Approver: toolcall.PolicyApprover{AllowConfirm: cfg.Worker.AutoApprove},
		Audit:    runtime.NewAuditAdapter(store),
		Logger:   logger,
	})

	embedder := memory.NewEmbedder(memory.EmbedderConfig{
		Provider: cfg.Embedding.Provider,
		Model:    cfg.Embedding.Model,
		BaseURL:  cfg.Embedding.BaseURL,
		APIKey:   cfg.Embedding.APIKey,
		Dim:      cfg.Embedding.Dim,
	})
	memStore := memory.NewPostgresStore(store.Pool(), embedder)
	if err := agenttools.RegisterMemoryTools(ctx, registry); err != nil {
		logger.Error("register memory tools failed", "err", err)
		os.Exit(1)
	}

	// 仅当配置了检索服务地址时才启用检索工具与客户端
	var retrievalClient retrieval.Client
	if cfg.Retrieval.ServiceURL != "" {
		retrievalClient = retrieval.NewHTTPClient(cfg.Retrieval.ServiceURL)
		if err := agenttools.RegisterRetrievalTools(ctx, registry); err != nil {
			logger.Error("register retrieval tools failed", "err", err)
			os.Exit(1)
		}
		logger.Info("retrieval tools enabled", "service_url", cfg.Retrieval.ServiceURL)
	}

	// MCP 服务配置来自数据库 mcp_servers 表：启动时加载一次，随后每 30s 轮询并热更新
	// （新增/修改/删除/禁用服务自动生效，无需重启 worker）；单个服务失败仅记录错误并在下一次轮询重试。
	loadMCPSpecs := func(ctx context.Context) ([]agenttools.MCPServerSpec, error) {
		servers, err := store.ListMCPServers(ctx)
		if err != nil {
			return nil, err
		}
		specs := make([]agenttools.MCPServerSpec, 0, len(servers))
		for _, s := range servers {
			if !s.Enabled {
				continue
			}
			specs = append(specs, agenttools.MCPServerSpec{
				Name:         s.Name,
				Prefix:       s.Prefix,
				Transport:    s.Transport,
				Command:      s.Command,
				Args:         s.Args,
				Env:          s.Env,
				URL:          s.URL,
				AllowedTools: s.AllowedTools,
			})
		}
		return specs, nil
	}
	mcpReloader := agenttools.NewMCPReloader(registry, logger)
	{
		loadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		specs, err := loadMCPSpecs(loadCtx)
		if err != nil {
			cancel()
			logger.Error("load mcp servers failed", "err", err)
			os.Exit(1)
		}
		for _, err := range mcpReloader.Apply(loadCtx, specs) {
			logger.Error("mcp server setup failed", "err", err)
		}
		cancel()
	}
	defer mcpReloader.Close()
	go mcpReloader.StartRefresher(ctx, agenttools.DefaultMCPRefreshInterval, loadMCPSpecs)

	sbx := sandbox.NewDockerSandbox(sandbox.DockerConfig{
		Image:           cfg.Sandbox.Image,
		WorkRoot:        cfg.Sandbox.WorkRoot,
		DefaultTimeout:  cfg.Sandbox.DefaultTimeout.Std(),
		MemoryMB:        cfg.Sandbox.MemoryMB,
		CPUCores:        cfg.Sandbox.CPUCores,
		PidsLimit:       cfg.Sandbox.PidsLimit,
		NetworkDisabled: cfg.Sandbox.NetworkDisabled,
		Logger:          logger,
	})
	// 启动时检查 Docker 沙箱可用性，并清理超过 1 小时的残留容器
	if err := sbx.Health(ctx); err != nil {
		logger.Warn("sandbox health check failed", "err", err)
	} else if n, err := sbx.CleanupStale(ctx, time.Hour); err == nil && n > 0 {
		logger.Info("cleaned stale sandbox containers", "count", n)
	}

	// workerID 由主机名加随机后缀组成，用于租约与心跳标识
	host, _ := os.Hostname()
	workerID := host + "-" + uuid.NewString()[:8]

	rt := runtime.New(runtime.Config{
		WorkerID:          workerID,
		Concurrency:       cfg.Worker.Concurrency,
		LeaseTTL:          cfg.Worker.LeaseTTL.Std(),
		HeartbeatInterval: cfg.Worker.HeartbeatInterval.Std(),
		RunTimeout:        cfg.Worker.RunTimeout.Std(),
		DefaultBudget: agent.Budget{
			MaxSteps:        cfg.Worker.MaxSteps,
			MaxInputTokens:  cfg.Worker.MaxInputTokens,
			MaxOutputTokens: cfg.Worker.MaxOutputTokens,
			MaxCostUSD:      cfg.Worker.MaxCostUSD,
		},
		TaskTopic:       cfg.Kafka.TaskTopic,
		EventTopic:      cfg.Kafka.EventTopic,
		DLQTopic:        cfg.Kafka.DLQTopic,
		WorkerGroup:     cfg.Kafka.WorkerGroup,
		MaxTaskAttempts: 8,
	}, runtime.Deps{
		Store:     store,
		Redis:     rdb,
		Bus:       bus,
		LLM:       llmGateway,
		Tools:     registry,
		Sandbox:   sbx,
		Memory:    memStore,
		Retrieval: retrievalClient,
	}, logger)

	logger.Info("agent worker started", "worker_id", workerID, "registered_agents", agent.Registered())

	// worker 健康检查端口（cfg.Worker.HealthAddr，默认 :8087）：GET /healthz 仅表示进程存活
	// 并返回 worker_id，供 k8s liveness/readiness 探针使用；不探测 Postgres/Kafka 等下游依赖。
	healthMux := http.NewServeMux()
	healthMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","worker_id":"` + workerID + `"}`))
	})
	healthSrv := &http.Server{Addr: cfg.Worker.HealthAddr, Handler: healthMux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := healthSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Warn("worker health server failed", "err", err)
		}
	}()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = healthSrv.Shutdown(sctx)
	}()

	if err := rt.Start(ctx); err != nil {
		logger.Error("worker stopped with error", "err", err)
	}
	logger.Info("agent worker exited")
}
