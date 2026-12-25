package gateway

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"zvv/pkg/session"
)

// 用于在 gin.Context 中传递请求上下文的键名常量。
const (
	// ctxTenantKey 是 gin.Context 中保存已认证租户配置的键。
	ctxTenantKey = "tenant"
	// ctxRequestIDKey 是 gin.Context 中保存请求 ID 的键。
	ctxRequestIDKey = "request_id"
)

// requestIDMiddleware 为每个请求注入请求 ID：优先沿用请求头 X-Request-ID，
// 否则生成 UUID，并将结果写入上下文与响应头。
func (s *Server) requestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		rid := c.GetHeader("X-Request-ID")
		if rid == "" {
			rid = uuid.NewString()
		}
		c.Set(ctxRequestIDKey, rid)
		c.Header("X-Request-ID", rid)
		c.Next()
	}
}

// authMiddleware 从 Authorization: Bearer 或 X-API-Key 头提取 API Key，
// 与内存中的租户映射（来自数据库 tenants 表，由 ReloadTenants 刷新）比对；
// 校验通过后把对应租户配置写入上下文；缺少或无效密钥时返回 401 并中止请求。
func (s *Server) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		key := ""
		if h := c.GetHeader("Authorization"); strings.HasPrefix(h, "Bearer ") {
			key = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		}
		if key == "" {
			key = c.GetHeader("X-API-Key")
		}
		if key == "" {
			abortError(c, http.StatusUnauthorized, "unauthorized", "missing api key")
			return
		}
		s.tenantsMu.RLock()
		tenant, ok := s.tenants[key]
		s.tenantsMu.RUnlock()
		if !ok {
			abortError(c, http.StatusUnauthorized, "unauthorized", "invalid api key")
			return
		}
		c.Set(ctxTenantKey, tenant)
		c.Next()
	}
}

// rateLimitMiddleware 依次检查全局限流与租户每分钟请求配额（Redis 固定窗口）。
// 超限时返回 429，租户超限附带 Retry-After；Redis 出错时降级放行（fail-open）。
func (s *Server) rateLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !s.limiter.AllowGlobal() {
			abortError(c, http.StatusTooManyRequests, "rate_limited", "global rate limit exceeded")
			return
		}
		tenant := tenantFrom(c)
		allowed, retryAfter, err := s.limiter.AllowTenantRPM(c.Request.Context(), tenant.ID, tenant.RPM)
		if err != nil {
			s.logger.Warn("rate limit backend error, failing open", "err", err)
		}
		if !allowed {
			c.Header("Retry-After", fmt.Sprintf("%d", int(retryAfter.Seconds())+1))
			abortError(c, http.StatusTooManyRequests, "rate_limited", "tenant quota exceeded")
			return
		}
		c.Next()
	}
}

// tenantFrom 从 gin.Context 取出已认证的租户配置，不存在时返回零值配置。
func tenantFrom(c *gin.Context) session.Tenant {
	if v, ok := c.Get(ctxTenantKey); ok {
		if t, ok := v.(session.Tenant); ok {
			return t
		}
	}
	return session.Tenant{}
}

// abortError 以统一错误结构写入响应并中止后续处理链。
func abortError(c *gin.Context, status int, code, msg string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": code, "message": msg}})
}

// writeError 以统一错误结构 {"error":{"code","message"}} 写入响应，不中止处理链。
func writeError(c *gin.Context, status int, code, msg string) {
	c.JSON(status, gin.H{"error": gin.H{"code": code, "message": msg}})
}
