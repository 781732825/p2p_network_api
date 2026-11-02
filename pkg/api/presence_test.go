package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"p2p/pkg/server"
)

// TestGroupPresenceImmediate 设置群组密钥后，管理台设备表应立即显示所属群组
// （presence 申报，无需先做 P2P 共享/下载）。
func TestGroupPresenceImmediate(t *testing.T) {
	// 服务器：web 开启 + 群组密钥白名单 ["grpxyz"]
	udpPort := int(25000 + testPortCounter*4)
	testPortCounter++
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true, "enforce_group_exist": false,
		"swarm_group_keys": []string{"grpxyz"},
	})
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int, 1)
	inst := make(chan *server.Server, 1)
	go func() {
		_ = server.Run(server.Config{
			Instance:   func(s *server.Server) { inst <- s },
			Port:       udpPort,
			ConfigPath: cfgPath,
			Ready:      func(p int) { ready <- p },
			Logf:       func(string, ...any) {},
		})
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("server start timeout")
	}
	t.Cleanup(func() {
		select {
		case s := <-inst:
			s.Close() // 释放 SQLite 等资源，否则 Windows 上 TempDir 无法清理
		case <-time.After(time.Second):
		}
	})

	n, err := StartNode(Config{
		Server:      fmt.Sprintf("127.0.0.1:%d", udpPort),
		TrackerURL:  fmt.Sprintf("http://127.0.0.1:%d", webPort),
		Name:        "presence-node",
		DownloadDir: t.TempDir(),
		LocalPort:   nextNodePort(),
		Logf:        func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("start node: %v", err)
	}
	defer n.Close()

	// 设置群组密钥 → 触发 presence 申报
	n.SetSwarmGroupKeys([]string{"grpxyz"})

	// 登录管理台并轮询 /api/devices，群组应很快出现（异步上报）
	token := webLogin(t, webPort)
	deadline := time.Now().Add(5 * time.Second)
	for {
		groups := deviceGroups(t, webPort, token, n.ID())
		if len(groups) > 0 {
			if groups[0] != "grpxyz" {
				t.Fatalf("群组名不符: %v", groups)
			}
			return // 通过：设置群组后立即可见
		}
		if time.Now().After(deadline) {
			t.Fatalf("设置群组密钥后管理台未显示所属群组（presence 申报失败）")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func webLogin(t *testing.T, webPort int) string {
	t.Helper()
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/api/login", webPort),
		"application/json", strings.NewReader(`{"password":"admin123"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Token == "" {
		t.Fatalf("login failed: %v", err)
	}
	return out.Token
}

func deviceGroups(t *testing.T, webPort int, token string, nodeID uint32) []string {
	t.Helper()
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/api/devices", webPort), nil)
	req.Header.Set("X-Auth-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var devs []struct {
		ID     uint32   `json:"id"`
		Groups []string `json:"groups"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&devs); err != nil {
		t.Fatal(err)
	}
	for _, d := range devs {
		if d.ID == nodeID {
			return d.Groups
		}
	}
	return nil
}

// TestGroupMembersAPI GroupMembers 分页查询：返回成员 ID/名称/在线 + 总页数。
func TestGroupMembersAPI(t *testing.T) {
	udpPort := int(25000 + testPortCounter*4)
	testPortCounter++
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true, "enforce_group_exist": false,
		"swarm_group_keys": []string{"grpxyz"},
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
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("server start timeout")
	}
	t.Cleanup(func() {
		select {
		case s := <-inst:
			s.Close() // 释放 SQLite 等资源，否则 Windows 上 TempDir 无法清理
		case <-time.After(time.Second):
		}
	})

	n, err := StartNode(Config{
		Server:      fmt.Sprintf("127.0.0.1:%d", udpPort),
		TrackerURL:  fmt.Sprintf("http://127.0.0.1:%d", webPort),
		Name:        "gm-node",
		DownloadDir: t.TempDir(),
		LocalPort:   nextNodePort(),
		Logf:        func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("start node: %v", err)
	}
	defer n.Close()
	n.SetSwarmGroupKeys([]string{"grpxyz"})

	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := n.GroupMembers("grpxyz", 1, 100)
		if err == nil {
			var out struct {
				Group   string `json:"group"`
				Page    int    `json:"page"`
				Size    int    `json:"size"`
				Total   int    `json:"total"`
				Pages   int    `json:"pages"`
				Members []struct {
					ID     uint32 `json:"id"`
					Name   string `json:"name"`
					Online bool   `json:"online"`
				} `json:"members"`
			}
			if err := json.Unmarshal(data, &out); err != nil {
				t.Fatalf("bad json: %v (%s)", err, data)
			}
			if out.Total >= 1 && out.Pages >= 1 && len(out.Members) >= 1 {
				m := out.Members[0]
				if m.ID == n.ID() && m.Name == "gm-node" && m.Online {
					return // 通过：成员/页数/在线状态齐全
				}
				t.Logf("成员数据未就绪: %+v", out.Members)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("GroupMembers 未返回本节点成员")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestGroupPresenceOpenMode 开放模式（服务器未配置群组白名单）下，
// 设置群组密钥后设备表同样应立即显示该群组（组名取申报请求体）。
func TestGroupPresenceOpenMode(t *testing.T) {
	udpPort := int(25000 + testPortCounter*4)
	testPortCounter++
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true, "enforce_group_exist": false, // 无 swarm_group_keys = 开放模式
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
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("server start timeout")
	}
	t.Cleanup(func() {
		select {
		case s := <-inst:
			s.Close() // 释放 SQLite 等资源，否则 Windows 上 TempDir 无法清理
		case <-time.After(time.Second):
		}
	})

	n, err := StartNode(Config{
		Server:      fmt.Sprintf("127.0.0.1:%d", udpPort),
		TrackerURL:  fmt.Sprintf("http://127.0.0.1:%d", webPort),
		Name:        "open-node",
		DownloadDir: t.TempDir(),
		LocalPort:   nextNodePort(),
		Logf:        func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("start node: %v", err)
	}
	defer n.Close()
	n.SetSwarmGroupKeys([]string{"mygroup"})

	token := webLogin(t, webPort)
	deadline := time.Now().Add(5 * time.Second)
	for {
		groups := deviceGroups(t, webPort, token, n.ID())
		if len(groups) > 0 {
			if groups[0] != "mygroup" {
				t.Fatalf("开放模式群组名不符: %v", groups)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("开放模式下设置群组密钥后管理台未显示所属群组")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
