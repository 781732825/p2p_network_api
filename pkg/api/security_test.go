package api

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"p2p/pkg/secure"
	"p2p/pkg/server"
	"p2p/pkg/wire"
)

// ───── 信令安全全自动适配 ─────
// 服务器开启 sig_secure 后，客户端不设置任何 API 密钥即可完成注册/登录：
// 密钥经 /api/security 自动获取；HTTP 不可达时由信令 SEC 错误应答兜底下发；
// 时钟偏差由服务器时间自动校正。全程对调用方无感。

func startSecureServer(t *testing.T, secret string) (udp, web string) {
	t.Helper()
	udpPort := int(23000 + atomic.AddInt32(&testPortCounter, 1)*4)
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true, "enforce_group_exist": false,
		"sig_secure": true, "sig_replay": true, "sig_replay_min": 1440, "api_secret": secret,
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
		return fmt.Sprintf("127.0.0.1:%d", p), fmt.Sprintf("http://127.0.0.1:%d", webPort)
	case <-time.After(5 * time.Second):
		t.Fatal("server start timeout")
	}
	return "", ""
}

// TestAutoSecurityFromHTTP 服务器开启 sig_secure：客户端零配置（不设密钥）
// 启动即成功——密钥从 /api/security 自动获取。
func TestAutoSecurityFromHTTP(t *testing.T) {
	srv, web := startSecureServer(t, "sechttp1")
	n, err := StartNode(Config{
		Server: srv, TrackerURL: web, Name: "auto-http",
		DownloadDir: t.TempDir(),
		LocalPort:   nextNodePort(),
		Logf:        func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("无密钥启动失败（应自动获取）: %v", err)
	}
	defer n.Close()
	if n.ID() == 0 {
		t.Fatal("未获得 ID")
	}
}

// TestAutoSecurityFromSECError HTTP 管理端口不可达时，密钥由信令 SEC 错误应答
// 自动下发（注册请求先被拒一次，客户端自动设置密钥并重试成功）。
func TestAutoSecurityFromSECError(t *testing.T) {
	srv, _ := startSecureServer(t, "secudp01")
	n, err := StartNode(Config{
		Server: srv,
		// 指向不存在的端口：HTTP 自动获取失败，走 UDP SEC 兜底
		TrackerURL:  "http://127.0.0.1:1",
		Name:        "auto-sec",
		DownloadDir: t.TempDir(),
		LocalPort:   nextNodePort(),
		Logf:        func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("SEC 兜底自适应失败: %v", err)
	}
	defer n.Close()
	if n.ID() == 0 {
		t.Fatal("未获得 ID")
	}
}

// TestStaleTimestampGetsSECReply 用正确密钥但过期时间戳（48 小时前）发送信令帧：
// 服务器应回 "SEC:密钥|窗口|服务器时间"（而非静默丢弃），客户端据此自动校时重试。
func TestStaleTimestampGetsSECReply(t *testing.T) {
	secret := "secstale1"
	srv, _ := startSecureServer(t, secret)
	raddr, err := net.ResolveUDPAddr("udp", srv)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	old := time.Now().Add(-48 * time.Hour).Unix()
	// LOGIN_REQ 完整格式：id + ts + sig(64) + nat + 候选列表（候选 0 个 = u8 计数 0）
	login := wire.NewBuf(80).U32(999).U64(uint64(old)).Raw(secure.RandomBytes(64)).U8(0).Bytes()
	sealed := wire.SealSign(login, secret, old, secure.RandomBytes(16))
	frame := wire.SignFrame{ReqID: 777, Type: wire.SigLoginReq, Payload: sealed}
	pkt := make([]byte, 0, wire.HeaderSz+wire.SignFrameHdr+len(sealed))
	pkt = pkt[:wire.HeaderSz]
	wire.PutHeader(pkt, wire.TypeSignaling)
	pkt = append(pkt, wire.MarshalSign(&frame, nil)...)
	if _, err := conn.Write(pkt); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	nr, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("未收到过期时间戳的 SEC 应答: %v", err)
	}
	sf, err := wire.UnmarshalSign(buf[wire.HeaderSz:nr])
	if err != nil {
		t.Fatal(err)
	}
	msg := wire.NewRd(sf.Payload).Str()
	parts := strings.SplitN(strings.TrimPrefix(msg, "SEC:"), "|", 3)
	if !strings.HasPrefix(msg, "SEC:") || len(parts) != 3 || parts[0] != secret {
		t.Fatalf("SEC 应答格式不符（应为 密钥|窗口|服务器时间）: %q", msg)
	}
	serverNow, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		t.Fatalf("SEC 应答缺少服务器时间: %q", msg)
	}
	if diff := serverNow - time.Now().Unix(); diff < -10 || diff > 10 {
		t.Fatalf("SEC 应答中的服务器时间偏差过大: %d", diff)
	}
}
