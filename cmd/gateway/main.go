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

	"github.com/redis/go-redis/v9"

	_ "zvv/agents/coding"
	_ "zvv/agents/explorer"
	"zvv/pkg/config"
	"zvv/pkg/gateway"
	"zvv/pkg/platform/obs"
	"zvv/pkg/queue"
	"zvv/pkg/session"
)

// main 是 API 网关进程入口：按顺序加载配置、初始化日志与可观测性（OTel/指标）、
// 连接并迁移 Postgres、检查 Redis、建立 Kafka 总线并确保主题存在，随后基于 gateway.New
// 启动 HTTP 服务；任一初始化步骤失败即退出，收到 SIGINT/SIGTERM 后优雅关闭（10s 超时）。
func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("load config failed", "err", err)
		os.Exit(1)
	}
	logger := obs.NewLogger("gateway", cfg.Env)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	providers, err := obs.Init(ctx, obs.Config{
		Enabled:        cfg.Observability.Enabled,
		ServiceName:    "zvv-gateway",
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
	logger.Info("postgres connected and migrated")

	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	if err := rdb.Ping(ctx).Err(); err != nil {
		logger.Error("ping redis failed", "addr", cfg.Redis.Addr, "err", err)
		os.Exit(1)
	}
	defer rdb.Close()
	logger.Info("redis connected", "addr", cfg.Redis.Addr)

	bus := queue.NewKafkaBus(cfg.Kafka.Brokers, logger)
	defer bus.Close()
	if err := bus.EnsureTopics(ctx, map[string]int{
		cfg.Kafka.TaskTopic:  12,
		cfg.Kafka.EventTopic: 6,
		cfg.Kafka.DLQTopic:   3,
	}); err != nil {
		logger.Error("ensure kafka topics failed", "brokers", cfg.Kafka.Brokers, "err", err)
		os.Exit(1)
	}
	logger.Info("kafka connected", "brokers", cfg.Kafka.Brokers)

	srv := gateway.New(cfg, store, rdb, bus, logger)
	// 租户配置来自数据库 tenants 表：启动时加载一次（失败则退出），随后定时刷新。
	if err := srv.ReloadTenants(ctx); err != nil {
		logger.Error("load tenants failed", "err", err)
		os.Exit(1)
	}
	go srv.StartTenantRefresher(ctx, gateway.TenantRefreshInterval)
	httpSrv := &http.Server{
		Addr:              cfg.Gateway.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("gateway listening", "addr", cfg.Gateway.Addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("gateway serve failed", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("gateway shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}
