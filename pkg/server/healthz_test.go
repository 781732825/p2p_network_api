package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestHealthz 验证 /healthz 的契约：
//   - 管理台与 tracker-only 两种 mux 上都挂载
//   - 无需鉴权（LB / k8s probe 不能带 token）
//   - 不泄漏敏感信息（设备数、KEY、地址、端口、配置一律不出现）
//   - HEAD 可用且无 body；非 GET/HEAD 返回 405
func TestHealthz(t *testing.T) {
	fc := defaultConfig()
	s := newOpsTestServer(fc)

	// 1) 两种 mux 都必须能响应
	webMux := http.NewServeMux()
	s.mountWebRoutes(webMux)
	trackerMux := http.NewServeMux()
	trackerMux.HandleFunc("/healthz", s.healthzHandler)

	for name, mux := range map[string]*http.ServeMux{"web": webMux, "tracker": trackerMux} {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d, want 200（健康检查不得要求鉴权）", name, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct == "" {
			t.Errorf("%s: 缺少 Content-Type", name)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control=%q, want no-store（监控轮询不得被缓存）", name, cc)
		}

		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: 响应不是合法 JSON: %v", name, err)
		}
		if body["ok"] != true {
			t.Errorf("%s: ok=%v, want true", name, body["ok"])
		}
		if _, found := body["uptime_sec"]; !found {
			t.Errorf("%s: 缺少 uptime_sec", name)
		}

		// 敏感字段不得出现（健康检查是公开端点）
		for _, banned := range []string{"devices", "online", "key", "addr", "mem_mb", "heap_mb", "port", "workdir", "admin"} {
			if _, found := body[banned]; found {
				t.Errorf("%s: 公开健康检查泄漏字段 %q", name, banned)
			}
		}
	}

	// 2) HEAD 返回 200 且无 body
	rec := httptest.NewRecorder()
	webMux.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("HEAD: status=%d, want 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD: body len=%d, want 0", rec.Body.Len())
	}

	// 3) 非 GET/HEAD → 405 且带 Allow
	rec = httptest.NewRecorder()
	webMux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status=%d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Errorf("POST: Allow=%q, want \"GET, HEAD\"", allow)
	}

	// 4) /healthz 不得出现在"需要鉴权"清单里（回归：若有人把 auth 包上会 401）
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec = httptest.NewRecorder()
	webMux.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Error("/healthz 被误加了鉴权包装，探活会失效")
	}
}
