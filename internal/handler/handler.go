package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// Handler 聚合所有 HTTP 处理器所需的依赖。
type Handler struct {
	rdb          *redis.Client
	blacklistKey string
}

// New 创建 Handler 实例。
func New(rdb *redis.Client, blacklistKey string) *Handler {
	return &Handler{rdb: rdb, blacklistKey: blacklistKey}
}

// Register 注册全部路由。
//
// middlewares 参数用于为 /api/v1 路由组注入中间件（如黑名单检查 + 限流）。
// /health 路由不受这些中间件影响。
func (h *Handler) Register(r *gin.Engine, middlewares ...gin.HandlerFunc) {
	// ---- 健康检查（不受限流保护）----
	r.GET("/health", h.Health)

	// ---- 业务接口（受 middlewares 保护）----
	api := r.Group("/api/v1", middlewares...)
	{
		api.GET("/ping", h.Ping)                   // 受限流保护的探活接口
		api.POST("/admin/block", h.AdminBlock)     // 将 IP 加入黑名单
		api.DELETE("/admin/block", h.AdminUnblock) // 将 IP 移出黑名单
	}
}

// Health 健康检查接口（不受限流保护）。
func (h *Handler) Health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status": "ok",
	})
}

// Ping 探活接口，受全局限流中间件保护。
func (h *Handler) Ping(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"message": "pong",
		"client":  c.ClientIP(),
	})
}

// AdminBlock 手动将指定 IP 加入黑名单。
//
// 请求格式：POST /api/v1/admin/block?ip=192.168.1.100
func (h *Handler) AdminBlock(c *gin.Context) {
	ip := c.Query("ip")
	if ip == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"code":    400,
			"message": "missing 'ip' query parameter",
		})
		return
	}

	added, err := h.rdb.SAdd(c.Request.Context(), h.blacklistKey, ip).Result()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"code":    500,
			"message": "failed to add ip to blacklist",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"code":    200,
		"message": "ip added to blacklist",
		"ip":      ip,
		"added":   added > 0,
	})
}

// AdminUnblock 将指定 IP 移出黑名单。
//
// 请求格式：DELETE /api/v1/admin/block?ip=192.168.1.100
func (h *Handler) AdminUnblock(c *gin.Context) {
	ip := c.Query("ip")
	if ip == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"code":    400,
			"message": "missing 'ip' query parameter",
		})
		return
	}

	removed, err := h.rdb.SRem(c.Request.Context(), h.blacklistKey, ip).Result()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"code":    500,
			"message": "failed to remove ip from blacklist",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"code":    200,
		"message": "ip removed from blacklist",
		"ip":      ip,
		"removed": removed > 0,
	})
}
