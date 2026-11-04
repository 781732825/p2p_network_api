package server

import (
	"encoding/hex"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

// 这个文件直接调信令 handler 本体。
//
// 上一轮的 signaling_entry_test.go 实际测的是 allowRate、handle 的 panic
// 兜底、observedPayload（纯函数）——**onLogin / onConnectReq / onNatTest
// 这些函数本体仍是 0%**，只有 pkg/api 的 e2e 间接触发"一切正常"的路径。
// 这里补的是它们的错误分支与短读处理。
//
// 手法：用一个真实的 UDP 环回 socket 当 `from`，这样 respond() 写出去的
// 包能被自己读回来验证；不需要跑 serve() 主循环。

// captureConn 起一个 UDP 环回 socket，作为 handler 的 `from` 参数。
//
// 第二个返回值是**客户端的源地址**：必须指向这个 socket 自己，否则
// respond() 往 203.0.113.5 之类的不可达地址写，包被系统直接丢弃，
// 测试只会看到"没有响应"（第一版就是这么错的）。
func captureConn(t *testing.T) (*net.UDPConn, *net.UDPAddr, func(time.Duration) *wire.SignFrame) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	clientAddr := conn.LocalAddr().(*net.UDPAddr)

	read := func(timeout time.Duration) *wire.SignFrame {
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		buf := make([]byte, 4096)
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return nil
		}
		sf, err := wire.UnmarshalSign(buf[wire.HeaderSz:n])
		if err != nil {
			return nil
		}
		return sf
	}
	return conn, clientAddr, read
}

// 每个 handler 的错误分支都必须回一个**明确的错误说明**，而不是静默丢弃。
// 静默丢弃会让客户端卡在超时里，没法定位。
func TestOnLoginErrorBranches(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		want    string
	}{
		{"空载荷", nil, "bad login payload"},
		{"截断（只有 id）", wire.NewBuf(8).U32(7).Bytes(), "bad login payload"},
		{"候选类非法", badCandPayload(), "bad login payload"},
		{"尾部多余字节", append(validLoginPayload(99), 0xFF), "bad login payload"},
		{"未知 id", validLoginPayload(99), "unknown id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newSignalingTestServer(t)
			conn, src, read := captureConn(t)
			sf := &wire.SignFrame{ReqID: 1, Type: wire.SigLoginReq, Payload: c.payload}
			s.onLogin(sf, src, conn)

			rsp := read(time.Second)
			if rsp == nil {
				t.Fatal("没有响应：错误分支必须回错误说明，不能静默丢弃")
			}
			if got := wire.NewRd(rsp.Payload).Str(); got != c.want {
				t.Fatalf("错误说明 = %q，期望 %q", got, c.want)
			}
		})
	}
}

// 签名错误必须被拒——这是"设备 KEY 是唯一说话凭据"的基础。
func TestOnLoginRejectsBadSignature(t *testing.T) {
	s := newSignalingTestServer(t)
	pub, _ := secure.GenerateSigningKeypair()
	id := uint32(4242)
	s.mu.Lock()
	s.devices[id] = &device{rec: DeviceRecord{Pub: hex.EncodeToString(pub)}}
	s.mu.Unlock()

	conn, src, read := captureConn(t)
	// 用错误的密钥签名：包里的公钥是 pub，但签名用的是另一把私钥
	_, otherPriv := secure.GenerateSigningKeypair()
	sig := secure.LoginSig(otherPriv, id, uint64(time.Now().Unix()))
	payload := wire.NewBuf(128).U32(id).U64(uint64(time.Now().Unix())).
		Raw(sig).U8(0).U8(0).Bytes()

	s.onLogin(&wire.SignFrame{ReqID: 1, Payload: payload}, src, conn)
	rsp := read(time.Second)
	if rsp == nil {
		t.Fatal("签名错误必须回错误，不能静默")
	}
	if got := wire.NewRd(rsp.Payload).Str(); got != "bad signature" {
		t.Fatalf("错误说明 = %q，期望 bad signature", got)
	}
}

// 已封禁设备不能通过重新登录绕过 kick。
func TestOnLoginRejectsBanned(t *testing.T) {
	s := newSignalingTestServer(t)
	pub, priv := secure.GenerateSigningKeypair()
	id := uint32(777)
	ts := uint64(time.Now().Unix())
	s.mu.Lock()
	s.devices[id] = &device{rec: DeviceRecord{Pub: hex.EncodeToString(pub)}, banned: true}
	s.mu.Unlock()

	conn, src, read := captureConn(t)
	sig := secure.LoginSig(priv, id, ts)
	payload := wire.NewBuf(128).U32(id).U64(ts).Raw(sig).U8(0).U8(0).Bytes()
	s.onLogin(&wire.SignFrame{ReqID: 1, Payload: payload}, src, conn)

	rsp := read(time.Second)
	if rsp == nil {
		t.Fatal("被封禁设备必须收到拒绝")
	}
	if got := wire.NewRd(rsp.Payload).Str(); got != "banned" {
		t.Fatalf("错误说明 = %q，期望 banned", got)
	}
}

// readFull 必须处理"短读"：TCP 一次 Read 只给一部分是常态，
// 直接当完整包处理会把半个帧交给解析器（表现为随机解析失败）。
func TestReadFullHandlesShortReads(t *testing.T) {
	want := []byte("0123456789abcdef")
	c := &chunkConn{data: want, chunk: 3} // 一次只给 3 字节
	got := make([]byte, len(want))
	if err := readFull(c, got); err != nil {
		t.Fatalf("readFull: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("读到 %q，期望 %q", got, want)
	}
}

func TestReadFullPropagatesError(t *testing.T) {
	c := &chunkConn{data: []byte("abc"), chunk: 1, failAfter: 1}
	buf := make([]byte, 8)
	err := readFull(c, buf)
	if err == nil {
		t.Fatal("底层读失败必须向上传播，否则会把半截缓冲区当完整帧")
	}
}

// onNatTest 本体：非法 sub 必须回 bad sub，而不是静默。
func TestOnNatTestRejectsBadSub(t *testing.T) {
	s := newSignalingTestServer(t)
	conn, src, read := captureConn(t)
	s.onNatTest(&wire.SignFrame{ReqID: 1, Payload: []byte{0xEE}},
		src, conn)
	rsp := read(time.Second)
	if rsp == nil {
		t.Fatal("非法 sub 必须有响应")
	}
	if !containsBytes(rsp.Payload, []byte("bad sub")) {
		t.Fatalf("响应里应含 bad sub，实际 %q", rsp.Payload)
	}
}

// onNatTest 正常子类型必须回显观测到的地址（客户端靠它判断 NAT 类型）。
func TestOnNatTestEchoesObservedAddr(t *testing.T) {
	s := newSignalingTestServer(t)
	conn, src, read := captureConn(t)
	s.onNatTest(&wire.SignFrame{ReqID: 1, Payload: []byte{wire.NatSubNormal}}, src, conn)
	rsp := read(time.Second)
	if rsp == nil {
		t.Fatal("正常子类型必须有响应")
	}
	// 载荷结构是 sub(1) + addr + errMsg，地址是二进制编码。
	// 必须先跳过第一个字节的 sub，再解 addr——直接 Rd.Addr() 会从 sub
	// 那个字节开始解，得到 nil。
	rd := wire.NewRd(rsp.Payload)
	_ = rd.U8() // sub
	got := rd.Addr()
	if got == nil || !got.IP.Equal(src.IP) || got.Port != src.Port {
		t.Fatalf("回显地址 = %v，期望 %v", got, src)
	}
}

// ---------------- 测试辅助 ----------------

func validLoginPayload(id uint32) []byte {
	sig := make([]byte, 64)
	return wire.NewBuf(128).U32(id).U64(uint64(time.Now().Unix())).
		Raw(sig).U8(0).U8(0).Bytes()
}

func badCandPayload() []byte {
	// 候选数 1，但类别字节非法（0x99 既不是 LAN 也不是 Public）
	w := wire.NewBuf(128).U32(7).U64(uint64(time.Now().Unix())).Raw(make([]byte, 64)).U8(0)
	w.U8(1).U8(0x99)
	return w.Bytes()
}

// chunkConn 模拟"一次 Read 只返回少量字节"的 TCP 连接。
type chunkConn struct {
	data      []byte
	chunk     int
	off       int
	failAfter int // >0：第 failAfter 次读之后返回错误
	reads     int
}

func (c *chunkConn) Read(p []byte) (int, error) {
	c.reads++
	if c.failAfter > 0 && c.reads > c.failAfter {
		return 0, errors.New("boom")
	}
	if c.off >= len(c.data) {
		return 0, io.EOF
	}
	n := c.chunk
	if n > len(p) {
		n = len(p)
	}
	if c.off+n > len(c.data) {
		n = len(c.data) - c.off
	}
	copy(p, c.data[c.off:c.off+n])
	c.off += n
	return n, nil
}

func (c *chunkConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *chunkConn) Close() error                     { return nil }
func (c *chunkConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *chunkConn) RemoteAddr() net.Addr             { return &net.UDPAddr{} }
func (c *chunkConn) SetDeadline(time.Time) error      { return nil }
func (c *chunkConn) SetReadDeadline(time.Time) error  { return nil }
func (c *chunkConn) SetWriteDeadline(time.Time) error { return nil }
