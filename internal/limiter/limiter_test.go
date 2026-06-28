package limiter

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// testClock 可控制的时间源，用于测试滑动窗口。
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// newTestLimiterWithClock 创建一个连接到 miniredis 且可控制时钟的限流器。
func newTestLimiterWithClock(t *testing.T) (*SlidingWindowLimiter, *miniredis.Miniredis, *testClock) {
	t.Helper()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		mr.Close()
		t.Fatalf("failed to ping miniredis: %v", err)
	}

	t.Cleanup(func() {
		rdb.Close()
		mr.Close()
	})

	clk := &testClock{t: time.Now()}

	l := &SlidingWindowLimiter{
		rdb:     rdb,
		script:  redis.NewScript(slidingWindowScript),
		rng:     newLockedRand(),
		nowFunc: clk.Now,
	}

	return l, mr, clk
}

// ──────────────────────────────────────────────
// 基础功能测试
// ──────────────────────────────────────────────

func TestAllow_SingleRequest_ShouldPass(t *testing.T) {
	l, _, clk := newTestLimiterWithClock(t)
	_ = clk

	allowed, err := l.Allow(context.Background(), "test:ip:1", 10, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !allowed {
		t.Fatal("expected first request to be allowed")
	}
}

func TestAllow_WithinLimit_AllPass(t *testing.T) {
	l, _, clk := newTestLimiterWithClock(t)
	_ = clk

	key := "test:ip:within-limit"
	limit := 5
	window := int64(60)

	for i := 0; i < limit; i++ {
		allowed, err := l.Allow(context.Background(), key, limit, window)
		if err != nil {
			t.Fatalf("request %d: unexpected error: %v", i, err)
		}
		if !allowed {
			t.Fatalf("request %d: expected allowed, got denied (within limit)", i)
		}
	}
}

func TestAllow_ExceedLimit_GetsDenied(t *testing.T) {
	l, _, clk := newTestLimiterWithClock(t)
	_ = clk

	key := "test:ip:exceed"
	limit := 3
	window := int64(60)

	for i := 0; i < limit; i++ {
		allowed, err := l.Allow(context.Background(), key, limit, window)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if !allowed {
			t.Fatalf("request %d: expected allowed", i)
		}
	}

	allowed, err := l.Allow(context.Background(), key, limit, window)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if allowed {
		t.Fatal("expected request to be denied after exceeding limit")
	}
}

func TestAllow_WindowSlides(t *testing.T) {
	l, mr, clk := newTestLimiterWithClock(t)
	key := "test:ip:slide"
	limit := 3
	window := int64(1)

	// 打满窗口
	for i := 0; i < limit; i++ {
		allowed, err := l.Allow(context.Background(), key, limit, window)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if !allowed {
			t.Fatalf("request %d: expected allowed", i)
		}
	}

	// 确认被拒绝
	allowed, err := l.Allow(context.Background(), key, limit, window)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if allowed {
		t.Fatal("expected denied")
	}

	// 同时推进 Go 侧虚拟时钟和 miniredis 内部时钟
	clk.Advance(1500 * time.Millisecond)
	mr.FastForward(1500 * time.Millisecond)

	// 窗口滑出，应重新放行
	allowed, err = l.Allow(context.Background(), key, limit, window)
	if err != nil {
		t.Fatalf("unexpected error after fast-forward: %v", err)
	}
	if !allowed {
		t.Fatal("expected allowed after window slides")
	}
}

// ──────────────────────────────────────────────
// 并发请求测试
// ──────────────────────────────────────────────

func TestAllow_ConcurrentWithinLimit_ExactCount(t *testing.T) {
	l, _, clk := newTestLimiterWithClock(t)
	_ = clk

	key := "test:ip:concurrent"
	limit := 100
	window := int64(60)
	concurrency := 50

	var wg sync.WaitGroup
	results := make(chan bool, concurrency*2)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2; j++ {
				allowed, err := l.Allow(context.Background(), key, limit, window)
				if err != nil {
					t.Errorf("concurrent request error: %v", err)
					results <- false
					return
				}
				results <- allowed
			}
		}()
	}

	wg.Wait()
	close(results)

	passed := 0
	denied := 0
	for r := range results {
		if r {
			passed++
		} else {
			denied++
		}
	}

	if passed != limit {
		t.Errorf("concurrent: expected %d allowed, got %d allowed / %d denied",
			limit, passed, denied)
	}
	if denied > 0 {
		t.Errorf("concurrent: expected 0 denied, got %d denied", denied)
	}
}

func TestAllow_ConcurrentExceedsLimit_AccurateDeny(t *testing.T) {
	l, _, clk := newTestLimiterWithClock(t)
	_ = clk

	key := "test:ip:concurrent-exceed"
	limit := 50
	window := int64(60)
	concurrency := 100

	var wg sync.WaitGroup
	results := make(chan bool, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			allowed, err := l.Allow(context.Background(), key, limit, window)
			if err != nil {
				t.Errorf("concurrent request error: %v", err)
				results <- false
				return
			}
			results <- allowed
		}()
	}

	wg.Wait()
	close(results)

	passed := 0
	denied := 0
	for r := range results {
		if r {
			passed++
		} else {
			denied++
		}
	}

	if passed != limit {
		t.Errorf("concurrent exceed: expected exactly %d allowed, got %d allowed / %d denied",
			limit, passed, denied)
	}
}

// ──────────────────────────────────────────────
// 多 Key 隔离测试
// ──────────────────────────────────────────────

func TestAllow_DifferentKeys_Independent(t *testing.T) {
	l, _, clk := newTestLimiterWithClock(t)
	_ = clk

	limit := 5
	window := int64(60)

	for i := 0; i < limit; i++ {
		allowed, err := l.Allow(context.Background(), "ip:A", limit, window)
		if err != nil {
			t.Fatalf("ip:A request %d: %v", i, err)
		}
		if !allowed {
			t.Fatalf("ip:A request %d: expected allowed", i)
		}
	}

	allowed, err := l.Allow(context.Background(), "ip:A", limit, window)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if allowed {
		t.Fatal("ip:A: expected denied after limit")
	}

	allowed, err = l.Allow(context.Background(), "ip:B", limit, window)
	if err != nil {
		t.Fatalf("ip:B: unexpected error: %v", err)
	}
	if !allowed {
		t.Fatal("ip:B: expected allowed (independent key)")
	}
}

// ──────────────────────────────────────────────
// 并发 + 滑动窗口 组合压力测试
// ──────────────────────────────────────────────

func TestAllow_HighConcurrencySlidingWindow(t *testing.T) {
	l, mr, clk := newTestLimiterWithClock(t)
	key := "test:ip:stress"
	limit := 30
	window := int64(2)
	concurrency := 80

	// 第 1 轮：并发冲击
	passed, denied := runConcurrentRound(t, l, key, limit, window, concurrency)
	if passed != limit {
		t.Errorf("round 1: expected %d allowed, got %d", limit, passed)
	}
	_ = denied

	// 第 1 轮结束后应被限流
	allowed, err := l.Allow(context.Background(), key, limit, window)
	if err != nil {
		t.Fatalf("post-round-1 error: %v", err)
	}
	if allowed {
		t.Fatal("round 1: expected denied after concurrent burst")
	}

	// 同时推进 Go 侧虚拟时钟和 miniredis
	clk.Advance(2500 * time.Millisecond)
	mr.FastForward(2500 * time.Millisecond)

	// 第 2 轮：窗口滑出后应重新放行
	allowed, err = l.Allow(context.Background(), key, limit, window)
	if err != nil {
		t.Fatalf("post-fast-forward error: %v", err)
	}
	if !allowed {
		t.Fatal("round 2: expected allowed after window slides")
	}
}

// ──────────────────────────────────────────────
// 边界条件测试
// ──────────────────────────────────────────────

func TestAllow_ZeroLimit_AllDenied(t *testing.T) {
	l, _, clk := newTestLimiterWithClock(t)
	_ = clk

	allowed, err := l.Allow(context.Background(), "test:ip:zero", 0, 60)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if allowed {
		t.Fatal("expected denied when limit is 0")
	}
}

func TestAllow_ContextCancelled(t *testing.T) {
	l, _, clk := newTestLimiterWithClock(t)
	_ = clk

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := l.Allow(ctx, "test:ip:cancelled", 10, 60)
	if err == nil {
		t.Fatal("expected error for cancelled context")
	}
}

// ──────────────────────────────────────────────
// Benchmark
// ──────────────────────────────────────────────

func BenchmarkAllow(b *testing.B) {
	mr, err := miniredis.Run()
	if err != nil {
		b.Fatalf("miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	l := New(rdb)
	ctx := context.Background()
	key := "bench:ip"
	limit := 100000
	window := int64(60)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		uk := fmt.Sprintf("%s:%d", key, i)
		_, _ = l.Allow(ctx, uk, limit, window)
	}
}

// ──────────────────────────────────────────────
// 辅助函数
// ──────────────────────────────────────────────

func runConcurrentRound(t *testing.T, l *SlidingWindowLimiter, key string,
	limit int, window int64, concurrency int,
) (passed, denied int) {
	t.Helper()

	var wg sync.WaitGroup
	results := make(chan bool, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			allowed, err := l.Allow(context.Background(), key, limit, window)
			if err != nil {
				results <- false
				return
			}
			results <- allowed
		}()
	}

	wg.Wait()
	close(results)

	for r := range results {
		if r {
			passed++
		} else {
			denied++
		}
	}

	return
}

// newLockedRand 创建一个带锁保护的 rand.Rand（避免 race）。
// 该方法的值已通过 testClock 结构返回给测试代码，
// 这里提供一个共享实现以保持原 New() 生产路径的简洁性。
func newLockedRand() *rand.Rand {
	// 对 lockedRand 的并发保护由 SlidingWindowLimiter.mu 负责。
	// 此函数仅用于测试辅助函数，非并发安全。
	return rand.New(rand.NewSource(time.Now().UnixNano()))
}
