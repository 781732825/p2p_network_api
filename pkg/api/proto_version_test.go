package api

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"p2p/pkg/server"
)

// 服务器门槛为 2 时，协议版本为 1 的客户端必须注册失败，
// 且错误文案要能回答"我差多少"。
func TestServerRejectsLowProtoEndToEnd(t *testing.T) {
	srv := startServerProto(t, 2)
	dir := t.TempDir()
	_, err := StartNode(Config{
		Server: srv, Name: "low-a", DownloadDir: dir, LocalPort: nextNodePort(),
		Logf: func(string, ...any) {},
	})
	if err == nil {
		t.Fatal("服务器门槛=2、客户端 proto=1，注册应失败")
	}
	for _, want := range []string{"最低接入通信协议的版本是:2", "当前通信协议版本是:1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误缺少 %q，实际 %v", want, err)
		}
	}
}

// 客户端门槛高于服务器时，StartNode 必须明确失败并带上两个数字。
func TestClientRejectsLowServerProto(t *testing.T) {
	// 必须用 web 启用的服务器：反向校验依赖 /api/security。
	srv := startServerProto(t, 0) // 服务器 proto=1，门槛 0
	cfg := Config{Name: "picker", MinServerProto: 9}

	cfg.Server = srv
	cfg.DownloadDir = t.TempDir()
	cfg.LocalPort = nextNodePort()
	cfg.Logf = func(string, ...any) {}
	// 必须显式给 tracker 地址：默认推导是 host:9100，测试服务器用的是随机端口。
	// 反向版本校验依赖 /api/security，地址错了就静默跳过（serverProto=0）。
	if tr, ok := testTrackerURLs.Load(srv); ok {
		cfg.TrackerURL = tr.(string)
	}
	n, err := StartNode(cfg)
	if err == nil {
		n.Close()
		t.Fatal("服务器 proto=1 < 客户端要求 9，应失败")
	}
	msg := err.Error()
	for _, want := range []string{"版本是:9", "版本是:1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("错误缺少 %q，实际 %v", want, msg)
		}
	}
}

// 下限为 0（默认）时不得因版本拦截任何东西。
func TestClientDefaultMinServerProtoAllowsAnything(t *testing.T) {
	srv := startServer(t)
	n := newNode(t, srv, "nolimit")
	defer n.Close()
	if n.ID() == 0 {
		t.Fatal("默认配置下应正常注册")
	}
	_ = time.Now
}

// startServerProto 启动一个指定 min_api_version 的信令服务器。
func startServerProto(t *testing.T, minProto int) string {
	t.Helper()
	seq := atomic.AddInt32(&testPortCounter, 1)
	udpPort := int(26000 + seq*4)
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgData, _ := json.Marshal(map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true,
		"enforce_group_exist": false, "min_api_version": minProto,
	})
	if err := os.WriteFile(cfgPath, cfgData, 0o644); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int, 1)
	inst := make(chan *server.Server, 1)
	go func() {
		_ = server.Run(server.Config{
			Instance:   func(s *server.Server) { inst <- s },
			Port:       udpPort,
			ConfigPath: cfgPath,
			Logf:       func(string, ...any) {},
			Ready:      func(p int) { ready <- p },
		})
	}()
	select {
	case p := <-ready:
		srv := fmt.Sprintf("127.0.0.1:%d", p)
		testTrackerURLs.Store(srv, fmt.Sprintf("http://127.0.0.1:%d", webPort))
		t.Cleanup(func() {
			select {
			case s := <-inst:
				s.Close()
			case <-time.After(time.Second):
			}
		})
		return srv
	case <-time.After(5 * time.Second):
		t.Fatal("server start timeout")
	}
	return ""
}

// ServerProto 必须反映服务器声明的版本，供集成方做运行期决策。
func TestServerProtoAccessor(t *testing.T) {
	srv := startServerProto(t, 0)
	cfg := Config{Name: "probe", DownloadDir: t.TempDir(), LocalPort: nextNodePort()}
	cfg.Server = srv
	cfg.Logf = func(string, ...any) {}
	if tr, ok := testTrackerURLs.Load(srv); ok {
		cfg.TrackerURL = tr.(string)
	}
	n, err := StartNode(cfg)
	if err != nil {
		t.Fatalf("StartNode: %v", err)
	}
	defer n.Close()
	if got := n.ServerProto(); got != 1 {
		t.Errorf("ServerProto()=%d want 1", got)
	}
}
