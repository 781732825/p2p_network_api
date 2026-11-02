package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// EnsureGroup 的判定逻辑测试。
//
// 关键契约：只有在服务器**明确**回答"不可加入"时才返回 ErrGroupNotRegistered；
// 网络故障、5xx、旧版本无该端点等"无法判定"的情形必须放行，
// 否则一次网络抖动会让客户端误报"群组不存在"。

func ensureGroupAgainst(t *testing.T, handler http.HandlerFunc) error {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	n := &Node{cfg: Config{TrackerURL: srv.URL}}
	return n.EnsureGroup("test-group")
}

func TestEnsureGroupAllowsWhenRegistered(t *testing.T) {
	err := ensureGroupAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"group":"test-group","allowed":true,"registered":true}`))
	})
	if err != nil {
		t.Fatalf("已登记群组应放行: %v", err)
	}
}

func TestEnsureGroupRejectsWhenNotAllowed(t *testing.T) {
	err := ensureGroupAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"group":"test-group","allowed":false,"registered":false}`))
	})
	if !errors.Is(err, ErrGroupNotRegistered) {
		t.Fatalf("未登记群组应拒绝，实际: %v", err)
	}
}

// 旧版服务端没有该端点：必须放行，不能误报。
func TestEnsureGroupFailsOpenOn404(t *testing.T) {
	err := ensureGroupAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	if err != nil {
		t.Fatalf("端点不存在时应放行（由服务端最终裁决），实际: %v", err)
	}
}

// 服务器 5xx：无法判定，放行。
func TestEnsureGroupFailsOpenOn500(t *testing.T) {
	err := ensureGroupAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	if err != nil {
		t.Fatalf("服务端 5xx 时应放行，实际: %v", err)
	}
}

// 响应体损坏：无法判定，放行。
func TestEnsureGroupFailsOpenOnBadJSON(t *testing.T) {
	err := ensureGroupAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json at all`))
	})
	if err != nil {
		t.Fatalf("响应不可解析时应放行，实际: %v", err)
	}
}

// 显式 403：明确拒绝。
func TestEnsureGroupRejectsOn403(t *testing.T) {
	err := ensureGroupAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
	})
	if !errors.Is(err, ErrGroupNotRegistered) {
		t.Fatalf("403 应判定为未登记，实际: %v", err)
	}
}

// 空群组名直接报错（不发请求）。
func TestEnsureGroupRejectsEmpty(t *testing.T) {
	n := &Node{cfg: Config{TrackerURL: "http://127.0.0.1:1"}}
	if err := n.EnsureGroup(""); err == nil {
		t.Fatal("空群组名应报错")
	}
	if err := n.EnsureGroup("   "); err == nil {
		t.Fatal("空白群组名应报错")
	}
}

// TestTrackerBaseOverride 显式指定 tracker 地址时不做端口猜测。
//
// 服务器 web_port 未必是默认 9100，注册响应里也没有该字段（协议 v1）。
// 猜错端口会让群组管理命令连到不存在的地址，错误信息还指向一个
// 与真实部署无关的端口，很难排查。
func TestTrackerBaseOverride(t *testing.T) {
	n := &Node{cfg: Config{Server: "10.0.0.1:9000"}}
	if got := n.TrackerBase(); got != "http://10.0.0.1:9100" {
		t.Fatalf("未指定时应回落到约定端口，实际 %q", got)
	}

	n.SetTrackerURL("https://p2p.example.com:8443/")
	if got := n.TrackerBase(); got != "https://p2p.example.com:8443" {
		t.Fatalf("SetTrackerURL 应去除尾部斜杠并生效，实际 %q", got)
	}

	// 空值不应清空既有配置
	n.SetTrackerURL("   ")
	if got := n.TrackerBase(); got != "https://p2p.example.com:8443" {
		t.Fatalf("空值应被忽略，实际 %q", got)
	}
}
