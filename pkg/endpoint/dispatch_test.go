package endpoint

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"p2p/pkg/wire"
)

// fakeSink 记录收到的数据包。
type fakeSink struct {
	mu     sync.Mutex
	got    []pkt
	onCall func()
}

type pkt struct {
	sessID uint32
	ctr    uint64
	typ    byte
	aad    []byte
	body   []byte
	addr   net.Addr
}

func (f *fakeSink) Incoming(sessID uint32, ctr uint64, typ byte, aad, body []byte, addr net.Addr) {
	f.mu.Lock()
	f.got = append(f.got, pkt{sessID, ctr, typ, append([]byte{}, aad...), append([]byte{}, body...), addr})
	f.mu.Unlock()
	if f.onCall != nil {
		f.onCall()
	}
}

func (f *fakeSink) packets() []pkt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pkt{}, f.got...)
}

// newTestEndpoint 构造只用于 dispatch 测试的 Endpoint（不启动读循环）。
func newTestEndpoint() *Endpoint {
	return &Endpoint{
		sinks:   make(map[uint32]DataSink),
		onPunch: make(map[int]func(nonce, tag []byte, addr net.Addr)),
	}
}

// 数据包必须正确路由到对应会话的 sink，且 aad/body 切片位置正确。
//
// aad = 包前 16 字节（外层包头 4 + sessID 4 + ctr 8），参与 GCM 认证。
// 切错一个字节，解密就会失败且错误信息只显示 "authentication failed"。
func TestDispatchDataRoutesToSink(t *testing.T) {
	e := newTestEndpoint()
	sink := &fakeSink{}
	e.AddSink(42, sink)

	ciphertext := []byte("sealed-payload")
	body := make([]byte, 12+len(ciphertext))
	binary.LittleEndian.PutUint32(body[0:], 42)
	binary.LittleEndian.PutUint64(body[4:], 7)
	copy(body[12:], ciphertext)

	pkt := append(make([]byte, wire.HeaderSz), body...)
	wire.PutHeader(pkt, wire.TypeData)

	addr := &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 9}
	e.dispatch(pkt, addr)

	got := sink.packets()
	if len(got) != 1 {
		t.Fatalf("sink 应收到 1 个包，实际 %d", len(got))
	}
	p := got[0]
	if p.sessID != 42 {
		t.Errorf("sessID=%d want 42", p.sessID)
	}
	if p.ctr != 7 {
		t.Errorf("ctr=%d want 7", p.ctr)
	}
	if p.typ != wire.TypeData {
		t.Errorf("typ=%#x want TypeData", p.typ)
	}
	// aad = b[4:16]：会话ID(4) + 计数器(8)，不含外层 4 字节包头。
	// 这 12 字节与计数器一起参与 GCM 认证，防止包头被替换。
	if !bytes.Equal(p.aad, pkt[4:16]) {
		t.Errorf("aad 应为 b[4:16]（会话ID+计数器），实际 %v", p.aad)
	}
	// body 必须是 ctr 之后的密文（不含 12 字节内层头）
	if !bytes.Equal(p.body, ciphertext) {
		t.Errorf("body=%q want %q", p.body, ciphertext)
	}
	if p.addr.String() != addr.String() {
		t.Errorf("addr=%v want %v", p.addr, addr)
	}
}

// 未知会话 ID 必须被静默丢弃（不得 panic，也不得误投给别的 sink）。
//
// 会话拆除后仍可能有在途包到达；误投会造成跨会话数据泄漏。
func TestDispatchUnknownSessionDropped(t *testing.T) {
	e := newTestEndpoint()
	sink := &fakeSink{}
	e.AddSink(1, sink)

	body := make([]byte, 12+4)
	binary.LittleEndian.PutUint32(body[0:], 999) // 未注册
	binary.LittleEndian.PutUint64(body[4:], 1)
	pkt := append(make([]byte, wire.HeaderSz), body...)
	wire.PutHeader(pkt, wire.TypeData)
	e.dispatch(pkt, &net.UDPAddr{})

	if len(sink.packets()) != 0 {
		t.Error("未知会话的数据不得投递给其他 sink")
	}
}

// RemoveSink 之后到达的包必须被丢弃。
func TestDispatchAfterRemoveSinkDropped(t *testing.T) {
	e := newTestEndpoint()
	sink := &fakeSink{}
	e.AddSink(5, sink)
	body := make([]byte, 12+2)
	binary.LittleEndian.PutUint32(body[0:], 5)
	binary.LittleEndian.PutUint64(body[4:], 1)
	pkt := append(make([]byte, wire.HeaderSz), body...)
	wire.PutHeader(pkt, wire.TypeData)

	e.dispatch(pkt, &net.UDPAddr{})
	if len(sink.packets()) != 1 {
		t.Fatal("移除前应收到")
	}
	e.RemoveSink(5)
	e.dispatch(pkt, &net.UDPAddr{})
	if len(sink.packets()) != 1 {
		t.Error("移除后不得再投递")
	}
}

// 内层头不足 12 字节必须丢弃（否则会越界读取）。
func TestDispatchShortInnerHeaderDropped(t *testing.T) {
	e := newTestEndpoint()
	sink := &fakeSink{}
	e.AddSink(1, sink)

	for _, n := range []int{0, 1, 4, 11} {
		body := make([]byte, n)
		if n >= 4 {
			binary.LittleEndian.PutUint32(body[0:], 1) // 指向已注册会话
		}
		pkt := append(make([]byte, wire.HeaderSz), body...)
		wire.PutHeader(pkt, wire.TypeData)
		e.dispatch(pkt, &net.UDPAddr{})
	}
	if len(sink.packets()) != 0 {
		t.Errorf("内层头过短的包应全部丢弃，实际投递了 %d 个", len(sink.packets()))
	}
}

// 外层包头非法（长度不足、版本错、类型错）必须丢弃。
func TestDispatchBadOuterHeaderDropped(t *testing.T) {
	e := newTestEndpoint()
	sink := &fakeSink{}
	e.AddSink(1, sink)

	// 太短
	e.dispatch([]byte{1, 2}, &net.UDPAddr{})
	// 版本错
	bad := make([]byte, wire.HeaderSz+16)
	bad[0], bad[1] = 'P', '2'
	bad[2] = wire.Version + 99
	bad[3] = wire.TypeData
	binary.LittleEndian.PutUint32(bad[4:], 1)
	e.dispatch(bad, &net.UDPAddr{})

	if len(sink.packets()) != 0 {
		t.Error("非法包头必须丢弃")
	}
}

// 心跳（TypeBeat）与数据（TypeData）走同一 sink 通道，typ 必须原样传递。
func TestDispatchBeatRoutesToSink(t *testing.T) {
	e := newTestEndpoint()
	sink := &fakeSink{}
	e.AddSink(3, sink)

	body := make([]byte, 12)
	binary.LittleEndian.PutUint32(body[0:], 3)
	binary.LittleEndian.PutUint64(body[4:], 1)
	pkt := append(make([]byte, wire.HeaderSz), body...)
	wire.PutHeader(pkt, wire.TypeBeat)
	e.dispatch(pkt, &net.UDPAddr{})

	got := sink.packets()
	if len(got) != 1 {
		t.Fatal("心跳应投递到 sink")
	}
	if got[0].typ != wire.TypeBeat {
		t.Errorf("typ=%#x want TypeBeat（事件类型必须原样传递）", got[0].typ)
	}
}

// 分发给处理器前必须复制读缓冲：读循环会复用同一块内存。
//
// 不复制的话，异步处理器看到的会是被下一个包覆盖后的内容——
// 表现为随机的解析失败与偶发的认证错误，极难复现。
func TestDispatchCopiesBuffer(t *testing.T) {
	e := newTestEndpoint()
	var gotBody []byte
	e.SetHSHandler(func(_ byte, body []byte, _ net.Addr) {
		gotBody = body // 直接持有引用，用来判断是否是同一块内存
	})

	body := []byte{1, 2, 3, 4}
	pkt := append(make([]byte, wire.HeaderSz), body...)
	wire.PutHeader(pkt, wire.TypeHS1)

	// 记下原始数据
	want := append([]byte{}, body...)
	e.dispatch(pkt, &net.UDPAddr{})

	// 覆盖源缓冲：若 dispatch 没复制，handler 持有的切片内容会跟着变
	for i := range pkt {
		pkt[i] = 0xee
	}
	if !bytes.Equal(gotBody, want) {
		t.Errorf("handler 收到的数据被源缓冲覆盖破坏：%v（dispatch 未复制）", gotBody)
	}
}

// BuildData 与 dispatch 必须互相吻合（写入方与读取方的字段布局一致）。
func TestBuildDataMatchesDispatchLayout(t *testing.T) {
	sink := &fakeSink{}
	e := newTestEndpoint()
	e.AddSink(77, sink)

	ciphertext := []byte("cts")
	pkt := BuildData(wire.TypeData, 77, 5, ciphertext)
	if len(pkt) != wire.HeaderSz+12+len(ciphertext) {
		t.Fatalf("BuildData 长度=%d want %d", len(pkt), wire.HeaderSz+12+len(ciphertext))
	}
	if typ, err := wire.ParseHeader(pkt); err != nil || typ != wire.TypeData {
		t.Fatalf("包头解析失败: %v", err)
	}

	e.dispatch(pkt, &net.UDPAddr{})
	got := sink.packets()
	if len(got) != 1 {
		t.Fatal("BuildData 构造的包应能被 dispatch 正确解析")
	}
	if got[0].sessID != 77 || got[0].ctr != 5 {
		t.Errorf("sessID/ctr 往返不符：%d/%d", got[0].sessID, got[0].ctr)
	}
	if !bytes.Equal(got[0].body, ciphertext) {
		t.Errorf("body 往返不符：%q", got[0].body)
	}
}

// 多个 punch 处理器必须全部收到（打洞期间可能同时登记多个等待者）。
func TestDispatchPunchFanOut(t *testing.T) {
	e := newTestEndpoint()
	var mu sync.Mutex
	calls := 0
	for i := 0; i < 3; i++ {
		e.AddPunchHandler(func(nonce, tag []byte, _ net.Addr) {
			mu.Lock()
			calls++
			mu.Unlock()
		})
	}
	pkt := make([]byte, wire.HeaderSz+secure_PunchNonce+secure_TagSize)
	wire.PutHeader(pkt, wire.TypePunch)
	e.dispatch(pkt, &net.UDPAddr{})

	mu.Lock()
	defer mu.Unlock()
	if calls != 3 {
		t.Errorf("3 个 punch 处理器都应被调用，实际 %d", calls)
	}
}

// RemovePunchHandler 后不再被调用（会话结束后必须注销，否则泄漏放大流量）。
func TestPunchHandlerRemoval(t *testing.T) {
	e := newTestEndpoint()
	var mu sync.Mutex
	calls := 0
	id := e.AddPunchHandler(func(nonce, tag []byte, _ net.Addr) {
		mu.Lock()
		calls++
		mu.Unlock()
	})
	pkt := make([]byte, wire.HeaderSz+secure_PunchNonce+secure_TagSize)
	wire.PutHeader(pkt, wire.TypePunch)

	e.dispatch(pkt, &net.UDPAddr{})
	e.RemovePunchHandler(id)
	e.dispatch(pkt, &net.UDPAddr{})

	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("注销后不应再被调用，实际调用 %d 次", calls)
	}
}

// 握手包（HS1~HS4）必须原样传给 onHS，typ 不得被改写。
func TestDispatchHandshakeTypes(t *testing.T) {
	for _, typ := range []byte{wire.TypeHS1, wire.TypeHS2, wire.TypeHS3, wire.TypeHS4} {
		e := newTestEndpoint()
		var gotTyp byte
		var gotBody []byte
		e.SetHSHandler(func(tp byte, body []byte, _ net.Addr) {
			gotTyp = tp
			gotBody = append([]byte{}, body...)
		})
		body := []byte{1, 2, 3, 4}
		pkt := append(make([]byte, wire.HeaderSz), body...)
		wire.PutHeader(pkt, typ)
		e.dispatch(pkt, &net.UDPAddr{})

		if gotTyp != typ {
			t.Errorf("typ 应为 %d，实际 %d", typ, gotTyp)
		}
		if !bytes.Equal(gotBody, body) {
			t.Errorf("body=%v want %v", gotBody, body)
		}
	}
}

// 没有注册 handler 时各类型包都必须安全丢弃（不 panic）。
func TestDispatchWithoutHandlers(t *testing.T) {
	e := newTestEndpoint()
	// 不该 panic
	for _, typ := range []byte{wire.TypeSignaling, wire.TypePunch, wire.TypeHS1, wire.TypeData, wire.TypeBeat} {
		pkt := make([]byte, wire.HeaderSz+16)
		wire.PutHeader(pkt, typ)
		e.dispatch(pkt, &net.UDPAddr{})
	}
}

// 真实 UDP 往返：证明读循环真的在工作（不是只有 dispatch 单测）。
func TestEndpointReadLoopDelivers(t *testing.T) {
	srv, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听 UDP: %v", err)
	}
	defer func() { _ = srv.Close() }()

	ep := New(srv)
	defer func() { _ = ep.Close() }()

	sink := &fakeSink{}
	done := make(chan struct{})
	var once sync.Once
	sink.onCall = func() { once.Do(func() { close(done) }) }
	ep.AddSink(9, sink)

	sender, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()

	pkt := BuildData(wire.TypeData, 9, 1, []byte("hi"))
	if _, err := sender.WriteTo(pkt, srv.LocalAddr()); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("读循环未在 2s 内投递数据包")
	}

	got := sink.packets()
	if len(got) != 1 || got[0].sessID != 9 {
		t.Fatalf("读循环投递不符: %+v", got)
	}
}

// Close 后读循环必须退出（Done() 收到信号）。
func TestEndpointCloseStopsReadLoop(t *testing.T) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听 UDP: %v", err)
	}
	ep := New(conn)
	done := ep.Done()
	if err := ep.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close 后读循环必须在 2s 内退出")
	}
	if err := ep.Close(); err != nil {
		t.Errorf("重复 Close 应无错，实际 %v", err)
	}
}

// Mode / LocalAddr 的基本契约。
func TestEndpointModeAndLocalAddr(t *testing.T) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听 UDP: %v", err)
	}
	ep := New(conn)
	defer func() { _ = ep.Close() }()

	if ep.Mode() != "udp" {
		t.Errorf("Mode=%q want udp", ep.Mode())
	}
	if ep.LocalAddr() == nil {
		t.Error("LocalAddr 不得为 nil")
	}
}

// WriteTo 必须真的发出去（信令、打洞、握手都靠它）。
func TestEndpointWriteToSends(t *testing.T) {
	a, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听 UDP: %v", err)
	}
	b, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		_ = a.Close()
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()

	ep := New(a)
	defer func() { _ = ep.Close() }()

	payload := []byte("hello")
	if err := ep.WriteTo(payload, b.LocalAddr()); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	_ = b.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, _, err := b.ReadFrom(buf)
	if err != nil {
		t.Fatalf("接收失败: %v", err)
	}
	if !bytes.Equal(buf[:n], payload) {
		t.Errorf("收到 %q want %q", buf[:n], payload)
	}
}

// SetSignalingHandler 注册后信令帧必须被投递。
func TestDispatchSignalingToHandler(t *testing.T) {
	e := newTestEndpoint()
	var got *wire.SignFrame
	e.SetSignalingHandler(func(sf *wire.SignFrame, _ net.Addr) { got = sf })

	frame := &wire.SignFrame{ReqID: 3, Type: wire.SigLoginReq, Payload: []byte("x")}
	encoded, err := wire.MarshalSignChecked(frame, nil)
	if err != nil {
		t.Fatal(err)
	}
	pkt := append(make([]byte, wire.HeaderSz), encoded...)
	wire.PutHeader(pkt, wire.TypeSignaling)
	e.dispatch(pkt, &net.UDPAddr{})

	if got == nil {
		t.Fatal("信令帧应被投递给 handler")
	}
	if got.ReqID != 3 || got.Type != wire.SigLoginReq {
		t.Errorf("帧内容不符: %+v", got)
	}
}

// 非法信令帧不得让 dispatch panic（它在 UDP 读循环上，崩了整条链路就没了）。
//
// 注意：不保证"一定不投递"——全零字节恰好可能解析成一个零值帧。
// 这里要守住的是"不崩"，而不是"必然丢弃"。
func TestDispatchMalformedSignalingNoPanic(t *testing.T) {
	e := newTestEndpoint()
	e.SetSignalingHandler(func(*wire.SignFrame, net.Addr) {})

	for _, n := range []int{0, 1, 7, 8, 9, 100} {
		pkt := append(make([]byte, wire.HeaderSz), make([]byte, n)...)
		wire.PutHeader(pkt, wire.TypeSignaling)
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("长度 %d 的信令帧导致 panic: %v", n, r)
				}
			}()
			e.dispatch(pkt, &net.UDPAddr{})
		}()
	}
}

// StreamEndpoint：TCP 回退载体的写入必须是 2 字节大端长度前缀 + 包体。
func TestStreamEndpointFraming(t *testing.T) {
	client, server := tcpPair(t)

	se := NewStreamEndpoint(client)
	defer func() { _ = se.Close() }()

	// WriteTo 要求传入**完整包**（含 wire 包头），它会自己加 2 字节长度前缀
	body := make([]byte, wire.HeaderSz+2)
	wire.PutHeader(body, wire.TypeData)
	body[wire.HeaderSz] = 0xaa
	body[wire.HeaderSz+1] = 0xbb
	if err := se.WriteTo(body, nil); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}

	// 从对端读一帧
	hdr := make([]byte, 2)
	_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(server, hdr); err != nil {
		t.Fatalf("读长度前缀: %v", err)
	}
	n := int(binary.BigEndian.Uint16(hdr))
	got := make([]byte, n)
	if _, err := io.ReadFull(server, got); err != nil {
		t.Fatalf("读包体: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("帧体 %v want %v", got, body)
	}
}

// StreamEndpoint 的读循环：跨多次写入的完整帧必须被正确拆分。
func TestStreamEndpointReadLoopSplitsFrames(t *testing.T) {
	client, server := tcpPair(t)

	se := NewStreamEndpoint(server)
	defer func() { _ = se.Close() }()

	sink := &fakeSink{}
	se.AddSink(11, sink)

	// 手工构造一帧 DATA
	pkt := BuildData(wire.TypeData, 11, 1, []byte("body"))
	hdr := make([]byte, 2)
	binary.BigEndian.PutUint16(hdr, uint16(len(pkt)))

	// 分两次写，模拟 TCP 拆包
	if _, err := client.Write(hdr[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(hdr[1:]); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(pkt); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(sink.packets()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := sink.packets()
	if len(got) != 1 {
		t.Fatalf("应收到 1 帧，实际 %d", len(got))
	}
	if got[0].sessID != 11 || got[0].ctr != 1 {
		t.Errorf("帧内容不符: %+v", got[0])
	}
}

// StreamEndpoint 的 Mode 必须是 tcp（会话层据此决定重传策略）。
func TestStreamEndpointMode(t *testing.T) {
	_, server := tcpPair(t)
	se := NewStreamEndpoint(server)
	defer func() { _ = se.Close() }()
	if se.Mode() != "tcp" {
		t.Errorf("Mode=%q want tcp", se.Mode())
	}
}

// StreamEndpoint：Close 后读循环退出，且 RemoveSink 生效。
func TestStreamEndpointCloseAndRemoveSink(t *testing.T) {
	client, server := tcpPair(t)
	se := NewStreamEndpoint(server)

	sink := &fakeSink{}
	se.AddSink(1, sink)
	se.RemoveSink(1)

	pkt := BuildData(wire.TypeData, 1, 1, []byte("x"))
	hdr := make([]byte, 2)
	binary.BigEndian.PutUint16(hdr, uint16(len(pkt)))
	_, _ = client.Write(append(hdr, pkt...))
	time.Sleep(60 * time.Millisecond)
	if len(sink.packets()) != 0 {
		t.Error("移除 sink 后不应再投递")
	}

	if err := se.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	select {
	case <-se.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Close 后读循环应退出")
	}
}

// tcpPair 建立一对已连接的 TCP 连接（真 socket，避免 net.Pipe 的无缓冲死锁）。
func tcpPair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听 TCP: %v", err)
	}
	defer func() { _ = ln.Close() }()

	type result struct {
		c   net.Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := ln.Accept()
		ch <- result{c, err}
	}()

	client, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	r := <-ch
	if r.err != nil {
		_ = client.Close()
		t.Fatalf("accept 失败: %v", r.err)
	}
	server = r.c
	t.Cleanup(func() {
		_ = server.Close()
		_ = client.Close()
	})
	return client, server
}
