package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go-sentinel/internal/config"
	"go-sentinel/internal/handler"
	"go-sentinel/internal/limiter"
	"go-sentinel/internal/middleware"
	"go-sentinel/internal/redis"

	"github.com/gin-gonic/gin"
)

func main() {
	log.Println("go-sentinel: loading configuration...")
	cfg := config.Load()

	// ──────────────────────────────────────────────
	// 1. 初始化 Redis 连接
	// ──────────────────────────────────────────────
	log.Printf("go-sentinel: connecting to redis at %s...", cfg.Redis.Addr)
	rdb, err := redis.NewClient(cfg.Redis)
	if err != nil {
		log.Fatalf("go-sentinel: redis connection failed: %v", err)
	}
	log.Println("go-sentinel: redis connected")

	// ──────────────────────────────────────────────
	// 2. 初始化核心组件
	// ──────────────────────────────────────────────
	lmt := limiter.New(rdb)
	guard := middleware.NewSentinelMiddleware(rdb, lmt, cfg.RateLimit)
	h := handler.New(rdb, cfg.Redis.BlacklistKey)

	// ──────────────────────────────────────────────
	// 3. 构建 Gin 引擎 & 挂载中间件
	//
	// 设计说明：
	//   - Logger 和 Recovery 是全局中间件，作用于所有路由。
	//   - Guard（黑名单 + 限流）只作用于 /api/v1 路由组，
	//     因此 /health 不会触发黑名单检查与限流。
	//   - 这样做的好处：健康检查始终可达，不受 Guard 内部
	//     Redis 故障降级策略的影响，适合 k8s/负载均衡探活。
	// ──────────────────────────────────────────────
	gin.SetMode(cfg.Server.Mode)
	router := gin.New()
	router.Use(gin.Logger(), gin.Recovery())

	// 注册路由：/health 不受保护，/api/v1/* 走 Guard 中间件
	h.Register(router, guard.Guard(cfg.Redis.BlacklistKey))

	log.Printf("go-sentinel: rate limit = %d req/%ds window", cfg.RateLimit.Limit, cfg.RateLimit.WindowSec)
	log.Printf("go-sentinel: blacklist key = %s", cfg.Redis.BlacklistKey)

	// ──────────────────────────────────────────────
	// 4. 创建 HTTP Server
	// ──────────────────────────────────────────────
	srv := &http.Server{
		Addr:         cfg.Server.Addr,
		Handler:      router,
		ReadTimeout:  100 * time.Second,
		WriteTimeout: 100 * time.Second,
		IdleTimeout:  600 * time.Second,
	}

	// ──────────────────────────────────────────────
	// 5. 启动服务（goroutine）
	// ──────────────────────────────────────────────
	go func() {
		log.Printf("go-sentinel: server listening on %s", cfg.Server.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("go-sentinel: listen error: %v", err)
		}
	}()

	// ──────────────────────────────────────────────
	// 6. 等待退出信号（SIGINT / SIGTERM），优雅关闭
	// ──────────────────────────────────────────────
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	sig := <-quit
	log.Printf("go-sentinel: received signal %v, initiating graceful shutdown...", sig)

	// 6a. 先关闭 HTTP Server（停止接收新请求，等待进行中请求完成）
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("go-sentinel: http server shutdown error: %v", err)
	} else {
		log.Println("go-sentinel: http server gracefully stopped")
	}

	// 6b. 再关闭 Redis 连接（确保所有进行中的请求已完成）
	if err := rdb.Close(); err != nil {
		log.Printf("go-sentinel: redis close error: %v", err)
	} else {
		log.Println("go-sentinel: redis connection closed")
	}

	log.Println("go-sentinel: exited")
}
