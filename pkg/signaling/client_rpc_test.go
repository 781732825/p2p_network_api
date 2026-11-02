package signaling

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"

	"p2p/pkg/endpoint"
	"p2p/pkg/wire"
)

// fakeServer 起一个假信令服务器，按脚本回应请求。
type fakeServer struct {
	t       *testing.T
	conn    *net.UDPConn
	mu      sync.Mutex
	handled map[uint16]int // 收到的请求类型计数
	script  func(reqType uint16, payload []byte) (respType uint16, respPayload []byte, reply bool)
	stop    chan struct{}
	wg      sync.WaitGroup
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Skipf("无法监听 UDP: %v", err)
	}
	fs := &fakeServer{t: t, conn: conn, handled: make(map[uint16]int), stop: make(chan struct{})}
	fs.wg.Add(1)
	go fs.loop()
	t.Cleanup(func() {
		close(fs.stop)
		_ = conn.Close()
		fs.wg.Wait()
	})
	return fs
}

func (f *fakeServer) addr() *net.UDPAddr {
	return f.conn.LocalAddr().(*net.UDPAddr)
}

func (f *fakeServer) setScript(s func(uint16, []byte) (uint16, []byte, bool)) {
	f.mu.Lock()
	f.script = s
	f.mu.Unlock()
}

func (f *fakeServer) counts() map[uint16]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[uint16]int, len(f.handled))
	for k, v := range f.handled {
		out[k] = v
	}
	return out
}

func (f *fakeServer) loop() {
	defer f.wg.Done()
	buf := make([]byte, 65535)
	for {
		select {
		case <-f.stop:
			return
		default:
		}
		_ = f.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, addr, err := f.conn.ReadFromUDP(buf)
		if err != nil {
			continue
		}
		typ, err := wire.ParseHeader(buf[:n])
		if err != nil || typ != wire.TypeSignaling {
			continue
		}
		sf, err := wire.UnmarshalSignStrict(buf[wire.HeaderSz:n])
		if err != nil {
			continue
		}
		f.mu.Lock()
		f.handled[sf.Type]++
		script := f.script
		f.mu.Unlock()

		if script == nil {
			continue
		}
		respType, respPayload, reply := script(sf.Type, sf.Payload)
		if !reply {
			continue
		}
		out := &wire.SignFrame{ReqID: sf.ReqID, Type: respType, Payload: respPayload}
		enc, err := wire.MarshalSignChecked(out, nil)
		if err != nil {
			continue
		}
		pkt := append(make([]byte, wire.HeaderSz), enc...)
		wire.PutHeader(pkt, wire.TypeSignaling)
		_, _ = f.conn.WriteToUDP(pkt, addr)
	}
}

// newTestClient 建立端点 + 客户端，指向假服务器。
func newTestClient(t *testing.T, fs *fakeServer) (*Client, *endpoint.Endpoint) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听 UDP: %v", err)
	}
	ep := endpoint.New(conn)
	cl := NewClient(ep, fs.addr())
	t.Cleanup(func() {
		cl.StopHeartbeat()
		_ = ep.Close()
	})
	return cl, ep
}

// 正常请求/应答：Register 必须拿到服务器分配的 ID。
func TestClientRegisterRoundTrip(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
		if reqType != wire.SigRegisterReq {
			return 0, nil, false
		}
		// 响应格式：错误消息(str) + ID(u32)
		b := wire.NewBuf(16)
		b.Str("")
		b.U32(4242)
		return wire.SigRegisterRsp, b.Bytes(), true
	})

	cl, _ := newTestClient(t, fs)
	id, err := cl.Register(nil, nil, nil, "n", "k", nil)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if id != 4242 {
		t.Fatalf("id=%d want 4242", id)
	}
	if c := fs.counts(); c[wire.SigRegisterReq] != 1 {
		t.Errorf("服务器应收到 1 次注册请求，实际 %d", c[wire.SigRegisterReq])
	}
}

// 服务器完全不应答时必须超时返回错误，不得永久阻塞。
func TestClientCallTimeout(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(uint16, []byte) (uint16, []byte, bool) { return 0, nil, false })

	cl, _ := newTestClient(t, fs)
	start := time.Now()
	_, err := cl.call(wire.SigLoginReq, []byte("x"), 2, 80*time.Millisecond)
	el := time.Since(start)
	if err == nil {
		t.Fatal("无应答时应返回错误")
	}
	// 2 次尝试 × 80ms ≈ 160ms
	if el < 100*time.Millisecond {
		t.Errorf("应在超时后才返回，实际只用了 %v", el)
	}
	if el > 2*time.Second {
		t.Errorf("超时后应尽快返回，实际 %v", el)
	}
}

// 重试语义：服务器第一次不回、第二次回，客户端应成功。
func TestClientRetriesUntilResponse(t *testing.T) {
	fs := newFakeServer(t)
	var mu sync.Mutex
	n := 0
	fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n < 2 {
			return 0, nil, false
		}
		return reqType + 1, []byte{7}, true
	})

	cl, _ := newTestClient(t, fs)
	rsp, err := cl.call(wire.SigLoginReq, []byte("x"), 3, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("重试后应成功: %v", err)
	}
	if !bytes.Equal(rsp.Payload, []byte{7}) {
		t.Errorf("响应载荷=%v want [7]", rsp.Payload)
	}
}

// 响应类型不匹配的帧不得满足 pending 调用（防伪造/错配）。
//
// 若只看 ReqID 不看类型，一个错误的应答就会被当成成功，导致状态错乱。
func TestRouteRejectsWrongResponseType(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
		return reqType + 99, []byte("wrong"), true
	})

	cl, _ := newTestClient(t, fs)
	_, err := cl.call(wire.SigLoginReq, []byte("x"), 1, 120*time.Millisecond)
	if err == nil {
		t.Fatal("响应类型不匹配时不得当成成功")
	}
}

// 来自非服务器地址的响应必须被忽略（防离路径伪造）。
func TestRouteRejectsNonServerSource(t *testing.T) {
	fs := newFakeServer(t)
	cl, _ := newTestClient(t, fs)

	cl.mu.Lock()
	id := uint32(999)
	p := &pendingCall{
		ch:           make(chan *wire.SignFrame, 1),
		accept:       func(a net.Addr) bool { return addrIsServer(a, cl.server) },
		responseType: wire.SigLoginRsp,
	}
	cl.pending[id] = p
	cl.mu.Unlock()

	other := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 1}
	cl.route(&wire.SignFrame{ReqID: id, Type: wire.SigLoginRsp, Payload: []byte("fake")}, other)

	select {
	case <-p.ch:
		t.Fatal("非服务器来源的响应不得被接受")
	default:
	}
}

// Login：解析服务器返回的公网地址。
func TestClientLoginParsesPublicAddr(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
		if reqType != wire.SigLoginReq {
			return 0, nil, false
		}
		// 格式：错误消息(str) + 地址(U8 家族 + IP + U16 端口) + hasIP2(U8) + ip2(4B 占位)
		b := wire.NewBuf(48)
		b.Str("")
		b.U8(wire.FamilyIPv4)
		b.Raw(net.IPv4(203, 0, 113, 5).To4())
		b.U16(4567)
		b.U8(0) // 无第二 IP
		b.Raw([]byte{0, 0, 0, 0})
		return wire.SigLoginRsp, b.Bytes(), true
	})

	cl, _ := newTestClient(t, fs)
	pub, _, err := cl.Login(1, 0, nil, wire.NATFullCone, nil)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if pub == nil {
		t.Fatal("应返回公网地址")
	}
	if pub.IP.String() != "203.0.113.5" || pub.Port != 4567 {
		t.Errorf("公网地址=%v want 203.0.113.5:4567", pub)
	}
}

// 服务器拒绝（带错误消息）时必须返回错误并保留原因。
func TestClientServerRefusal(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
		b := wire.NewBuf(32)
		b.Str("version too low")
		return reqType + 1, b.Bytes(), true
	})

	cl, _ := newTestClient(t, fs)
	// call 本身只负责收发；拒绝语义由上层接口（如 Register/Login）解析
	rsp, err := cl.call(wire.SigLoginReq, nil, 1, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("call 应拿到应答帧: %v", err)
	}
	serr := serverErr(rsp)
	if serr == nil {
		t.Fatal("带错误消息的应答应被解析为拒绝")
	}
	if !bytes.Contains([]byte(serr.Error()), []byte("version too low")) {
		t.Errorf("错误信息应含服务器原因，实际 %v", serr)
	}
}

// SetLogf 必须线程安全，且不影响信令行为。
func TestClientSetLogf(t *testing.T) {
	fs := newFakeServer(t)
	cl, _ := newTestClient(t, fs)

	var mu sync.Mutex
	var logs []string
	cl.SetLogf(func(f string, a ...any) {
		mu.Lock()
		logs = append(logs, f)
		mu.Unlock()
	})
	cl.logfSafe("test %d", 1)
	mu.Lock()
	n := len(logs)
	mu.Unlock()
	if n != 1 {
		t.Errorf("日志回调应被调用 1 次，实际 %d", n)
	}
	// nil 回调不得 panic
	cl.SetLogf(nil)
	cl.logfSafe("ignored")
}

// notify 不等待应答：服务器不回也不应阻塞调用方。
func TestClientNotifyDoesNotBlock(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(uint16, []byte) (uint16, []byte, bool) { return 0, nil, false })
	cl, _ := newTestClient(t, fs)

	done := make(chan struct{})
	go func() {
		defer close(done)
		cl.notify(wire.SigLoginReq, []byte("x"))
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("notify 不应阻塞等待应答")
	}
}

// 心跳：StartHeartbeat 后停止必须能干净退出（不得泄漏协程/panic）。
func TestClientHeartbeatStartStop(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(uint16, []byte) (uint16, []byte, bool) { return 0, nil, false })
	cl, _ := newTestClient(t, fs)

	cl.StartHeartbeat(1)
	time.Sleep(50 * time.Millisecond)
	cl.StopHeartbeat()
	// 重复停止不得 panic（close 已关闭 channel）
	cl.StopHeartbeat()
}

// addrIsServer：只认同一个地址，端口不同也不算。
func TestAddrIsServer(t *testing.T) {
	srv := &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 9000}
	if !addrIsServer(&net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 9000}, srv) {
		t.Error("同一地址应匹配")
	}
	if addrIsServer(&net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 9001}, srv) {
		t.Error("端口不同不应匹配")
	}
	if addrIsServer(&net.UDPAddr{IP: net.IPv4(1, 2, 3, 5), Port: 9000}, srv) {
		t.Error("IP 不同不应匹配")
	}
	if addrIsServer(nil, srv) {
		t.Error("nil 不应匹配")
	}
}
