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

// 回归：按序接收队列此前无上界——读方停滞时窗口被压到最小值仍持续接收，
// 每通道内存无界增长。越过 RecvBuf+余量必须判死通道。
func TestInOrderReadQBounded(t *testing.T) {
	c := NewConn(1, Params{MTU: 200, RecvBuf: 1024, InitialWindow: 16}, func(Frame) {})
	// 限额内：正常入队不判死
	for i := 0; i < 5; i++ {
		f := Frame{Channel: 1, Seq: uint32(i), Wnd: 64, Payload: make([]byte, 100)}
		c.HandleFrame(&f, time.Now())
	}
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatalf("within limit conn must stay open, got %v", err)
	}
	// 持续灌入越过 RecvBuf+recvStallSlack（不 Read）：必须判死
	for i := 5; i < 1200; i++ {
		f := Frame{Channel: 1, Seq: uint32(i), Wnd: 64, Payload: make([]byte, 100)}
		c.HandleFrame(&f, time.Now())
	}
	if _, err := c.Write([]byte("y")); err == nil {
		t.Fatal("stalled receiver conn must be closed")
	}
}

// 回归：WriteFlush 契约为"回调恰好触发一次"——通道判死后写入在入口即失败，
// 此前回调不触发，依赖回调收尾的调用方（测试/上层等待循环）会挂死。
func TestWriteFlushCallbackFiresOnDeadConn(t *testing.T) {
	c := NewConn(1, DefaultParams(), func(Frame) {})
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	c.Close() // 判死
	done := make(chan error, 1)
	c.WriteFlush([]byte("y"), func(err error) { done <- err })
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("dead conn flush must report error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("onFlush must fire exactly once even on dead conn")
	}
}
