package server

import (
	"strconv"
	"testing"
	"time"
)

func TestRateLimiter(t *testing.T) {
	l := newRateLimiter()
	key := "1.2.3.4|1"
	if !l.allow(key, 2, time.Second) {
		t.Fatal("first request should pass")
	}
	if !l.allow(key, 2, time.Second) {
		t.Fatal("second request should pass")
	}
	if l.allow(key, 2, time.Second) {
		t.Fatal("third request should be limited")
	}
	// 不同键互不影响
	if !l.allow("5.6.7.8|1", 2, time.Second) {
		t.Fatal("different key should pass")
	}
	// 窗口过后恢复
	time.Sleep(1100 * time.Millisecond)
	if !l.allow(key, 2, time.Second) {
		t.Fatal("should pass after window")
	}
	l.cleanup(time.Minute)
}

// 回归：限流表此前无容量上限，伪造源 IP 可在清理周期前堆出数百万条目。
// 表满先触发过期清理，仍满则拒绝新键（fail-closed），已存在键不受影响。
func TestRateLimiterCapacityCap(t *testing.T) {
	l := newRateLimiter()
	now := time.Now()
	for i := 0; i < maxRateEntries; i++ {
		l.entries[strconv.Itoa(i)] = &rateBucket{windowStart: now.Add(-time.Hour), count: 1} // 全部过期
	}
	if !l.allow("new-key", 1, time.Minute) {
		t.Fatal("expired entries must be swept to admit new key")
	}
	if len(l.entries) > maxRateEntries {
		t.Fatalf("sweep failed: %d entries", len(l.entries))
	}

	// 表满且全部活跃：新键拒绝且不插入；已有键正常计数
	l2 := newRateLimiter()
	for i := 0; i < maxRateEntries; i++ {
		l2.entries[strconv.Itoa(i)] = &rateBucket{windowStart: now, count: 1}
	}
	if l2.allow("flooded-new-key", 1, time.Minute) {
		t.Fatal("over-cap fresh key must be denied")
	}
	if _, exists := l2.entries["flooded-new-key"]; exists {
		t.Fatal("denied key must not be inserted")
	}
	if !l2.allow("0", 5, time.Minute) {
		t.Fatal("existing key must still work when table full")
	}
}
