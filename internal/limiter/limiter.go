package limiter

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// slidingWindowScript 基于有序集合实现滑动窗口限流的 Lua 脚本。
//
// 算法步骤：
//  1. 移除窗口外的过期记录
//  2. 统计窗口内剩余请求数
//  3. 未达阈值则添加记录并放行，否则拒绝
//
// KEYS[1] - 限流 key（如 "sentinel:ratelimit:192.168.1.1"）
// ARGV[1] - 当前时间戳（微秒），作为 score
// ARGV[2] - 窗口大小（秒）
// ARGV[3] - 窗口内允许的最大请求数
// ARGV[4] - 唯一成员标识（微秒时间戳 + 随机后缀，防止并发冲突）
const slidingWindowScript = `
local now       = tonumber(ARGV[1])
local window_us = tonumber(ARGV[2]) * 1000000
local limit     = tonumber(ARGV[3])
local member    = ARGV[4]

-- 1. 移除窗口外的老旧记录
redis.call("ZREMRANGEBYSCORE", KEYS[1], 0, now - window_us)

-- 2. 统计当前窗口内的请求数
local count = redis.call("ZCARD", KEYS[1])

-- 3. 判断是否放行
if count < limit then
    redis.call("ZADD", KEYS[1], now, member)
    -- 设置过期时间 = 窗口 + 1 秒缓冲，避免长期占用内存
    redis.call("EXPIRE", KEYS[1], ARGV[2] + 1)
    return 1
else
    return 0
end
`

// Limiter 限流器接口
type Limiter interface {
	// Allow 判断给定 key 是否允许通过。
	// limit: 窗口内允许的最大请求数
	// windowSec: 窗口大小（秒）
	// 返回 true 表示放行，false 表示被限流。
	Allow(ctx context.Context, key string, limit int, windowSec int64) (bool, error)
}

// SlidingWindowLimiter 基于 Redis 有序集合 + Lua 脚本的滑动窗口限流实现。
//
// 特点：
//   - Lua 脚本保证原子性，无竞态问题
//   - 有序集合按时间戳排序，精确控制窗口边界
//   - 自动清理过期数据，避免内存泄漏
type SlidingWindowLimiter struct {
	rdb     *redis.Client
	script  *redis.Script
	mu      sync.Mutex
	rng     *rand.Rand
	nowFunc func() time.Time // 可注入的时间函数，生产环境默认 time.Now
}

// New 创建一个新的滑动窗口限流器实例
func New(rdb *redis.Client) *SlidingWindowLimiter {
	return &SlidingWindowLimiter{
		rdb:     rdb,
		script:  redis.NewScript(slidingWindowScript),
		rng:     rand.New(rand.NewSource(time.Now().UnixNano())),
		nowFunc: time.Now,
	}
}

// Allow 使用 Lua 脚本原子性地执行滑动窗口限流判断。
//
// key 建议格式："sentinel:ratelimit:<client_ip>"
func (l *SlidingWindowLimiter) Allow(ctx context.Context, key string, limit int, windowSec int64) (bool, error) {
	now := l.nowFunc()

	// 构造唯一成员：微秒时间戳 + 随机数，避免同一微秒内多个请求的 member 冲突
	l.mu.Lock()
	member := fmt.Sprintf("%d:%d", now.UnixMicro(), l.rng.Int63())
	l.mu.Unlock()

	result, err := l.script.Run(
		ctx,
		l.rdb,
		[]string{key},
		now.UnixMicro(), // ARGV[1]
		windowSec,       // ARGV[2]
		limit,           // ARGV[3]
		member,          // ARGV[4]
	).Int()

	if err != nil {
		return false, fmt.Errorf("sliding window eval: %w", err)
	}

	return result == 1, nil
}
