# go-sentinel 开发者文档

> 一个基于 Go (Gin) + Redis 的滑动窗口限流网关服务，面向 Java (Spring Boot) 转型开发者。

---

## 目录

1. [快速开始](#快速开始)
2. [路由与 URL 配置指南](#路由与-url-配置指南)
3. [核心架构与编写逻辑](#核心架构与编写逻辑)
4. [项目配置项详解](#项目配置项详解)
5. [调试与验证](#调试与验证)
6. [项目结构速查](#项目结构速查)

---

## 快速开始

```bash
# 1. 确保本地已安装 Go 1.25+ 和 Redis 7+

# 2. 启动 Redis（如未运行）
redis-server &

# 3. 编译并启动项目
go build -o go-sentinel ./cmd/go-sentinel/
./go-sentinel

# 输出示例：
# go-sentinel: loading configuration...
# go-sentinel: connecting to redis at localhost:6379...
# go-sentinel: redis connected
# go-sentinel: rate limit = 100 req/60s window
# go-sentinel: server listening on :8080
```

---

## 路由与 URL 配置指南

### 2.1 完整 URL 表

| 方法 | URL | 文件:行号 | 注册函数 | 是否经过 Guard 中间件 |
|---|---|---|---|---|
| `GET` | `/health` | [`handler.go:27`](internal/handler/handler.go#L27) | `(*Handler).Register()` | ❌ 不受限流/黑名单检查 |
| `GET` | `/api/v1/ping` | [`handler.go:32`](internal/handler/handler.go#L32) | `(*Handler).Register()` | ✅ 黑名单 → 限流 → Handler |
| `POST` | `/api/v1/admin/block?ip=1.2.3.4` | [`handler.go:33`](internal/handler/handler.go#L33) | `(*Handler).Register()` | ✅ 黑名单 → 限流 → Handler |
| `DELETE` | `/api/v1/admin/block?ip=1.2.3.4` | [`handler.go:34`](internal/handler/handler.go#L34) | `(*Handler).Register()` | ✅ 黑名单 → 限流 → Handler |

### 2.2 路由注册流程（从 main.go 到 handler.go 的完整链路）

```
main.go:57                          handler.go:25-36
h.Register(router, guard.Guard()) ──→ func (h *Handler) Register(r *gin.Engine, middlewares ...gin.HandlerFunc)
                                         │
                                         ├── r.GET("/health", h.Health)          // 行 27: 不带中间件
                                         │
                                         └── api := r.Group("/api/v1", middlewares...)
                                              │                              // 行 30: 创建路由组，注入 Guard
                                              ├── api.GET("/ping", h.Ping)            // 行 32
                                              ├── api.POST("/admin/block", ...)       // 行 33
                                              └── api.DELETE("/admin/block", ...)     // 行 34
```

关键设计要点：

- **`middlewares ...gin.HandlerFunc`** 是 Go 的**可变参数**语法。`main.go:57` 传入 `guard.Guard(...)` 后，该中间件**只作用于 `/api/v1` 路由组**，不会影响 `/health`。
- `/health` 始终保持通连，因为它是先于路由组独立注册的。

### 2.3 Java 对比：Go (Gin) 路由 vs Spring Boot 路由

#### Spring Boot (Java) 的做法——声明式注解

```java
@RestController
@RequestMapping("/api/v1")
public class PingController {

    @GetMapping("/ping")              // ← 注解声明 HTTP 方法 + 路径
    public ResponseEntity<?> ping(HttpServletRequest request) {
        return ResponseEntity.ok(Map.of("message", "pong"));
    }
}
```

**特点：**
- 路由信息分散在各个 `@RestController` 类中。
- Spring 通过**类路径扫描（component-scan）**自动发现并注册 Controller。
- URL 与方法的绑定发生在**运行时反射**阶段。
- 中间件（`HandlerInterceptor` / `Filter`）需额外编写配置类注入。

#### Go (Gin) 的做法——命令式注册

```go
// handler.go:25
func (h *Handler) Register(r *gin.Engine, middlewares ...gin.HandlerFunc) {
    api := r.Group("/api/v1", middlewares...)
    api.GET("/ping", h.Ping)   // ← 显式调用 r.GET() 注册
}
```

```go
// main.go:53-57
router := gin.New()
h.Register(router, guard.Guard(cfg.Redis.BlacklistKey))  // ← 显式传入依赖
```

**特点：**
- 所有路由在 **一个 `Register()` 函数内集中注册**，一目了然。
- 没有注解、没有反射、没有隐式扫描——**一切都是普通函数调用**。
- 中间件作为参数**显式传入**路由组，控制流完全透明。

> **Java 转型提示：** Go 社区更偏好"显式优于隐式"。Spring Boot 通过 `@Autowired`、`@ComponentScan` 做了大量魔法，运行时才知道谁依赖谁。而在 Go 中，依赖关系全部体现在 `main()` 函数的初始化顺序里——你一眼就能看到 "谁先创建、谁后创建、谁持有谁"。这在一开始可能觉得"啰嗦"，但调试时你会感谢这种透明性。

---

## 核心架构与编写逻辑

### 3.1 请求生命周期全景图

当用户发起 `GET /api/v1/ping` 请求时，完整的处理链路如下：

```
                        ┌─────────────────────────────────────────┐
                        │              HTTP Request               │
                        │         GET /api/v1/ping               │
                        └────────────────┬────────────────────────┘
                                         │
                          ┌──────────────▼──────────────┐
                          │    Gin 引擎全局中间件        │
                          │    router.Use(gin.Logger()) │  ← main.go:54
                          │    router.Use(gin.Recovery())│  ← main.go:54
                          └──────────────┬──────────────┘
                                         │
                          ┌──────────────▼──────────────────────┐
                          │  middleware.SentinelMiddleware.Guard │  ← handler.go:30
                          │  "哨兵中间件"                         │    路由组中间件
                          │                                     │
                          │  ┌─────────────────────────────┐    │
                          │  │ 1. 获取客户端 IP             │    │
                          │  │    ip := c.ClientIP()        │    │
                          │  └──────────┬──────────────────┘    │
                          │             │                       │
                          │  ┌──────────▼──────────────────┐    │
                          │  │ 2. 黑名单检查                │    │
                          │  │    rdb.SIsMember(blacklist)  │    │
                          │  │    ├─ true  → 403 Forbidden  │    │
                          │  │    └─ false → 继续           │    │
                          │  │    (Redis 故障 → 降级放行)    │    │
                          │  └──────────┬──────────────────┘    │
                          │             │                       │
                          │  ┌──────────▼──────────────────┐    │
                          │  │ 3. 滑动窗口限流              │    │
                          │  │    lmt.Allow(clientIP, ...)  │    │
                          │  │    ├─ true  → c.Next() 放行  │    │
                          │  │    └─ false → 429 Too Many   │    │
                          │  │    (Redis 故障 → 降级放行)    │    │
                          │  └──────────┬──────────────────┘    │
                          └─────────────┼───────────────────────┘
                                        │
                          ┌─────────────▼───────────────────────┐
                          │  业务 Handler (h.Ping)               │  ← handler.go:46
                          │  → c.JSON(200, {"message":"pong"})  │
                          └─────────────────────────────────────┘
```

### 3.2 Gin 中间件机制深度解析

#### c.Next() 与 c.Abort() 的真谛

Gin 中间件的核心模型是一个**双向执行的函数栈**。理解这个模型是理解 Gin 的关键。

```go
// middleware/middleware.go:35
func (m *SentinelMiddleware) Guard(blacklistKey string) gin.HandlerFunc {
    return func(c *gin.Context) {
        // ===== 前置阶段（请求进入时执行） =====
        ip := c.ClientIP()

        isBlacklisted, err := m.rdb.SIsMember(ctx, blacklistKey, ip).Result()
        if err != nil {
            c.Next()    // ← 降级：出错了就直接放行，让请求继续
            return      //    （必须 return，否则会继续执行后面的代码）
        }
        if isBlacklisted {
            c.AbortWithStatusJSON(403, ...)  // ← 终止：返回 403，不调用后续 handler
            return
        }

        allowed, err := m.lmt.Allow(...)
        if !allowed {
            c.AbortWithStatusJSON(429, ...)  // ← 终止：返回 429，不调用后续 handler
            return
        }

        c.Next()  // ← 放行：将请求交给下一个中间件/业务 handler

        // ===== 后置阶段（响应返回时执行） =====
        // 这里可以做一些收尾工作，比如记录耗时日志等
    }
}
```

**关键规则：**

| 行为 | 含义 | 后续中间件/Handler 是否执行 |
|---|---|---|
| `c.Next()` | 我检查完了，请继续处理 | ✅ 继续执行下一个 |
| `c.Abort()` | 立即停止，不再调用后续 handler | ❌ 不执行后续，只执行"后置逻辑" |
| `c.AbortWithStatusJSON(429, ...)` | 终止并返回 JSON 响应 | ❌ 直接向客户端写回 429 |
| 调用 `c.Next()` 之后继续写代码 | 在**响应返回后**执行（类似 Java Filter 的 postHandle） | — |

#### Java 对比：中间件 vs HandlerInterceptor vs Filter

```
┌─────────────────────────────────────────────────────────────────────┐
│                        Java Servlet 体系                             │
│                                                                     │
│  Filter                     → 在 DispatcherServlet 之前/之后         │
│  HandlerInterceptor.preHandle()  → 在 Controller 方法调用之前         │
│  HandlerInterceptor.postHandle() → Controller 返回后，视图渲染前      │
│  HandlerInterceptor.afterCompletion() → 请求完全结束后                │
│                                                                     │
│  配置方式：                                                          │
│  @Configuration + implements WebMvcConfigurer.addInterceptors()     │
│  或 @Component + @Order 注解                                        │
└─────────────────────────────────────────────────────────────────────┘

┌─────────────────────────────────────────────────────────────────────┐
│                        Go (Gin) 体系                                │
│                                                                     │
│  gin.HandlerFunc 中间件  → 一个统一的概念，覆盖 Filter + Interceptor │
│  c.Next() 之前  = preHandle                                         │
│  c.Next() 之后  = postHandle + afterCompletion                      │
│  c.Abort()       = 拒绝请求，不会到达 Controller                     │
│                                                                     │
│  配置方式：                                                          │
│  router.Use(...)         → 全局中间件                                │
│  r.Group("/path", ...)   → 路由组中间件（本项目的做法）                │
│  r.GET("/path", h, mw)   → 单一路由中间件                            │
└─────────────────────────────────────────────────────────────────────┘
```

**核心差异：**

1. **统一模型 vs 分层模型**  
   Java 的 Filter、HandlerInterceptor、AOP 是三个独立抽象，各有各的接口和生命周期。Gin 只有一个 `gin.HandlerFunc` 类型，通过 `c.Next()`/`c.Abort()` 控制流转——更简单，但也需要你更清楚地知道自己在哪一层。

2. **显式注册 vs 注解配置**  
   Java 的 Interceptor 通过 `addInterceptors()` + `excludePathPatterns()` 的链式调用配置。Go 则直接在路由组注册时把中间件作为参数传进去：

   ```go
   // Go: 路由组 + 中间件，一行搞定
   api := r.Group("/api/v1", guard.Guard(key))

   // Java: 需要单独一个配置类
   // @Configuration
   // public class WebConfig implements WebMvcConfigurer {
   //     @Override
   //     public void addInterceptors(InterceptorRegistry registry) {
   //         registry.addInterceptor(new GuardInterceptor())
   //                 .addPathPatterns("/api/v1/**");
   //     }
   // }
   ```

3. **错误处理哲学**  
   Go 的习惯是在每个错误发生时**就地处理**。如上面代码，Redis 不通 → 降级放行，黑名单命中 → 403，限流触发 → 429——全部在同一段代码中可见。Java 倾向于**抛异常 + 全局异常处理器**的模式。

### 3.3 滑动窗口限流算法详解

#### 为什么是滑动窗口？

| 方案 | 原理 | 缺陷 |
|---|---|---|
| 固定窗口计数器 | 每 60 秒重置一次计数器 | 边界突发：59 秒 100 次 + 61 秒 100 次 = 2 秒内 200 次 |
| 漏桶 (Leaky Bucket) | 恒定速率处理 | 无法应对突发流量 |
| **滑动窗口 (ZSet)** | 每条请求按时间戳独立记录 | **精确、支持突发、本项目采用** |

#### Redis ZSet 实现方案

本项目的滑动窗口使用了 **Redis 有序集合 (Sorted Set)** 作为底层数据结构：

```
Redis Key: sentinel:ratelimit:192.168.1.100
┌──────────────────────────────────────────┐
│  Score (时间戳, 微秒)   │  Member (唯一ID) │
├──────────────────────────────────────────┤
│  1718534400000000      │  "1718534400000000:834729"  │
│  1718534400050000      │  "1718534400050000:293847"  │
│  1718534400120000      │  "1718534400120000:638472"  │
│  ...                   │  ...                        │
└──────────────────────────────────────────┘
       ↑ Score = 请求发生的 UnixMicro 时间戳
       ↑ Member = 时间戳+随机数，确保同一微秒内多次请求不会覆盖
```

#### Lua 脚本：原子执行的秘诀

限流算法的核心逻辑以 Lua 脚本形式写在 Redis 服务端执行，保证**原子性**——Java 中你需要分布式锁才能做到的事，Redis Lua 天然支持。

```lua
-- limiter/limiter.go:25-46
-- KEYS[1]: 限流 key（如 "sentinel:ratelimit:192.168.1.100"）
-- ARGV[1]: 当前时间戳（微秒）
-- ARGV[2]: 窗口大小（秒）
-- ARGV[3]: 限额
-- ARGV[4]: 唯一 member（时间戳+随机数）

local now       = tonumber(ARGV[1])
local window_us = tonumber(ARGV[2]) * 1000000
local limit     = tonumber(ARGV[3])
local member    = ARGV[4]

-- 步骤 1: 删除窗口外的旧请求记录（按 Score 范围删除）
redis.call("ZREMRANGEBYSCORE", KEYS[1], 0, now - window_us)

-- 步骤 2: 统计窗口内还剩多少请求
local count = redis.call("ZCARD", KEYS[1])

-- 步骤 3: 判断
if count < limit then
    redis.call("ZADD", KEYS[1], now, member)   -- 记录本次请求
    redis.call("EXPIRE", KEYS[1], ARGV[2] + 1) -- 设置过期，防止内存泄漏
    return 1   -- 放行
else
    return 0   -- 拒绝
end
```

**执行流程图：**

```
时间线 ────────────────────────────────────────────────────────→
        
窗口大小 = 60 秒                     now
├─────────────────────────────────────┤
│                                     │
│  旧请求 (被 ZREMRANGEBYSCORE 删除)    │  新请求
│  ← 已滑出窗口                       │  (ZADD 加入)
│                                     │
└─────────────────────────────────────┘

限额 = 100
窗口内当前有 95 条 → ZCARD 返回 95 < 100 → 放行，ZADD 加入
窗口内当前有 100 条 → ZCARD 返回 100 = 100 → 拒绝
```

#### Java 对比：分布式限流方案

同样的逻辑在 Java (Spring Boot + RedisTemplate) 中的写法：

```java
// Java 版本（伪代码，展示同样的 Lua 脚本思路）
@Service
public class SlidingWindowRateLimiter {

    private final StringRedisTemplate redisTemplate;
    private final DefaultRedisScript<Long> script = new DefaultRedisScript<>();

    public boolean allow(String key, int limit, int windowSec) {
        long now = Instant.now().toEpochMilli() * 1000;
        String member = now + ":" + ThreadLocalRandom.current().nextLong();

        List<String> keys = List.of(key);
        Long result = redisTemplate.execute(
            script,
            keys,
            String.valueOf(now), String.valueOf(windowSec),
            String.valueOf(limit), member
        );
        return result != null && result == 1L;
    }
}
```

两者在 Redis Lua 脚本层面是完全一致的——Lua 就是 Lua。主要的工程差异在于：

| 维度 | Java (Spring Data Redis) | Go (go-redis) |
|---|---|---|
| Lua 脚本定义 | `DefaultRedisScript<Long>` 泛型类 | `redis.NewScript(scriptText)` |
| 脚本执行 | `redisTemplate.execute(script, keys, args...)` | `script.Run(ctx, rdb, keys, args...).Int()` |
| 返回值处理 | 泛型自动反序列化 | 链式调用 `.Int()`/`.Text()`/`.Result()` 手动提取 |
| 依赖注入 | `@Autowired` / 构造器注入 | `main()` 中手动 `New()` 创建 |

---

## 项目配置项详解

### 4.1 配置结构体定义

所有配置结构体定义在 [`internal/config/config.go`](internal/config/config.go)。

```go
// config.go:7-10
type Config struct {
    Server    ServerConfig      // HTTP 服务配置
    Redis     RedisConfig       // Redis 连接 + 黑名单 key 配置
    RateLimit RateLimitConfig   // 限流参数
}

// config.go:13-16
type ServerConfig struct {
    Addr string   // 监听地址，默认 ":8080"
    Mode string   // Gin 运行模式："debug" / "release" / "test"
}

// config.go:19-24
type RedisConfig struct {
    Addr         string   // Redis 地址，默认 "localhost:6379"
    Password     string   // Redis 密码
    DB           int      // Redis DB 编号
    BlacklistKey string   // 黑名单在 Redis 中的 Set key，默认 "sentinel:blacklist"
}

// config.go:27-30
type RateLimitConfig struct {
    Limit     int     // 窗口内允许的最大请求数，默认 100
    WindowSec int64   // 滑动窗口大小（秒），默认 60
}
```

### 4.2 配置加载流程

```
config.Load()                           // config.go:33
    │
    ├─→ getEnv("SERVER_ADDR", ":8080")       // 行 36
    ├─→ getEnv("GIN_MODE", "debug")          // 行 37
    ├─→ getEnv("REDIS_ADDR", "localhost:6379") // 行 40
    ├─→ getEnv("REDIS_PASSWORD", "")         // 行 41
    ├─→ getEnv("REDIS_BLACKLIST_KEY", "sentinel:blacklist") // 行 43
    └─→ Limit: 100, WindowSec: 60             // 行 46-47 (硬编码默认值)
```

### 4.3 配置如何注入各组件

```
main.go:23                     main.go:29
cfg := config.Load()  ─────────→ redis.NewClient(cfg.Redis)       // cfg.Redis 传入 redis 包
    │
    ├── cfg.RateLimit ─────→ middleware.NewSentinelMiddleware(
    │   main.go:39               rdb, lmt, cfg.RateLimit)         // cfg.RateLimit 传入 middleware 包
    │
    └── cfg.Redis.BlacklistKey ──→ handler.New(rdb, blacklistKey) // blacklistKey 传入 handler 包
        main.go:40
```

每个组件只需要它用到的配置子集，而不是整个 `Config` 结构体。这种设计称为**接口隔离原则在配置层面的体现**。

### 4.4 Java 对比：显式依赖注入 vs 自动装配

#### Spring Boot 的做法——"魔法般的自动注入"

```java
// application.yml
server:
  port: 8080
redis:
  addr: localhost:6379
  password: ""
rate-limit:
  limit: 100
  window-sec: 60

// Java Config 类
@Configuration
@ConfigurationProperties(prefix = "rate-limit")    // ← 注解自动绑定
public class RateLimitConfig {
    private int limit;
    private long windowSec;
    // getters & setters... ← 必须有 setter，Spring 通过反射调用
}

// 使用处
@Service
public class SentinelService {
    @Autowired                                      // ← 自动注入
    private RateLimitConfig rateLimitConfig;        // ← 你在任何地方都可用

    @Autowired
    private RedisTemplate<String, String> redis;
}
```

**Spring Boot 自动装配的步骤：**
1. 读取 `application.yml` 文件
2. 通过 `@ConfigurationProperties` 注解找到绑定目标
3. 通过反射调用 setter 方法将值注入
4. 将 Bean 放入 IoC 容器
5. 在需要的地方通过 `@Autowired` 取出

#### Go 的做法——"质朴的显式传入"

```go
// config.go
func Load() *Config {                        // ← 纯函数，返回结构体
    return &Config{ ... }
}

// main.go — 唯一的组装点
func main() {
    cfg := config.Load()                     // ← 你手动调用
    rdb, err := redis.NewClient(cfg.Redis)   // ← 你手动传入 cfg.Redis
    lmt := limiter.New(rdb)                  // ← 你手动传入 rdb
    guard := middleware.NewSentinelMiddleware(rdb, lmt, cfg.RateLimit) // ← 你手动传入
    h := handler.New(rdb, cfg.Redis.BlacklistKey)   // ← 你手动传入
    h.Register(router, guard.Guard(...))     // ← 你手动组装路由
}
```

**Go 依赖注入的步骤：**
1. 调用 `config.Load()` 获得 `*Config` 结构体
2. 在 `main()` 中**逐一手动**将子配置传给需要它的构造函数
3. 没有反射、没有容器、没有隐式行为——`main()` 是唯一真相来源

> **Java 转型提示：** 初看 Go 的 `main()` 可能会觉得"20 行组装代码太啰嗦了"。但当你排查线上问题，需要确认"到底这个服务的限流配置是什么、传给谁了"时，你只需要读一个 `main()` 函数——而不需要在 15 个 `@Configuration` 类和 30 个 `@Service` 之间跳转。Go 的选择是**以编写时的简洁性换取阅读时/调试时的透明度**。

---

## 调试与验证

### 5.1 运行测试套件

```bash
# 运行全部测试（含 race detector）
go test -race -count=1 ./...

# 只运行限流器测试
go test -race -v -count=1 ./internal/limiter/

# 预期输出：
# --- PASS: TestAllow_SingleRequest_ShouldPass (0.01s)
# --- PASS: TestAllow_WithinLimit_AllPass (0.00s)
# --- PASS: TestAllow_ExceedLimit_GetsDenied (0.00s)
# --- PASS: TestAllow_WindowSlides (0.01s)
# --- PASS: TestAllow_ConcurrentWithinLimit_ExactCount (0.04s)
# --- PASS: TestAllow_ConcurrentExceedsLimit_AccurateDeny (0.03s)
# --- PASS: TestAllow_DifferentKeys_Independent (0.00s)
# --- PASS: TestAllow_HighConcurrencySlidingWindow (0.02s)
# --- PASS: TestAllow_ZeroLimit_AllDenied (0.00s)
# --- PASS: TestAllow_ContextCancelled (0.00s)
# ok  	go-sentinel/internal/limiter	1.487s
```

### 5.2 curl 验证场景

> **前提：** 确保项目已启动（默认监听 `:8080`），Redis 已运行。

#### 场景 1：健康检查（应始终返回 200）

```bash
curl -v http://localhost:8080/health
# 预期响应：HTTP/1.1 200 OK
# {"status":"ok"}
```

> **验证点：** `/health` 不走黑名单检查也不走限流，即使你疯狂发送 10000 次，也不会返回 429。

#### 场景 2：正常业务请求

```bash
curl http://localhost:8080/api/v1/ping
# 预期响应：
# {"message":"pong","client":"127.0.0.1"}
```

#### 场景 3：触发限流（429 Too Many Requests）

```bash
# 当前默认配置：60 秒窗口内最多 100 次请求
# 用循环快速发送 101 次请求
for i in $(seq 1 101); do
  curl -s -o /dev/null -w "第${i}次: HTTP %{http_code}\n" http://localhost:8080/api/v1/ping
done

# 预期输出：
# 第1次: HTTP 200
# 第2次: HTTP 200
#   ...
# 第100次: HTTP 200
# 第101次: HTTP 429     ← 被限流
# {"code":429,"message":"too many requests"}
```

> **扩展测试：** 如果你用多个终端（不同 IP）同时运行以上命令，会发现每个 IP 独立计数——邻居被禁不影响你自己。

#### 场景 4：拉黑 IP + 验证 403

```bash
# 第一步：将自己的 IP 加入黑名单
curl -X POST "http://localhost:8080/api/v1/admin/block?ip=127.0.0.1"
# 预期响应：
# {"code":200,"message":"ip added to blacklist","ip":"127.0.0.1","added":true}

# 第二步：尝试访问受保护的 API
curl http://localhost:8080/api/v1/ping
# 预期响应：HTTP/1.1 403 Forbidden
# {"code":403,"message":"access denied"}

# 第三步：但健康检查仍然可以访问！
curl http://localhost:8080/health
# 预期响应：HTTP/1.1 200 OK
# {"status":"ok"}

# 第四步：移除黑名单
curl -X DELETE "http://localhost:8080/api/v1/admin/block?ip=127.0.0.1"
# {"code":200,"message":"ip removed from blacklist","ip":"127.0.0.1","removed":true}

# 第五步：恢复访问
curl http://localhost:8080/api/v1/ping
# 预期响应：HTTP/1.1 200 OK
```

#### 场景 5：验证黑名单在 Redis 中的实际存储

```bash
# 确认 Redis 中黑名单 Set 的内容
redis-cli SMEMBERS sentinel:blacklist
# (在拉黑 127.0.0.1 后) 预期输出：
# 1) "127.0.0.1"

# 查看限流 ZSet
redis-cli ZRANGE sentinel:ratelimit:127.0.0.1 0 -1 WITHSCORES
# 预期输出（示例）：
# 1) "1718534400000000:834729"
# 2) "1718534400000000"
# ...
```

#### 场景 6：验证优雅关闭

```bash
# 终端 1：启动服务
./go-sentinel

# 终端 2：发送一个慢请求
curl http://localhost:8080/api/v1/ping

# 终端 1：按 Ctrl+C
# 预期日志输出：
# go-sentinel: received signal interrupt, initiating graceful shutdown...
# go-sentinel: http server gracefully stopped
# go-sentinel: redis connection closed
# go-sentinel: exited
```

### 5.3 使用环境变量覆盖默认配置

```bash
# 自定义端口和 Redis 地址
SERVER_ADDR=:3000 \
REDIS_ADDR=redis.prod.internal:6379 \
REDIS_PASSWORD=secr3t \
./go-sentinel

# 输出：
# go-sentinel: connecting to redis at redis.prod.internal:6379...
# go-sentinel: server listening on :3000
```

---

## 项目结构速查

```
go-sentinel/
│
├── cmd/
│   └── go-sentinel/
│       └── main.go                # ★ 入口：组装依赖、启动服务、优雅关闭
│
├── internal/                      # Go internal 规则：外部模块不可导入
│   ├── config/
│   │   └── config.go              # 配置结构体 + 环境变量加载
│   │
│   ├── redis/
│   │   └── redis.go               # Redis 客户端初始化 + Ping 探活
│   │
│   ├── limiter/
│   │   ├── limiter.go             # 滑动窗口限流：接口 + ZSet/Lua 实现
│   │   └── limiter_test.go        # 10 个单元测试（含并发、滑动窗口）
│   │
│   ├── middleware/
│   │   └── middleware.go           # 哨兵中间件：黑名单检查 → 限流校验
│   │
│   └── handler/
│       └── handler.go             # 路由注册 + 4 个 HTTP Handler
│
├── go.mod                         # 模块名 go-sentinel，依赖声明
├── go.sum                         # 依赖校验和（自动生成，不要手动编辑）
└── README_DEVELOP.md              # 本文档
```

### `internal/` 目录的 Go 语言特性

Go 1.4+ 引入的特殊目录名：**任何模块外的代码都无法 `import` 包含 `internal/` 路径的包**。这相当于 Java 中将类设为 package-private——你无法从外部模块引用 `go-sentinel/internal/limiter`。这是 Go 在语言层面提供的**封装边界**，比 Java 的 `public`/`protected`/`private` 更粗粒度但更明确。

---

## 关键设计决策记录

| 决策 | 选择 | 理由 |
|---|---|---|
| HTTP 框架 | Gin | Go 生态最成熟、文档最全、性能排名前三 |
| Redis 客户端 | go-redis/v9 | GitHub 32k+ star，支持集群/哨兵/管道/Lua |
| 限流算法 | ZSet + Lua 滑动窗口 | 精确度最高，Redis 服务端 Lua 保证原子性 |
| 路由注册 | 命令式 `Register()` | 集中管理，显式依赖，不用反射 |
| 配置加载 | 环境变量 + 默认值 | 符合 12-Factor App 规范，容器/K8s 友好 |
| 中间件作用域 | `/api/v1` 路由组 | `/health` 不受限流影响，适合探活 |
| 降级策略 | Redis 不可用时放行 | 可用性优先于限流精度，避免故障雪崩 |
| 测试方案 | miniredis | 纯 Go 实现的 Redis 替身，无需外部依赖，支持 Lua |
