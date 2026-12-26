package endpoint

import (
	"net"
	"testing"
	"time"
)

// TestStreamEndpointCloseIfIdle 回归测试：共享 TCP punch 监听下，某次
// HS1 失败不能 Close 整个端点——此时另一路并发 punch 的会话可能已经
// AddSink；只有确实没有 sink 时才能关闭。
func TestStreamEndpointCloseIfIdle(t *testing.T) {
	c1, c2 := net.Pipe()
	defer func() { _ = c2.Close() }()
	se := NewStreamEndpoint(c1)
	defer se.Close()

	se.AddSink(7, &fakeSink{})
	se.CloseIfIdle()
	select {
	case <-se.Done():
		t.Fatal("仍有 sink 时 CloseIfIdle 不应关闭端点")
	case <-time.After(30 * time.Millisecond):
	}

	se.RemoveSink(7)
	se.CloseIfIdle()
	select {
	case <-se.Done():
	case <-time.After(time.Second):
		t.Fatal("无 sink 时 CloseIfIdle 应关闭端点")
	}
}
