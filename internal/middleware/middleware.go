package middleware

import (
	"context"
	"net/http"
	"time"

	"go-sentinel/internal/config"
	"go-sentinel/internal/limiter"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const rateLimitKeyPrefix = "sentinel:ratelimit"

// SentinelMiddleware 哨兵中间件管理器
type SentinelMiddleware struct {
	rdb *redis.Client
	lmt *limiter.SlidingWindowLimiter
	cfg config.RateLimitConfig
}

// NewSentinelMiddleware 创建中间件实例
func NewSentinelMiddleware(rdb *redis.Client, lmt *limiter.SlidingWindowLimiter, cfg config.RateLimitConfig) *SentinelMiddleware {
	return &SentinelMiddleware{rdb: rdb, lmt: lmt, cfg: cfg}
}

// Guard 是拦截所有请求的核心中间件。
//
// 处理流程：
//  1. 检查 IP 是否在黑名单 → 403 Forbidden
//  2. 滑动窗口限流检查   → 429 Too Many Requests
//  3. 放行正常流量
func (m *SentinelMiddleware) Guard(blacklistKey string) gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := c.ClientIP()
		ctx, cancel := context.WithTimeout(c.Request.Context(), 50*time.Millisecond)
		defer cancel()

		// ---- 1. 黑名单检查 ----
		isBlacklisted, err := m.rdb.SIsMember(ctx, blacklistKey, ip).Result()
		if err != nil {
			// Redis 不可用时降级放行，避免误伤
			c.Next()
			return
		}
		if isBlacklisted {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"code":    403,
				"message": "access denied",
			})
			return
		}

		// ---- 2. 滑动窗口限流 ----
		key := rateLimitKeyPrefix + ":" + ip
		allowed, err := m.lmt.Allow(ctx, key, m.cfg.Limit, m.cfg.WindowSec)
		if err != nil {
			// Redis 不可用时降级放行
			c.Next()
			return
		}
		if !allowed {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"code":    429,
				"message": "too many requests",
			})
			return
		}

		// ---- 3. 正常放行 ----
		c.Next()
	}
}
