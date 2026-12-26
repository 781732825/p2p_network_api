package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"p2p/pkg/wire"
)

// TestEnsureGroupSendsProtocolVersion 回归测试：/api/group/exists 必须走
// apiHTTP（含 protoRoundTripper），携带 X-Protocol-Version 头，与
// /api/security 等管理接口保持一致；旧版曾用独立 http.Client 漏掉该头。
func TestEnsureGroupSendsProtocolVersion(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Protocol-Version")
		_, _ = w.Write([]byte(`{"group":"g","allowed":true,"registered":true}`))
	}))
	defer srv.Close()

	n := &Node{cfg: Config{TrackerURL: srv.URL}}
	if err := n.EnsureGroup("g"); err != nil {
		t.Fatalf("已登记群组应放行: %v", err)
	}
	want := strconv.FormatUint(uint64(wire.ProtocolVersion), 10)
	if got != want {
		t.Fatalf("X-Protocol-Version = %q, want %q", got, want)
	}
}

// TestTrackerURLIPv6 回归测试：IPv6 字面量地址（含 [::1]:9000 与裸 ::1）
// 不得被按首个 ':' 截断，否则生成 http://[:9100 这样的非法 URL。
func TestTrackerURLIPv6(t *testing.T) {
	cases := []struct{ server, want string }{
		{"[::1]:9000", "http://[::1]:9100"},
		{"::1", "http://[::1]:9100"},
		{"10.0.0.1:9000", "http://10.0.0.1:9100"},
		{"p2p.example.com", "http://p2p.example.com:9100"},
	}
	for _, tc := range cases {
		n := &Node{cfg: Config{Server: tc.server}}
		if got := n.trackerURL(); got != tc.want {
			t.Errorf("Server=%q: trackerURL()=%q, want %q", tc.server, got, tc.want)
		}
	}
}
