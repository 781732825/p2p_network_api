package session

import (
	"errors"
	"net"
	"strings"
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
	// 应答方会重发 HS2 等待 HS3；这里只验证它没有因版本被立即拒绝
	select {
	case err := <-done:
		if errors.Is(err, ErrProtoTooLow) {
			t.Fatal("proto 等于门槛不应被拒绝")
		}
	case <-time.After(300 * time.Millisecond):
		// 正在等 HS3，说明版本校验已通过
	}
}

// pipeTransport 是最小的 PacketTransport：所有写入被记录下来，
// 读取通过注入实现（本测试只关心"是否在版本校验处就失败"）。
type pipeTransport struct {
	local  *net.UDPAddr
	remote *net.UDPAddr
}

func newPipeTransport() *pipeTransport {
	return &pipeTransport{
		local:  &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 30001},
		remote: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 30002},
	}
}

func (p *pipeTransport) WriteTo(b []byte, _ net.Addr) error        { return nil }
func (p *pipeTransport) LocalAddr() net.Addr                       { return p.local }
func (p *pipeTransport) remoteAddr() *net.UDPAddr                  { return p.remote }
func (p *pipeTransport) AddSink(uint32, endpoint.DataSink)         {}
func (p *pipeTransport) RemoveSink(uint32)                         {}
func (p *pipeTransport) SetHSHandler(func(byte, []byte, net.Addr)) {}
func (p *pipeTransport) Mode() string                              { return "udp" }

var _ endpoint.PacketTransport = (*pipeTransport)(nil)
var _ = wire.TypeHS1
