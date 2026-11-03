package swarm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 426 必须把服务器的文案带出来，而不是只报状态码。
//
// 只报 "tracker /swarm/register: 426" 时，用户看到的是一个 HTTP 状态码，
// 而服务器的响应体里本来就写着门槛和当前版本——那是唯一能回答"我差多少"的信息。
func TestTrackerSurfaces426Message(t *testing.T) {
	const msg = "版本过低，最低接入通信协议的版本是:5，当前通信协议版本是:1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUpgradeRequired)
		_, _ = w.Write([]byte(`{"error":"` + msg + `"}`))
	}))
	defer srv.Close()

	c := NewTrackerClient(srv.URL, "")
	err := c.RegisterManifest(&Manifest{FileKey: "k", Size: 1, ChunkSize: 1})
	if err == nil {
		t.Fatal("426 应返回错误")
	}
	if !strings.Contains(err.Error(), msg) {
		t.Errorf("错误应包含服务器文案，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "最低接入通信协议的版本是:5") {
		t.Errorf("错误应含门槛数字，实际：%v", err)
	}
}

// 非 426 的错误仍走原来的状态码路径（不要吞掉状态码）。
func TestTrackerKeepsStatusCodeForOtherErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := NewTrackerClient(srv.URL, "")
	err := c.RegisterManifest(&Manifest{FileKey: "k", Size: 1, ChunkSize: 1})
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("应保留状态码 500，实际：%v", err)
	}
}

// 426 但响应体不是 JSON 时，不能 panic，退化为状态码。
func TestTracker426WithNonJSONBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUpgradeRequired)
		_, _ = w.Write([]byte("<html>upgrade</html>"))
	}))
	defer srv.Close()

	c := NewTrackerClient(srv.URL, "")
	err := c.RegisterManifest(&Manifest{FileKey: "k", Size: 1, ChunkSize: 1})
	if err == nil || !strings.Contains(err.Error(), "426") {
		t.Errorf("应退化为状态码 426，实际：%v", err)
	}
}
