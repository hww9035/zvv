package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"

	"zvv/pkg/config"
	"zvv/pkg/platform/ratelimit"
	"zvv/pkg/queue"
	"zvv/pkg/session"
)

// TenantRefreshInterval 是网关从数据库 tenants 表刷新租户配置的默认周期。
const TenantRefreshInterval = 30 * time.Second

// Server 是网关 HTTP 服务，封装会话存储、Redis、任务队列生产者、限流器及路由。
type Server struct {
	cfg       *config.Config            // 全局配置
	store     session.Store             // 会话/事件持久化存储（Postgres）
	rdb       *redis.Client             // Redis 客户端，用于限流、取消信号与事件 pub/sub，可为 nil
	provider  queue.Producer            // 任务队列生产者，未配置总线时为 nil
	limiter   *ratelimit.Limiter        // 全局限流与租户 RPM 限流器
	logger    *slog.Logger              // 结构化日志记录器
	router    *gin.Engine               // gin 路由引擎
	tenantsMu sync.RWMutex              // 保护 tenants 映射的读写锁
	tenants   map[string]session.Tenant // API Key 到租户配置的映射（来自数据库 tenants 表）
}

// New 创建网关服务器，初始化限流器与空租户映射并构建路由。
// 租户配置来自数据库 tenants 表，需在启动后调用 ReloadTenants（并由 StartTenantRefresher 周期刷新）。
// bus 为 nil 时任务队列不可用；logger 为 nil 时回退到 slog.Default。
func New(cfg *config.Config, store session.Store, rdb *redis.Client, bus queue.Bus, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	gin.SetMode(gin.ReleaseMode)
	s := &Server{
		cfg:     cfg,
		store:   store,
		rdb:     rdb,
		limiter: ratelimit.New(rdb, cfg.Gateway.RateLimit.RPS, cfg.Gateway.RateLimit.Burst),
		logger:  logger,
		tenants: map[string]session.Tenant{},
	}
	if bus != nil {
		s.provider = bus.Producer()
	}
	s.router = s.buildRouter()
	return s
}

// Handler 返回底层 gin 引擎作为标准 http.Handler，供 http.Server 挂载。
func (s *Server) Handler() http.Handler { return s.router }

// ReloadTenants 从数据库 tenants 表加载全部启用的租户，按 API Key 重建内存映射；
// 空 API Key 或 enabled=false 的记录会被忽略，加载失败时保留原有映射并返回错误。
func (s *Server) ReloadTenants(ctx context.Context) error {
	tenants, err := s.store.ListTenants(ctx)
	if err != nil {
		return err
	}
	next := make(map[string]session.Tenant, len(tenants))
	for _, t := range tenants {
		if t.APIKey == "" || !t.Enabled {
			continue
		}
		next[t.APIKey] = *t
	}
	s.tenantsMu.Lock()
	s.tenants = next
	s.tenantsMu.Unlock()
	s.logger.Info("tenants reloaded", "count", len(next))
	return nil
}

// StartTenantRefresher 每隔 interval 从数据库刷新一次租户配置，直到 ctx 取消；
// 单次刷新失败只记录告警并沿用旧配置。interval <= 0 时使用 TenantRefreshInterval。
func (s *Server) StartTenantRefresher(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = TenantRefreshInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if err := s.ReloadTenants(rctx); err != nil {
				s.logger.Warn("reload tenants failed", "err", err)
			}
			cancel()
		}
	}
}

// buildRouter 组装路由：全局启用 panic 恢复、OTel 追踪与请求 ID 中间件，
// /healthz 无需鉴权，/api/v1 下接口需经鉴权与限流中间件（详见 docs/http-api.md）。
func (s *Server) buildRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(otelgin.Middleware(s.cfg.Observability.ServiceName))
	r.Use(s.requestIDMiddleware())

	// 健康检查（免鉴权）：探测 Postgres 与 Redis，任一异常返回 503 degraded。
	r.GET("/healthz", s.handleHealth)

	// /api/v1 下全部接口需先通过 API Key 鉴权（映射到租户）与全局限流/租户 RPM 限流。
	api := r.Group("/api/v1")
	api.Use(s.authMiddleware(), s.rateLimitMiddleware())
	{
		// 列出已注册 Agent 名称（供客户端创建会话时选择 agent）。
		api.GET("/agents", s.handleListAgents)
		// 会话管理：创建会话、按租户列出会话、查看单个会话及其 runs。
		api.POST("/sessions", s.handleCreateSession)
		api.GET("/sessions", s.handleListSessions)
		api.GET("/sessions/:id", s.handleGetSession)
		// 分页拉取会话事件（after_seq/limit），为 SSE 之外的轮询/补偿入口。
		api.GET("/sessions/:id/events", s.handleListEvents)
		// 提交用户消息：创建 run、落库并广播 run.queued 事件后投递 Kafka 任务，返回 202 + run_id。
		api.POST("/sessions/:id/messages", s.handleCreateMessage)

		// 查询单个 run 的状态、输出与用量。
		api.GET("/runs/:id", s.handleGetRun)
		// SSE 订阅 run 事件流：先回放 DB 再接收 Redis 实时事件，支持 after_seq/Last-Event-ID 续传。
		api.GET("/runs/:id/stream", s.handleStreamRun)
		// 请求取消运行中的 run：写 Redis 取消信号，由 worker 异步取消并落终态。
		api.POST("/runs/:id/cancel", s.handleCancelRun)
	}
	return r
}
