package server

import (
	"sync"
	"time"
)

// 简单的固定窗口限流器：按 (键, 类别) 计数，窗口内超限即拒绝。
// 用于保护注册/挑战/验证等可被滥用的信令接口。

type rateBucket struct {
	windowStart time.Time
	count       int
}

type rateLimiter struct {
	mu      sync.Mutex
	entries map[string]*rateBucket
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{entries: make(map[string]*rateBucket)}
}

// allow 报告一次请求；窗口内计数超过 limit 返回 false。
func (l *rateLimiter) allow(key string, limit int, window time.Duration) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.entries[key]
	if !ok || now.Sub(b.windowStart) >= window {
		if !ok {
			b = &rateBucket{}
			l.entries[key] = b
		}
		b.windowStart = now
		b.count = 0
	}
	b.count++
	return b.count <= limit
}

// cleanup 清理长期未用的桶。
// 边界取 !After（含相等）：Windows 同 tick 内 time.Now() 可返回相同读数，
// 严格 Before 会让 cleanup(0) 的"全量清空"漏掉刚创建的桶。
func (l *rateLimiter) cleanup(olderThan time.Duration) {
	cut := time.Now().Add(-olderThan)
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, b := range l.entries {
		if !b.windowStart.After(cut) {
			delete(l.entries, k)
		}
	}
}
