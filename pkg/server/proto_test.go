package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"p2p/pkg/wire"
)

// protoGuard 的四条契约：低于门槛 426、等于/高于通过、缺失视为 0、豁免端点不受影响。
func TestProtoGuardHTTP(t *testing.T) {
	fc := defaultConfig()
	fc.MinAPIVer = 2
	fc.MinVerMsg = ""
	s := newOpsTestServer(fc)

	handler := s.protoGuard(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	cases := []struct {
		name  string
		proto string // 空 = 不设置头
		want  int
	}{
		{"低于门槛", "1", http.StatusUpgradeRequired},
		{"缺失头视为0", "", http.StatusUpgradeRequired},
		{"等于门槛", "2", http.StatusOK},
		{"高于门槛", "3", http.StatusOK},
		{"非法值视为0", "abc", http.StatusUpgradeRequired},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/swarm/register", nil)
			if c.proto != "" {
				req.Header.Set("X-Protocol-Version", c.proto)
			}
			rec := httptest.NewRecorder()
			handler(rec, req)
			if rec.Code != c.want {
				t.Fatalf("状态码 %d want %d，body=%s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

// 拒绝时必须返回 426（不是 403：语义是"需要升级"，且不能触发前端的 401 清凭据逻辑）。
func TestProtoGuardUses426AndCarriesNumbers(t *testing.T) {
	fc := defaultConfig()
	fc.MinAPIVer = 5
	fc.MinVerMsg = ""
	s := newOpsTestServer(fc)

	req := httptest.NewRequest(http.MethodPost, "/swarm/register", nil)
	req.Header.Set("X-Protocol-Version", "2")
	rec := httptest.NewRecorder()
	s.protoGuard(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("不应进入处理函数")
	})(rec, req)

	if rec.Code != http.StatusUpgradeRequired {
		t.Fatalf("应为 426，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"最低接入通信协议的版本是:5", "当前通信协议版本是:2"} {
		if !strings.Contains(body, want) {
			t.Errorf("响应体缺少 %q，实际 %s", want, body)
		}
	}
}

// min=0 时（初始发布默认值）任何请求都必须通过，包括完全不发头的。
func TestProtoGuardDisabledWhenMinZero(t *testing.T) {
	fc := defaultConfig()
	fc.MinAPIVer = 0
	s := newOpsTestServer(fc)

	for _, proto := range []string{"", "0", "1", "999"} {
		req := httptest.NewRequest(http.MethodPost, "/swarm/register", nil)
		if proto != "" {
			req.Header.Set("X-Protocol-Version", proto)
		}
		rec := httptest.NewRecorder()
		s.protoGuard(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("proto=%q min=0 应通过，实际 %d", proto, rec.Code)
		}
	}
}

// 读端点必须豁免：只读查询不产生持久副作用，拒绝它们只会让老客户端的
// "查看"功能一起失效，却不减少任何风险。
func TestSwarmReadEndpointsExemptFromProtoGuard(t *testing.T) {
	fc := defaultConfig()
	fc.MinAPIVer = 99 // 高到必然拒绝一切声明的版本
	s := newOpsTestServer(fc)

	mux := http.NewServeMux()
	s.mountSwarmEndpoints(mux)

	for _, path := range []string{"/swarm/peers", "/swarm/manifest"} {
		req := httptest.NewRequest(http.MethodGet, path+"?file_key=abc", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusUpgradeRequired {
			t.Errorf("%s 应豁免版本门槛，实际被拒（426）", path)
		}
	}
}

// 写端点必须受版本门槛约束。
func TestSwarmWriteEndpointsEnforceProtoGuard(t *testing.T) {
	fc := defaultConfig()
	fc.MinAPIVer = 99
	fc.MinVerMsg = ""
	s := newOpsTestServer(fc)

	mux := http.NewServeMux()
	s.mountSwarmEndpoints(mux)

	for _, path := range []string{"/swarm/register", "/swarm/announce", "/swarm/presence", "/swarm/credit"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.Header.Set("X-Protocol-Version", "1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUpgradeRequired {
			t.Errorf("%s 应被版本门槛拒绝（426），实际 %d", path, rec.Code)
		}
	}
}

// /api/security 必须豁免且返回 proto/min_proto：客户端靠它做反向版本校验。
// 若它自己被门槛挡住，老客户端连"询问版本"的门都进不去，形成死锁。
func TestSecurityEndpointExemptAndReportsProto(t *testing.T) {
	fc := defaultConfig()
	fc.MinAPIVer = 99
	s := newOpsTestServer(fc)

	mux := http.NewServeMux()
	s.mountWebRoutes(mux)

	req := httptest.NewRequest(http.MethodGet, "/api/security", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code == http.StatusUpgradeRequired {
		t.Fatal("/api/security 必须豁免版本门槛")
	}
	body := rec.Body.String()
	for _, want := range []string{`"proto":1`, `"min_proto":99`} {
		if !strings.Contains(body, want) {
			t.Errorf("响应体缺少 %q，实际 %s", want, body)
		}
	}
	_ = wire.ProtocolVersion
}
