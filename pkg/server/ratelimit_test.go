package server

import (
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
