package rudp

import (
	"testing"
	"time"
)

// 回归：StreamMode 无 RTO 重传，此前 Tick 直接 return——窗口满 + 对端死亡时
// WriteFlush 的 cond.Wait 没有任何唤醒来源，会话永久卡死。修复后最老未确认段
// 停滞超过 streamStallTimeout 必须判死通道并唤醒全部等待者。
func TestStreamModeStallEscape(t *testing.T) {
	c := NewConn(1, Params{StreamMode: true, MTU: DefaultMTU, InitialWindow: 16}, func(Frame) {})
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}

	// 阈值内：通道保持可用
	c.Tick(time.Now().Add(streamStallTimeout - 5*time.Second))
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatalf("within threshold conn must stay open, got %v", err)
	}

	// 超过阈值：判死 + 写路径报错（等待者被唤醒）
	c.Tick(time.Now().Add(streamStallTimeout + time.Second))
	if _, err := c.Write([]byte("y")); err == nil {
		t.Fatal("stalled conn must refuse further writes")
	}

	// UDP 模式不受影响：同样的停滞不触发该逃生（由 RTO/MaxRTX 体系接管）
	u := NewConn(1, DefaultParams(), func(Frame) {})
	if _, err := u.Write([]byte("hello")); err != nil {
		t.Fatalf("udp write: %v", err)
	}
	u.Tick(time.Now().Add(streamStallTimeout + time.Second))
	if _, err := u.Write([]byte("y")); err != nil {
		t.Fatalf("udp mode must not use stream stall escape, got %v", err)
	}
}
