package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// SPA 回退：前端用 history 路由，深链接刷新必须返回 index.html。
// 若这里失守，用户在 /admin/groups 按 F5 就会看到 404。
func TestSPAFallback(t *testing.T) {
	fc := defaultConfig()
	s := newOpsTestServer(fc)

	mux := http.NewServeMux()
	mountUI(mux)
	s.mountWebRoutes(mux)

	cases := []struct {
		path string
		want int
	}{
		{"/", http.StatusOK},
		{"/login", http.StatusOK},
		{"/admin/groups", http.StatusOK},
		{"/group/overview", http.StatusOK},
		{"/api/nonexistent", http.StatusNotFound},
		{"/healthz", http.StatusOK},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s: status=%d want %d", c.path, rec.Code, c.want)
		}
		if c.want == http.StatusOK && c.path != "/healthz" {
			if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
				t.Errorf("%s: Content-Type=%q，应为 HTML", c.path, ct)
			}
		}
	}
}
