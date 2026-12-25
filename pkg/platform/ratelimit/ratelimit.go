package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/time/rate"
)

// Limiter 提供全局令牌桶限流（进程内）与租户每分钟请求配额（Redis 固定窗口）。
type Limiter struct {
	rdb    *redis.Client // Redis 客户端，用于租户 RPM 计数，可为 nil
	global *rate.Limiter // 全局限流器，rps<=0 时为 nil 表示不限制
}

// New 创建限流器：rps>0 时启用全局令牌桶，burst<=0 时默认取 max(1, int(rps))；
// rps<=0 表示全局不限流。
func New(rdb *redis.Client, rps float64, burst int) *Limiter {
	l := &Limiter{rdb: rdb}
	if rps > 0 {
		if burst <= 0 {
			burst = int(rps)
			if burst < 1 {
				burst = 1
			}
		}
		l.global = rate.NewLimiter(rate.Limit(rps), burst)
	}
	return l
}

// AllowGlobal 判断全局令牌桶是否允许本次请求；未启用限流时恒返回 true。
func (l *Limiter) AllowGlobal() bool {
	if l == nil || l.global == nil {
		return true
	}
	return l.global.Allow()
}

// AllowTenantRPM enforces a per-minute request quota per tenant using a Redis fixed window.
// A rpm <= 0 means unlimited.
func (l *Limiter) AllowTenantRPM(ctx context.Context, tenantID string, rpm int) (bool, time.Duration, error) {
	if l == nil || l.rdb == nil || rpm <= 0 || tenantID == "" {
		return true, 0, nil
	}
	now := time.Now()
	window := now.Unix() / 60
	key := fmt.Sprintf("zvv:rl:%s:%d", tenantID, window)

	pipe := l.rdb.Pipeline()
	incr := pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, 2*time.Minute)
	if _, err := pipe.Exec(ctx); err != nil {
		return true, 0, err
	}
	count := incr.Val()
	if count > int64(rpm) {
		nextWindow := time.Unix((window+1)*60, 0)
		return false, time.Until(nextWindow), nil
	}
	return true, 0, nil
}
