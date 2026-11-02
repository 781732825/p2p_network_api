package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestTrackerRateLimit 回归：swarm tracker 端点此前完全没有限流——开放模式下
// 这些端点无鉴权，可被脚本刷爆内存与 CPU。现在写端点 60/min、读端点 300/min，
// 且与公开管理端点分表（单面泛洪不跨面拒绝服务）。
func TestTrackerRateLimit(t *testing.T) {
	s := &Server{
		swarmRegistry: newSwarmRegistry(),
		webRL:         newRateLimiter(),
		closed:        make(chan struct{}),
	}
	s.fcPtr.Store(defaultConfig())
	mux := http.NewServeMux()
	s.mountSwarmEndpoints(mux)

	fire := func(path string, n int) int {
		last := 0
		for i := 0; i < n; i++ {
			r := httptest.NewRequest(http.MethodPost, path, nil)
			r.RemoteAddr = net.JoinHostPort("203.0.113.9", "12345")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			last = w.Code
		}
		return last
	}

	// 写端点：第 61 次必须被限流（429）
	if code := fire("/swarm/announce", 61); code != http.StatusTooManyRequests {
		t.Fatalf("announce 第 61 次状态=%d, want 429（tracker 写端点无限流）", code)
	}

	// 读端点应仍然可用（不同键前缀 + 不同阈值）——证明分表生效
	r := httptest.NewRequest(http.MethodGet, "/swarm/peers?file_key="+sixtyFourHex(), nil)
	r.RemoteAddr = net.JoinHostPort("203.0.113.9", "12345")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code == http.StatusTooManyRequests {
		t.Fatal("读端点在写端点被限流后也被拒绝——说明读写共用同一计数桶")
	}

	// 另一个 IP 不应受影响
	r2 := httptest.NewRequest(http.MethodPost, "/swarm/announce", nil)
	r2.RemoteAddr = net.JoinHostPort("198.51.100.7", "9999")
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, r2)
	if w2.Code == http.StatusTooManyRequests {
		t.Fatal("限流按 IP 隔离失效：不同来源 IP 被连带拒绝")
	}
}

// TestTrackerLimitNilWebRL 极简构造的 Server（webRL 为 nil）不得 panic：
// 限流是加固，不能成为可用性前提。
func TestTrackerLimitNilWebRL(t *testing.T) {
	s := &Server{swarmRegistry: newSwarmRegistry(), closed: make(chan struct{})}
	s.fcPtr.Store(defaultConfig())
	mux := http.NewServeMux()
	s.mountSwarmEndpoints(mux)

	r := httptest.NewRequest(http.MethodGet, "/swarm/peers?file_key="+sixtyFourHex(), nil)
	r.RemoteAddr = "203.0.113.9:1234"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r) // 不应 panic
}

func sixtyFourHex() string {
	const h = "0123456789abcdef"
	out := make([]byte, 64)
	for i := range out {
		out[i] = h[i%16]
	}
	return string(out)
}
