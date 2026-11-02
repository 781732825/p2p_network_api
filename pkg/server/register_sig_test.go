package server

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

var regSigTestPort int32 = 28800

// startSigTestServer 启动真实信令服务器（禁用 Web 台避免端口冲突），返回 UDP 地址。
func startSigTestServer(t *testing.T) *net.UDPAddr {
	t.Helper()
	udpPort := 28900 + int(atomic.AddInt32(&regSigTestPort, 1))
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg, _ := json.Marshal(map[string]any{
		"port": udpPort, "web_enabled": false, "upload_reset_days": 0,
	})
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int, 1)
	inst := make(chan *Server, 1)
	go func() {
		_ = Run(Config{
			Port: udpPort, ConfigPath: cfgPath,
			Ready:    func(p int) { ready <- p },
			Instance: func(s *Server) { inst <- s },
			Logf:     func(string, ...any) {},
		})
	}()
	select {
	case p := <-ready:
		// 必须关闭：群组库句柄不释放时 Windows 上 TempDir 清理失败
		t.Cleanup(func() {
			select {
			case s := <-inst:
				s.Close()
			case <-time.After(time.Second):
			}
		})
		return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p}
	case <-time.After(5 * time.Second):
		t.Fatal("server start timeout")
		return nil
	}
}

// sendRegister 向服务器发送一帧注册请求并解析应答（errText/id）。
func sendRegister(t *testing.T, conn *net.UDPConn, dst *net.UDPAddr, payload []byte) (string, uint32) {
	t.Helper()
	frame := wire.SignFrame{ReqID: 1, Type: wire.SigRegisterReq, Payload: payload}
	pkt := make([]byte, wire.HeaderSz)
	wire.PutHeader(pkt, wire.TypeSignaling)
	pkt = append(pkt, wire.MarshalSign(&frame, nil)...)
	if _, err := conn.WriteToUDP(pkt, dst); err != nil {
		t.Fatalf("send register: %v", err)
	}
	buf := make([]byte, 2048)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, _, err := conn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("read register rsp: %v", err)
	}
	if typ, err := wire.ParseHeader(buf[:n]); err != nil || typ != wire.TypeSignaling {
		t.Fatalf("bad rsp header: typ=%d err=%v", typ, err)
	}
	sf, err := wire.UnmarshalSign(buf[wire.HeaderSz:n])
	if err != nil || sf.Type != wire.SigRegisterRsp {
		t.Fatalf("bad rsp frame: %v type=%d", err, sf.Type)
	}
	r := wire.NewRd(sf.Payload)
	msg := r.Str()
	var id uint32
	// 错误应答（errPayload）只有错误文本无 ID 字段
	if r.Err() == nil && r.Remaining() >= 4 {
		id = r.U32()
	}
	if r.Err() != nil {
		t.Fatalf("bad rsp payload: %v", r.Err())
	}
	return msg, id
}

// TestRegisterRequiresSignature 注册必须携带合法 Ed25519 签名：
// 冒用他人公钥覆盖 KeyHash（授权 DoS）在无签名/坏签名时被拒绝；
// 合法签名（含换 KEY 场景的 keyHash 变更）放行且 ID 不变；
// 篡改载荷与签名不符被拒绝。
func TestRegisterRequiresSignature(t *testing.T) {
	dst := startSigTestServer(t)
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	pub, priv := secure.GenerateSigningKeypair()
	salt := secure.RandomBytes(16)
	keyHash := secure.KeyProofHash("key-one", salt)
	otherHash := secure.KeyProofHash("attacker-key", salt)
	name := "sig-test-device"

	build := func(kh []byte, sig []byte) []byte {
		return wire.NewBuf(224).Raw(pub).Raw(salt).Raw(kh).Str(name).Str("").
			U32(wire.APIVersion).Str("linux").Str("amd64").Str("test").Raw(sig).Bytes()
	}

	// 1. 首次注册无签名：拒绝（签名是注册协议的一部分，不是可选项）
	msg, id := sendRegister(t, conn, dst, build(keyHash, nil))
	if msg == "" {
		t.Fatal("unsigned register must be rejected")
	}
	if id != 0 {
		t.Fatalf("unsigned register must not return id, got %d", id)
	}

	// 2. 合法签名首次注册放行
	sig := secure.RegisterSig(priv, pub, salt, keyHash, name, "")
	msg, firstID := sendRegister(t, conn, dst, build(keyHash, sig))
	if msg != "" || firstID == 0 {
		t.Fatalf("signed register should pass: msg=%q id=%d", msg, firstID)
	}

	// 3. 合法签名重注册（keyHash 变更 = RotateKey 场景）放行，ID 不变
	newSig := secure.RegisterSig(priv, pub, salt, otherHash, name, "")
	msg, id = sendRegister(t, conn, dst, build(otherHash, newSig))
	if msg != "" {
		t.Fatalf("signed re-register should pass: %q", msg)
	}
	if id != firstID {
		t.Fatalf("re-register must keep ID: got %d want %d", id, firstID)
	}

	// 4. 签名与载荷不符（篡改 keyHash 后重放原签名）：拒绝
	msg, _ = sendRegister(t, conn, dst, build(keyHash, newSig))
	if msg == "" {
		t.Fatal("tampered payload with stale signature must be rejected")
	}

	// 5. 签名长度畸形：拒绝
	pub2, _ := secure.GenerateSigningKeypair()
	bad := wire.NewBuf(224).Raw(pub2).Raw(salt).Raw(keyHash).Str(name).Str("").
		U32(wire.APIVersion).Str("linux").Str("amd64").Str("test").Raw(secure.RandomBytes(32)).Bytes()
	if msg, _ = sendRegister(t, conn, dst, bad); msg == "" {
		t.Fatal("malformed signature length must be rejected")
	}
}
