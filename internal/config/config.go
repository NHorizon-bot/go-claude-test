package config

import "os"

// Config 应用配置
type Config struct {
	Server    ServerConfig
	Redis     RedisConfig
	RateLimit RateLimitConfig
}

// ServerConfig HTTP 服务配置
type ServerConfig struct {
	Addr string
	Mode string
}

// RedisConfig Redis 连接配置
type RedisConfig struct {
	Addr         string
	Password     string
	DB           int
	BlacklistKey string
}

// RateLimitConfig 限流参数
type RateLimitConfig struct {
	Limit     int   // 窗口内最大请求数
	WindowSec int64 // 滑动窗口大小（秒）
}

// Load 加载配置（优先从环境变量读取，否则使用默认值）
func Load() *Config {
	return &Config{
		Server: ServerConfig{
			Addr: getEnv("SERVER_ADDR", ":8080"),
			Mode: getEnv("GIN_MODE", "debug"),
		},
		Redis: RedisConfig{
			Addr:         getEnv("REDIS_ADDR", "localhost:6379"),
			Password:     getEnv("REDIS_PASSWORD", "123456"),
			DB:           0,
			BlacklistKey: getEnv("REDIS_BLACKLIST_KEY", "sentinel:blacklist"),
		},
		RateLimit: RateLimitConfig{
			Limit:     100,
			WindowSec: 60,
		},
	}
}

func getEnv(key, defaultVal string) string {
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	return defaultVal
}

/*
os.LookupEnv 的核心作用就是：
不仅能帮你获取某个环境变量的值，还能准确地告诉你这个环境变量在操作系统中“到底存不存在”。
*/
