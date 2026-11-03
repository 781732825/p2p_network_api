package rudp

import (
	"bytes"
	"testing"
	"time"
)

// FIN 必须先唤醒阻塞中的 Read，再让 Read 看到 EOF。
//
// 回归 TestEOFAfterFIN 的偶发挂死：Read 在 Wait 之前才检查 eofPending，
// FIN 若晚于 Read 进入 Wait 到达且置位时不 Broadcast，Read 永久阻塞。
// 这里用"先让 Read 阻塞，再投递 FIN"的顺序把该时序钉死（原测试是并发写，
// 时序不稳定，20 次才触发 2 次）。
func TestFINWakesBlockedReader(t *testing.T) {
	p := newPipe(0, 0)
	defer p.close()

	type res struct {
		n   int
		err error
	}
	done := make(chan res, 1)
	go func() {
		// 无数据可读 → 立即进入 cond.Wait
		buf := make([]byte, 64)
		n, err := p.b.Read(buf)
		done <- res{n, err}
	}()

	// 给 Read 足够时间真正阻塞在 Wait 上（这是原测试没有固定的关键时序）
	time.Sleep(50 * time.Millisecond)

	// 现在才发 FIN：若没有 Broadcast，Read 永远醒不来
	p.a.CloseWrite()

	select {
	case r := <-done:
		if r.err == nil {
			t.Fatalf("应返回 EOF，实际 err=nil n=%d", r.n)
		}
		if r.err.Error() != "EOF" {
			t.Fatalf("应为 EOF，实际 %v", r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("FIN 未能唤醒阻塞的 Read（pkg/rudp Read 的 cond 缺少 Broadcast）")
	}
}

// 有数据 + FIN 时不得丢数据：先读完所有字节，再返回 EOF。
func TestFINAfterDataDeliversAllBytes(t *testing.T) {
	p := newPipe(0, 0)
	defer p.close()

	payload := randBytes(2000)
	go func() {
		_, _ = p.a.Write(payload)
		p.a.CloseWrite()
	}()

	got := make([]byte, 0, 2048)
	buf := make([]byte, 512)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n, err := p.b.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			break
		}
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("收到 %d 字节，want %d（FIN 抢在数据前被观察到？）", len(got), len(payload))
	}
}
