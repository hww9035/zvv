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

	"zvv/pkg/config"
	"zvv/pkg/memory"
	"zvv/pkg/platform/obs"
	"zvv/pkg/retrieval"
	"zvv/pkg/session"
)

// main 是独立检索服务入口：加载配置并初始化日志/可观测性，连接 Postgres，
// 基于嵌入配置与检索参数构建 retrieval.Store，然后以 retrieval.NewHTTPHandler
// 在 cfg.Retrieval.Addr 启动 HTTP 服务；收到 SIGINT/SIGTERM 后优雅关闭（10s 超时）。
func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("load config failed", "err", err)
		os.Exit(1)
	}
	logger := obs.NewLogger("retrieval", cfg.Env)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	providers, err := obs.Init(ctx, obs.Config{
		Enabled:        cfg.Observability.Enabled,
		ServiceName:    "zvv-retrieval",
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

	pgStore, err := session.NewPostgresStore(ctx, cfg.Postgres.DSN, cfg.Postgres.MaxConns)
	if err != nil {
		logger.Error("init postgres failed", "err", err)
		os.Exit(1)
	}
	defer pgStore.Close()

	embedder := memory.NewEmbedder(memory.EmbedderConfig{
		Provider: cfg.Embedding.Provider,
		Model:    cfg.Embedding.Model,
		BaseURL:  cfg.Embedding.BaseURL,
		APIKey:   cfg.Embedding.APIKey,
		Dim:      cfg.Embedding.Dim,
	})
	store := retrieval.NewStore(pgStore.Pool(), embedder, retrieval.StoreOptions{
		DefaultTopK:  cfg.Retrieval.TopK,
		RerankWeight: cfg.Retrieval.RerankWeight,
		Logger:       logger,
	})

	httpSrv := &http.Server{
		Addr:              cfg.Retrieval.Addr,
		Handler:           retrieval.NewHTTPHandler(store, logger),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		logger.Info("retrieval service listening", "addr", cfg.Retrieval.Addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("retrieval serve failed", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("retrieval service shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}
