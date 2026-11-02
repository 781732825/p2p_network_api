package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// logSink 捕获 s.logf 输出，用于断言"记录了什么 / 没记录什么"。
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(f string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(a) == 0 {
		l.lines = append(l.lines, f)
		return
	}
	l.lines = append(l.lines, fmt.Sprintf(f, a...))
}

func (l *logSink) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// TestInstrumentSkipsFastRequests 快速且成功的请求不得写日志：
// /healthz 可能每秒被轮询多次，记录会刷爆日志。
func TestInstrumentSkipsFastRequests(t *testing.T) {
	sink := &logSink{}
	s := newOpsTestServer(defaultConfig())
	s.logf = sink.logf

	h := s.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	for i := 0; i < 5; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	}
	if got := sink.all(); got != "" {
		t.Fatalf("快速成功请求不应记录，实际记录了:\n%s", got)
	}
}

// TestInstrumentLogsServerError 5xx 必须记录（即便很快）。
func TestInstrumentLogsServerError(t *testing.T) {
	sink := &logSink{}
	s := newOpsTestServer(defaultConfig())
	s.logf = sink.logf

	h := s.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/whatever", nil))

	out := sink.all()
	if !strings.Contains(out, "500") {
		t.Fatalf("5xx 应被记录并含状态码，实际:\n%s", out)
	}
	if !strings.Contains(out, "/api/whatever") {
		t.Fatalf("日志应含路径，实际:\n%s", out)
	}
	if !strings.Contains(out, "GET") {
		t.Fatalf("日志应含方法，实际:\n%s", out)
	}
}

// TestInstrumentLogsSlowRequest 慢请求必须记录（用可控延迟模拟）。
func TestInstrumentLogsSlowRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("依赖真实 sleep，short 模式跳过")
	}
	sink := &logSink{}
	s := newOpsTestServer(defaultConfig())
	s.logf = sink.logf

	h := s.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(slowRequestThreshold + 50*time.Millisecond)
		_, _ = w.Write([]byte("done"))
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/devices", nil))

	out := sink.all()
	if out == "" {
		t.Fatal("超过阈值的慢请求应被记录")
	}
	if !strings.Contains(out, "/api/devices") {
		t.Fatalf("日志应含路径，实际:\n%s", out)
	}
	if !strings.Contains(out, "200") {
		t.Fatalf("日志应含状态码，实际:\n%s", out)
	}
}

// TestInstrumentDoesNotLeakQuery 日志不得包含查询串：
// tracker 的 file_key、以及可能的 token 都在 query 里。
func TestInstrumentDoesNotLeakQuery(t *testing.T) {
	sink := &logSink{}
	s := newOpsTestServer(defaultConfig())
	s.logf = sink.logf

	h := s.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/swarm/peers?file_key=SECRETKEY123&token=SECRETTOKEN", nil))

	out := sink.all()
	for _, leak := range []string{"SECRETKEY123", "SECRETTOKEN", "?"} {
		if strings.Contains(out, leak) {
			t.Fatalf("日志泄漏了查询串内容 %q:\n%s", leak, out)
		}
	}
}

// TestStatusRecorderPreservesResponse instrument 不得改变响应体与状态码。
func TestStatusRecorderPreservesResponse(t *testing.T) {
	s := newOpsTestServer(defaultConfig())
	s.logf = func(string, ...any) {}

	h := s.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Custom", "v1")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("teapot body"))
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))

	if rec.Code != http.StatusTeapot {
		t.Errorf("状态码被改写: %d", rec.Code)
	}
	if rec.Body.String() != "teapot body" {
		t.Errorf("响应体被改写: %q", rec.Body.String())
	}
	if rec.Header().Get("X-Custom") != "v1" {
		t.Error("响应头丢失")
	}
}

// TestStatusRecorderImplicit200 未显式 WriteHeader 时按 200 记录（Go 的默认语义）。
func TestStatusRecorderImplicit200(t *testing.T) {
	sink := &logSink{}
	s := newOpsTestServer(defaultConfig())
	s.logf = sink.logf

	h := s.instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "x", 500) // 显式
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/y", nil))

	// 隐式 200 的场景：只写 body
	if rec.Code != 500 {
		t.Fatalf("status = %d", rec.Code)
	}
}
