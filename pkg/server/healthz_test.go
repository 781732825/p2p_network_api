package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// healthz 必须反映群组库降级，且 liveness 与 readiness 语义分离。
//
// 库损坏时进程仍能处理信令，但群组数据不持久、准入临时 fail-open。
// 若这里只返回 200，监控系统永远发现不了；
// 若一律返回 5xx，k8s 会反复重启一个"其实还能干活"的实例，
// 而重启治不好坏掉的库文件，只会让内存里的群组数据也消失。
func TestHealthzGroupStorageDegraded(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "groups.db")
	if err := os.WriteFile(dbPath, []byte("not a sqlite file"), 0o600); err != nil {
		t.Fatal(err)
	}
	fc := defaultConfig()
	fc.GroupDB = dbPath
	s := newOpsTestServer(fc)
	if !s.groupStore().Memory() {
		t.Skip("此环境未能触发降级")
	}

	mux := http.NewServeMux()
	s.mountWebRoutes(mux)

	get := func(url string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}

	// liveness：仍 200（进程在服务），但明确标出降级
	code, body := get("/healthz")
	if code != http.StatusOK {
		t.Errorf("liveness 应 200（避免重启循环），实际 %d", code)
	}
	if body["group_storage"] != "degraded" {
		t.Errorf("group_storage 应为 degraded，实际 %v", body["group_storage"])
	}
	if body["degraded"] != true {
		t.Errorf("应标 degraded:true，实际 %v", body["degraded"])
	}

	// readiness：503（摘出流量）
	code, body = get("/healthz?ready=1")
	if code != http.StatusServiceUnavailable {
		t.Errorf("readiness 应 503，实际 %d", code)
	}
	if body["ok"] != false {
		t.Errorf("readiness 失败时 ok 应为 false，实际 %v", body["ok"])
	}
}

// 正常库：两种情况都 200，且 group_storage 为 ok。
func TestHealthzGroupStorageOK(t *testing.T) {
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	s := newOpsTestServer(fc)
	// Windows 上不关句柄会让 t.TempDir 清理失败
	t.Cleanup(func() { s.closeGroupStore() })
	if _, err := s.groupStore().Create("g", "", ""); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	s.mountWebRoutes(mux)
	for _, url := range []string{"/healthz", "/healthz?ready=1"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s 应 200，实际 %d", url, rec.Code)
		}
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		if m["group_storage"] != "ok" {
			t.Errorf("%s: group_storage 应为 ok，实际 %v", url, m["group_storage"])
		}
		if _, has := m["degraded"]; has {
			t.Errorf("%s: 正常状态不应带 degraded 字段", url)
		}
	}
}

// healthz 不得触发群组库惰性打开（那会在探活路径上做磁盘 I/O）。
func TestHealthzDoesNotOpenStore(t *testing.T) {
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	s := newOpsTestServer(fc)
	// 不调用 groupStore()，先确认未打开
	s.groupStoreMu.RLock()
	before := s.groupDB
	s.groupStoreMu.RUnlock()
	if before != nil {
		t.Skip("该构造已打开库")
	}

	mux := http.NewServeMux()
	s.mountWebRoutes(mux)
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))

	s.groupStoreMu.RLock()
	after := s.groupDB
	s.groupStoreMu.RUnlock()
	if after != nil {
		t.Error("healthz 不应触发群组库打开（探活路径不能做磁盘 I/O）")
	}
}
