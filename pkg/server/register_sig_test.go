package server

import (
	"encoding/json"
	"fmt"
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
		"port": udpPort, "web_enabled": false, "upload_reset": "none",
	})
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int, 1)
	go func() {
		_ = Run(Config{Port: udpPort, ConfigPath: cfgPath, Ready: func(p int) { ready <- p }, Logf: func(string, ...any) {}})
	}()
	select {
	case p := <-ready:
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

// TestRegisterReRegisterRequiresSignature 重注册必须证明私钥持有权：
// 冒用他人公钥覆盖 KeyHash（授权 DoS）在无签名时被拒绝；
// 合法签名（含换 KEY 场景的 keyHash 变更）放行；篡改载荷与签名不符被拒绝。
func TestRegisterReRegisterRequiresSignature(t *testing.T) {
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

	// 1. 首次注册（无签名，旧客户端引导路径）放行
	msg, firstID := sendRegister(t, conn, dst, build(keyHash, nil))
	if msg != "" || firstID == 0 {
		t.Fatalf("initial register should pass: msg=%q id=%d", msg, firstID)
	}

	// 2. 同公钥重注册无签名：拒绝（防冒用公钥覆盖 KeyHash）
	msg, _ = sendRegister(t, conn, dst, build(otherHash, nil))
	if msg == "" {
		t.Fatal("unsigned re-register with foreign keyHash must be rejected")
	}

	// 3. 合法签名重注册（keyHash 变更 = RotateKey 场景）放行，ID 不变
	sig := secure.RegisterSig(priv, pub, salt, otherHash, name, "")
	msg, id := sendRegister(t, conn, dst, build(otherHash, sig))
	if msg != "" {
		t.Fatalf("signed re-register should pass: %q", msg)
	}
	if id != firstID {
		t.Fatalf("re-register must keep ID: got %d want %d", id, firstID)
	}

	// 4. 签名与载荷不符（篡改 keyHash 后重放原签名）：拒绝
	msg, _ = sendRegister(t, conn, dst, build(keyHash, sig))
	if msg == "" {
		t.Fatal("tampered payload with stale signature must be rejected")
	}

	// 5. 新公钥注册携带无效签名：拒绝（畸形客户端）
	pub2, _ := secure.GenerateSigningKeypair()
	bad := wire.NewBuf(224).Raw(pub2).Raw(salt).Raw(keyHash).Str(name).Str("").
		U32(wire.APIVersion).Str("linux").Str("amd64").Str("test").Raw(secure.RandomBytes(64)).Bytes()
	if msg, _ := sendRegister(t, conn, dst, bad); msg == "" {
		t.Fatal("invalid signature on fresh register must be rejected")
	}
}

// TestSwarmRemoveReportsExistence remove 返回是否确有删除：
// 不存在的 key 不应产生"已删除"事件语义。
func TestSwarmRemoveReportsExistence(t *testing.T) {
	r := newSwarmRegistry()
	if r.remove("nonexistent") {
		t.Fatal("removing unknown key must report false")
	}
	key := fmt.Sprintf("%064x", 1)
	base := swarmManifestJSON{FileKey: key, Group: "g", URL: "http://x/a", Size: 10, ChunkSize: 10, ChunkHashes: []string{"hash"}}
	if err := r.registerManifestErr(base, "g"); err != "" {
		t.Fatalf("register manifest: %s", err)
	}
	if !r.remove(key) {
		t.Fatal("removing existing key must report true")
	}
	if r.remove(key) {
		t.Fatal("double remove must report false")
	}
}
