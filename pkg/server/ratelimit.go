package server

import (
	"sync"
	"time"
)

// 简单的固定窗口限流器：按 (键, 类别) 计数，窗口内超限即拒绝。
// 用于保护注册/挑战/验证等可被滥用的信令接口。

// maxRateEntries 限流表容量上限：键可来自伪造 UDP 源 IP，无上限时
// 泛洪可在清理周期（10 分钟）前堆出数百万条目。超限按拒绝处理（fail-closed）。
const maxRateEntries = 1 << 16

// rateSweepAge 表满触发清理时删除的桶龄：覆盖全部使用中的最大窗口
// （60s 限速窗口 + gcLoop 的 10 分钟清理口径一致）。
const rateSweepAge = 10 * time.Minute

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
// 表满时先触发一轮过期清理，仍满则拒绝新键（容量换内存，HMAC 仍兜底）。
func (l *rateLimiter) allow(key string, limit int, window time.Duration) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= maxRateEntries {
			l.sweepLocked(now)
			if len(l.entries) >= maxRateEntries {
				return false
			}
		}
		b = &rateBucket{}
		l.entries[key] = b
	}
	if now.Sub(b.windowStart) >= window {
		b.windowStart = now
		b.count = 0
	}
	b.count++
	return b.count <= limit
}

// sweepLocked 删除 windowStart 早于 now-rateSweepAge 的桶（过期已无计数意义）。
// 边界取 !After 含相等（Windows 同 tick 可返回相同读数，见 cleanup 注释）。
// 调用方须持锁。
func (l *rateLimiter) sweepLocked(now time.Time) {
	cut := now.Add(-rateSweepAge)
	for k, b := range l.entries {
		if !b.windowStart.After(cut) {
			delete(l.entries, k)
		}
	}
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
