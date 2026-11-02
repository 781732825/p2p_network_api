package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"p2p/pkg/server"
)

// 自动更新场景的数据来源：一次 GroupMembers 调用就要能拿到
// 「该群组有哪些文件、各自 sha256 / 大小 / 做种人数」。
// 服务端 /api/group 早已返回 files[]，此前客户端把它丢掉了，
// 导致调用方只能自己拼 /api/group 才能判断"有没有新版本"。
func TestGroupMembersReturnsFiles(t *testing.T) {
	// 必须用开启 web 的服务器：/api/group 是 HTTP 端点，
	// startServer 默认 WebDisabled=true，会让这里 404。
	srv := startWebServer(t, "app-release")
	dir := t.TempDir()

	n := newNode(t, srv, "seeder")
	defer n.Close()
	n.SetSwarmGroupKeys([]string{"app-release"})

	data := []byte("release v2.3.1 payload")
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])

	// 作者端：写入文件并登记为群组共享（等价于"作者发布更新包并做种"）
	out := filepath.Join(dir, "client-v2.3.1.bin")
	if err := os.WriteFile(out, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := n.ShareFile("https://example.com/client-v2.3.1.bin", "app-release", out); err != nil {
		t.Fatalf("ShareFile: %v", err)
	}

	var raw []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		raw, err = n.GroupMembers("app-release", 1, 100)
		if err == nil {
			var probe struct {
				Files []struct {
					SHA256 string `json:"sha256"`
				} `json:"files"`
			}
			if json.Unmarshal(raw, &probe) == nil && len(probe.Files) > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("GroupMembers 未返回 files，原始: %s", raw)
		}
		time.Sleep(100 * time.Millisecond)
	}

	var gr struct {
		Group      string `json:"group"`
		FilesTotal int    `json:"files_total"`
		Files      []struct {
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
			Peers  int    `json:"peers"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &gr); err != nil {
		t.Fatalf("解析返回 JSON: %v\n原始: %s", err, raw)
	}
	t.Logf("group=%s files_total=%d", gr.Group, gr.FilesTotal)

	if len(gr.Files) == 0 {
		t.Fatalf("GroupMembers 应返回 files（自动更新据此判断版本），实际为空。原始: %s", raw)
	}
	var found bool
	for _, f := range gr.Files {
		t.Logf("  文件: name=%q sha256=%s size=%d peers=%d", f.Name, f.SHA256, f.Size, f.Peers)
		if f.SHA256 == sumHex {
			found = true
			if f.Size != int64(len(data)) {
				t.Errorf("size 不符: got %d want %d", f.Size, len(data))
			}
		}
	}
	if !found {
		t.Fatalf("返回的 files 中未找到刚共享的文件（sha256=%s）", sumHex)
	}
}

// startWebServer 启动带 Web 管理端口的服务器并返回 UDP 信令地址，
// 供 /api/group 这类 HTTP 端点使用（startServer 固定 WebDisabled=true）。
func startWebServer(t *testing.T, groupKeys ...string) string {
	t.Helper()
	udpPort := int(31000 + testPortCounter*4)
	testPortCounter++
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true, "enforce_group_exist": false,
		"swarm_group_keys": groupKeys,
	})
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int, 1)
	inst := make(chan *server.Server, 1)
	go func() {
		_ = server.Run(server.Config{
			Instance: func(s *server.Server) { inst <- s },
			Port:     udpPort, ConfigPath: cfgPath,
			Ready: func(p int) { ready <- p },
			Logf:  func(string, ...any) {},
		})
	}()
	select {
	case p := <-ready:
		srv := fmt.Sprintf("127.0.0.1:%d", p)
		testTrackerURLs.Store(srv, fmt.Sprintf("http://127.0.0.1:%d", webPort))
		t.Cleanup(func() {
			select {
			case s := <-inst:
				s.Close() // 释放 SQLite 句柄，否则 Windows 上 TempDir 无法清理
			case <-time.After(time.Second):
			}
		})
		return srv
	case <-time.After(5 * time.Second):
		t.Fatal("web server start timeout")
		return ""
	}
}
