package lossy

import (
	"net"
	"testing"
	"time"
)

// TestNoLossPassThrough 无丢包/延迟时，数据应原样透传。
func TestNoLossPassThrough(t *testing.T) {
	c1, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	// 包装一个中间层，目标发往 c1
	wrapped := Wrap(c1, 0, 0, 0)
	msg := []byte("hello-lossy")
	if _, err := wrapped.WriteTo(msg, c1.LocalAddr()); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 64)
	wrapped.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := wrapped.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:n]) != "hello-lossy" {
		t.Fatalf("mismatch: got %q", buf[:n])
	}
}

// TestLossOutDrop 发送方向 100% 丢包时，对端不应收到任何数据。
func TestLossOutDrop(t *testing.T) {
	c1, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	wrapped := Wrap(c1, 1.0, 0, 0)
	if _, err := wrapped.WriteTo([]byte("x"), c1.LocalAddr()); err != nil {
		t.Fatalf("write: %v", err)
	}
	// 直接读底层连接，验证数据确实被丢弃（不经过包装层的丢包逻辑）
	buf := make([]byte, 16)
	c1.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, _, err := c1.ReadFrom(buf); err == nil {
		t.Fatal("expected packet to be dropped, but received data")
	}
}

// TestDelayInject 延迟注入下，数据仍应最终送达。
func TestDelayInject(t *testing.T) {
	c1, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	wrapped := Wrap(c1, 0, 0, 50*time.Millisecond)
	if _, err := wrapped.WriteTo([]byte("delayed"), c1.LocalAddr()); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 64)
	c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := c1.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:n]) != "delayed" {
		t.Fatalf("mismatch: got %q", buf[:n])
	}
}
