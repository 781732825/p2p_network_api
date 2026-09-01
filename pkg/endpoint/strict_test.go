package endpoint

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"p2p/pkg/wire"
)

func TestPunchDispatchRequiresExactLength(t *testing.T) {
	e := &Endpoint{onPunch: make(map[int]func([]byte, []byte, net.Addr))}
	calls := 0
	e.onPunch[0] = func(nonce, tag []byte, _ net.Addr) {
		calls++
		if len(nonce) != secure_PunchNonce || len(tag) != secure_TagSize {
			t.Fatalf("callback lengths = %d/%d", len(nonce), len(tag))
		}
	}
	packet := make([]byte, wire.HeaderSz+secure_PunchNonce+secure_TagSize)
	wire.PutHeader(packet, wire.TypePunch)
	e.dispatch(packet, &net.UDPAddr{})
	if calls != 1 {
		t.Fatalf("valid punch callback count = %d, want 1", calls)
	}
	for _, extra := range []int{-1, 1} {
		packet := make([]byte, wire.HeaderSz+secure_PunchNonce+secure_TagSize+extra)
		wire.PutHeader(packet, wire.TypePunch)
		e.dispatch(packet, &net.UDPAddr{})
	}
	if calls != 1 {
		t.Fatalf("non-exact punch changed callback count to %d", calls)
	}
}

func TestStreamEndpointWriteToHandlesShortWrites(t *testing.T) {
	conn := &partialConn{maxWrite: 2}
	e := &StreamEndpoint{conn: conn}
	body := []byte{'P', '2', wire.Version, wire.TypeHS1, 1, 2, 3}
	if err := e.WriteTo(body, nil); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	want := append([]byte{0, byte(len(body))}, body...)
	if !bytes.Equal(conn.written.Bytes(), want) {
		t.Fatalf("written bytes = %v, want %v", conn.written.Bytes(), want)
	}
}

func TestStreamEndpointWriteToRejectsOversizeBeforeWriting(t *testing.T) {
	conn := &partialConn{maxWrite: 2}
	e := &StreamEndpoint{conn: conn}
	if err := e.WriteTo(make([]byte, 1<<16), nil); !errors.Is(err, ErrStreamFrameTooLarge) {
		t.Fatalf("oversize error = %v, want %v", err, ErrStreamFrameTooLarge)
	}
	if conn.written.Len() != 0 {
		t.Fatalf("oversize wrote %d bytes", conn.written.Len())
	}
}

type partialConn struct {
	written  bytes.Buffer
	maxWrite int
}

func (c *partialConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *partialConn) Close() error                     { return nil }
func (c *partialConn) LocalAddr() net.Addr              { return testAddr("local") }
func (c *partialConn) RemoteAddr() net.Addr             { return testAddr("remote") }
func (c *partialConn) SetDeadline(time.Time) error      { return nil }
func (c *partialConn) SetReadDeadline(time.Time) error  { return nil }
func (c *partialConn) SetWriteDeadline(time.Time) error { return nil }
func (c *partialConn) Write(p []byte) (int, error) {
	n := len(p)
	if c.maxWrite > 0 && n > c.maxWrite {
		n = c.maxWrite
	}
	_, _ = c.written.Write(p[:n])
	return n, nil
}

type testAddr string

func (a testAddr) Network() string { return "test" }
func (a testAddr) String() string  { return string(a) }
