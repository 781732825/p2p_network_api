package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"p2p/pkg/server"
	"p2p/pkg/swarm"
)

// 准入控制：群组必须已创建才能加入。
//
// 此前 setPresence 接受任意字符串，任何人都能宣称属于一个不存在的群组，
// 管理台的群组成员视图因此没有可信来源。这条测试把"拒绝未登记群组"钉死。

// startStrictServer 启动一个 enforce_group_exist=true 的服务器（默认行为）。
func startStrictServer(t *testing.T, extra map[string]any) (udpAddr, webBase string, srv *server.Server) {
	t.Helper()
	udpPort := int(32000 + testPortCounter*4)
	testPortCounter++
	webPort := udpPort + 2

	cfg := map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true,
		"enforce_group_exist": true,
	}
	for k, v := range extra {
		cfg[k] = v
	}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	ready := make(chan int, 1)
	inst := make(chan *server.Server, 1)
	go func() {
		_ = server.Run(server.Config{
			Port: udpPort, ConfigPath: cfgPath,
			Ready:    func(p int) { ready <- p },
			Instance: func(s *server.Server) { inst <- s },
			Logf:     func(string, ...any) {},
		})
	}()
	select {
	case p := <-ready:
		udpAddr = "127.0.0.1:" + itoa(p)
		webBase = "http://127.0.0.1:" + itoa(webPort)
		testTrackerURLs.Store(udpAddr, webBase)
	case <-time.After(5 * time.Second):
		t.Fatal("服务器启动超时")
	}
	select {
	case s := <-inst:
		srv = s
	case <-time.After(time.Second):
	}
	t.Cleanup(func() {
		if srv != nil {
			srv.Close()
		}
	})
	return udpAddr, webBase, srv
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// fetchCaptcha 取一道验证码题并解出答案（测试辅助）。
func fetchCaptcha(t *testing.T, webBase string) (challenge string, answer int) {
	t.Helper()
	resp, err := http.Get(webBase + "/api/group/captcha")
	if err != nil {
		t.Fatalf("取验证码失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Challenge string `json:"challenge"`
		Question  string `json:"question"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解析验证码响应: %v", err)
	}
	if out.Challenge == "" || out.Question == "" {
		t.Fatalf("验证码响应不完整: %+v", out)
	}
	// 题目形如 "37 + 58 = ?"
	q := strings.TrimSuffix(strings.TrimSpace(out.Question), "= ?")
	var a, b int
	var op string
	if _, err := fmt.Sscanf(strings.TrimSpace(q), "%d %s %d", &a, &op, &b); err != nil {
		t.Fatalf("解析题目 %q: %v", out.Question, err)
	}
	if op == "+" {
		return out.Challenge, a + b
	}
	return out.Challenge, a - b
}

// createGroup 通过 HTTP 创建群组，返回管理密码与安全密码。
//
// 公开创建端点要求人机校验（验证码），所以这里先取题再提交答案。
func createGroup(t *testing.T, webBase, name string) (admin, security string) {
	t.Helper()
	challenge, answer := fetchCaptcha(t, webBase)
	body, _ := json.Marshal(map[string]any{
		"name": name, "note": "测试群组",
		"captcha_id": challenge, "captcha_answer": answer,
	})
	resp, err := http.Post(webBase+"/api/group/create", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("创建群组请求失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Admin    string `json:"admin_password"`
		Security string `json:"security_password"`
		Error    string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("创建群组失败 status=%d error=%s", resp.StatusCode, out.Error)
	}
	if out.Admin == "" || out.Security == "" {
		t.Fatalf("创建群组应返回管理密码与安全密码，实际 admin=%q security=%q", out.Admin, out.Security)
	}
	return out.Admin, out.Security
}

// TestJoinRejectsUnknownGroup 未创建的群组不允许加入。
func TestJoinRejectsUnknownGroup(t *testing.T) {
	srv, webBase, _ := startStrictServer(t, nil)
	n := newNode(t, srv, "joiner")
	defer n.Close()

	// 未创建就申报归属：必须被拒绝
	tc := swarm.NewTrackerClient(webBase, "never-created")
	err := tc.Presence(n.ID(), "never-created")
	if err == nil {
		t.Fatal("未登记的群组必须拒绝加入，实际成功了")
	}
	if !strings.Contains(err.Error(), "403") && !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("拒绝原因应为群组未登记，实际: %v", err)
	}

	// 创建后应可加入
	createGroup(t, webBase, "now-exists")
	tc2 := swarm.NewTrackerClient(webBase, "now-exists")
	if err := tc2.Presence(n.ID(), "now-exists"); err != nil {
		t.Fatalf("已创建群组应允许加入: %v", err)
	}
}

// TestWhitelistGroupBypassesCreate 白名单中的群组视为已登记。
//
// 这是升级兼容的关键：存量部署把群组写在 swarm_group_keys 里，
// 若强制要求 SQLite 里也有记录，升级瞬间全体客户端都会掉线。
func TestWhitelistGroupBypassesCreate(t *testing.T) {
	srv, webBase, _ := startStrictServer(t, map[string]any{
		"swarm_group_keys": []string{"legacy-whitelist"},
	})
	n := newNode(t, srv, "legacy-client")
	defer n.Close()

	tc := swarm.NewTrackerClient(webBase, "legacy-whitelist")
	if err := tc.Presence(n.ID(), "legacy-whitelist"); err != nil {
		t.Fatalf("白名单群组应无需创建即可加入: %v", err)
	}
}

// TestEnforceOffRestoresOldBehavior 关闭开关后回到旧行为（任意群组名可用）。
func TestEnforceOffRestoresOldBehavior(t *testing.T) {
	srv, webBase, _ := startStrictServer(t, map[string]any{
		"enforce_group_exist": false,
	})
	n := newNode(t, srv, "open-client")
	defer n.Close()

	tc := swarm.NewTrackerClient(webBase, "anything-goes")
	if err := tc.Presence(n.ID(), "anything-goes"); err != nil {
		t.Fatalf("关闭强制校验后任意群组名都应可用: %v", err)
	}
}

// TestShareRejectsUnknownGroup 登记共享（做种）同样受准入约束。
//
// 只拦 presence 是不够的：share 会直接把文件登记进 tracker，
// 若那里不校验，就能用虚构群组名往 tracker 灌数据。
func TestShareRejectsUnknownGroup(t *testing.T) {
	srv, _, _ := startStrictServer(t, nil)
	n := newNode(t, srv, "sharer")
	defer n.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "payload.bin")
	if err := os.WriteFile(path, []byte("hello swarm"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := n.ShareFile("", "group-that-does-not-exist", path)
	if err == nil {
		t.Fatal("向未登记群组登记共享必须失败")
	}
	if !errors.Is(err, ErrGroupNotRegistered) && !strings.Contains(err.Error(), "403") {
		t.Fatalf("拒绝原因应为群组未登记，实际: %v", err)
	}
}
