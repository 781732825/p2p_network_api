package session

import (
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"p2p/pkg/endpoint"
	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

// 版本门槛的三条基本语义：min=0 不校验、等于门槛通过、低于门槛拒绝。
func TestProtoOKSemantics(t *testing.T) {
	cases := []struct {
		peer, min uint8
		want      bool
	}{
		{0, 0, true}, {1, 0, true}, {255, 0, true},
		{0, 1, false}, {1, 1, true}, {2, 1, true},
		{1, 2, false}, {2, 2, true}, {3, 2, true},
	}
	for _, c := range cases {
		if got := protoOK(c.peer, c.min); got != c.want {
			t.Errorf("protoOK(%d,%d)=%v want %v", c.peer, c.min, got, c.want)
		}
	}
}

// 错误必须可 errors.Is 判定（供上层区分"版本问题"与"密钥错误"），
// 且文案自带两个数字——CLI/集成方直接展示它。
func TestProtoLowErrCarriesBothNumbers(t *testing.T) {
	err := protoLowErr(1, 3)
	if !errors.Is(err, ErrProtoTooLow) {
		t.Errorf("应可 errors.Is(ErrProtoTooLow)，实际 %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"最低接入通信协议的版本是:3", "当前通信协议版本是:1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("文案缺少 %q，实际 %q", want, msg)
		}
	}
}

// 应答方收到低版本 HS1 时必须拒绝，且不建立会话。
//
// 这是"已注册的旧客户端只跑 P2P 握手"的拦截面——只校验信令注册等于漏一半。
func TestRespondRejectsLowProto(t *testing.T) {
	hub := NewHSHub()
	key := secure.HandshakeKey("test-key")
	tr := newPipeTransport()

	// 对端声明 proto=1，但本端要求 >=2
	h1, _, err := secure.NewHS1(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = respondWithHSKey(hub, tr, secure.MarshalHS1(h1), tr.remoteAddr(),
		key, Params{ProtoVersion: 2, MinProtoVersion: 2})
	if !errors.Is(err, ErrProtoTooLow) {
		t.Fatalf("应向 ErrProtoTooLow，实际 %v", err)
	}
}

// 等于门槛必须通过（off-by-one 是这类校验最常见的错误）。
//
// 用"握手阶段的第一次写入"作为判据，而不是等整个握手完成：
// 版本校验发生在 RespondHS2 之前，通过就会立即写出 HS2。
// 这样测试不必伪造 HS3/HS4，也不会留下 12s 的握手协程（goleak 会报）。
func TestRespondAcceptsEqualProto(t *testing.T) {
	hub := NewHSHub()
	key := secure.HandshakeKey("test-key")
	tr := newPipeTransport()

	h1, _, err := secure.NewHS1(key, 2)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		s, err := respondWithHSKey(hub, tr, secure.MarshalHS1(h1), tr.remoteAddr(),
			key, Params{ProtoVersion: 2, MinProtoVersion: 2})
		if s != nil {
			s.Close()
		}
		done <- err
	}()

	// 版本校验通过 → 应答方立刻写 HS2 并进入等 HS3 的循环。
	// 从不在版本校验处立即失败这一点，就能判定"未被拒绝"。
	select {
	case err := <-done:
		// 提前返回：唯一可接受的原因是超时前的其他错误，但绝不该是版本错误
		if errors.Is(err, ErrProtoTooLow) {
			t.Fatal("proto 等于门槛不应被拒绝")
		}
		t.Fatalf("应答方提前返回: %v", err)
	case <-time.After(200 * time.Millisecond):
		tr.closeAll()
	}
	if !tr.wroteHS2() {
		t.Fatal("版本校验通过后必须写出 HS2")
	}

	// 传输关闭后应答方必须尽快退出（连续 3 次写失败即中止），
	// 而不是把 12s 握手窗口耗完——否则 goleak 会看到残留协程，
	// 真实场景里也意味着"链路已断却还在等"。
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("传输关闭后应答方应返回错误")
		}
		if errors.Is(err, ErrProtoTooLow) {
			t.Errorf("不该是版本错误: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("传输关闭后应答方未退出")
	}
}

// pipeTransport 是最小的 PacketTransport：所有写入被记录下来，
// 读取通过注入实现（本测试只关心"是否在版本校验处就失败"）。
type pipeTransport struct {
	local  *net.UDPAddr
	remote *net.UDPAddr
	mu     sync.Mutex
	closed bool
	sawHS2 bool
}

// closeAll 模拟传输层被关闭：后续 WriteTo 返回错误。
//
// 用途：respondWithHSKey 在等 HS3 时会重试到 HandshakeTimeout（12s）。
// 测试若不等它退出，goleak 会在 TestMain 时刻看到这个协程并判定泄漏。
// 关掉传输能让它下一次重发就拿到错误并立即返回。
func (p *pipeTransport) closeAll() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}

func newPipeTransport() *pipeTransport {
	return &pipeTransport{
		local:  &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 30001},
		remote: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 30002},
	}
}

func (p *pipeTransport) WriteTo(b []byte, _ net.Addr) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return net.ErrClosed
	}
	// 记录写出过哪类帧：版本校验通过的唯一可观测证据就是 HS2。
	// 类型在第 4 个字节（HeaderSz=4，前 3 字节是 magic/version）。
	if len(b) >= wire.HeaderSz && b[3] == wire.TypeHS2 {
		p.sawHS2 = true
	}
	return nil
}

// wroteHS2 报告应答方是否已写出 HS2（= 版本校验已通过）。
func (p *pipeTransport) wroteHS2() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sawHS2
}
func (p *pipeTransport) LocalAddr() net.Addr                       { return p.local }
func (p *pipeTransport) remoteAddr() *net.UDPAddr                  { return p.remote }
func (p *pipeTransport) AddSink(uint32, endpoint.DataSink)         {}
func (p *pipeTransport) RemoveSink(uint32)                         {}
func (p *pipeTransport) SetHSHandler(func(byte, []byte, net.Addr)) {}
func (p *pipeTransport) Mode() string                              { return "udp" }

var _ endpoint.PacketTransport = (*pipeTransport)(nil)
var _ = wire.TypeHS1
