package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// 回归：管理台 ~20 条 /api/* 路由此前仅 2 条有 HTTP 级鉴权验证。
// 本测试用真实路由表逐条断言：无 token 一律 401，杜绝新端点漏挂 auth。
func TestWebRoutesRequireAuth(t *testing.T) {
	fc := defaultConfig()
	s := newOpsTestServer(fc)

	mux := http.NewServeMux()
	s.mountWebRoutes(mux)

	// 公开端点：登录、群组查询、安全参数协商（设计如此，不走 auth）——
	// 不在受保护清单内
	protected := []string{
		"/api/overview", "/api/devices", "/api/device/delete", "/api/device/kick",
		"/api/device/unban", "/api/events", "/api/metrics", "/api/p2p-stats",
		"/api/swarm/files", "/api/swarm/delete", "/api/swarm/clear",
		"/api/config", "/api/config/save", "/api/cleanup", "/api/restart",
		// 系统管理员群组端点
		"/api/admin/groups", "/api/admin/group/disable", "/api/admin/group/enable",
		"/api/admin/group/delete", "/api/admin/group/reset-password", "/api/admin/group/note",
	}
	// 覆盖 /api/swarm/* 的 tracker 端点（GET 侧需登录态接口；这里验证
	// 需要注册设备身份的写路径与查询路径在无凭据时的表现由 swarm 层把关，
	// 管理面路由全部必须 401）
	for _, path := range protected {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			req := httptest.NewRequest(method, path, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s: status=%d, want 401（管理面端点漏挂鉴权）", method, path, rec.Code)
			}
		}
	}
	// 公开 GET 端点必须可达（非 401）；/api/login 的 GET 本身即密码错误 401，
	// 不在此列
	for _, path := range []string{"/api/group", "/api/security"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusUnauthorized {
			t.Errorf("%s: 公开端点不应要求鉴权", path)
		}
	}
}
