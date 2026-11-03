package rudp

import (
	"bytes"
	"crypto/rand"
	"sync"
	"testing"
	"time"
)

// pipe 把两条 Conn 直连成一条“网线”，支持双向丢包与乱序注入。
type pipe struct {
	a, b    *Conn
	lossA   float64 // A -> B 丢包率
	lossB   float64 // B -> A 丢包率
	jitter  time.Duration
	stopped chan struct{}
	wg      sync.WaitGroup
}

func newPipe(loss float64, jitter time.Duration) *pipe {
	p := &pipe{lossA: loss, lossB: loss, jitter: jitter, stopped: make(chan struct{})}
	p.a = NewConn(0, DefaultParams(), p.linkA)
	p.b = NewConn(0, DefaultParams(), p.linkB)
	// 注意：通道号在 NewConn 仅为标记；帧的 Channel 字段由 dataFrame 填充，直连无影响
	p.wg.Add(2)
	go p.tickLoop(p.a)
	go p.tickLoop(p.b)
	return p
}

func (p *pipe) roll(loss float64) bool {
	return loss > 0 && time.Now().UnixNano()%1000 < int64(loss*1000)
}

func (p *pipe) linkA(f Frame) { p.deliver(f, p.b, p.lossA) }
func (p *pipe) linkB(f Frame) { p.deliver(f, p.a, p.lossB) }

func (p *pipe) deliver(f Frame, dst *Conn, loss float64) {
	if p.roll(loss) {
		return
	}
	run := func() {
		if IsPureAck(&f) {
			dst.HandleAck(f.Ack, f.Sack, f.Wnd, time.Now())
			return
		}
		dst.HandleAck(f.Ack, f.Sack, f.Wnd, time.Now())
		dst.HandleFrame(&f, time.Now())
	}
	if p.jitter > 0 {
		time.AfterFunc(time.Duration(int64(p.jitter)*int64(time.Now().UnixNano()%7)), run)
		return
	}
	run()
}

func (p *pipe) tickLoop(c *Conn) {
	defer p.wg.Done()
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case now := <-t.C:
			c.Tick(now)
		case <-p.stopped:
			return
		}
	}
}

func (p *pipe) close() {
	close(p.stopped)
	p.wg.Wait()
	p.a.Close()
	p.b.Close()
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// runTransfer 双向搬运数据直至两边都收满，返回是否一致。
func runTransfer(t *testing.T, p *pipe, size int, timeout time.Duration) (bool, bool) {
	t.Helper()
	send := randBytes(size)
	rev := make([]byte, size)
	for i := range rev {
		rev[i] = byte(255 - send[i%1024])
	}
	var gotA, gotB []byte
	done := make(chan struct{}, 2)
	go func() { // A -> B
		fl := make(chan struct{})
		p.a.WriteFlush(send, func(err error) { close(fl) })
		<-fl
		buf := make([]byte, 64*1024)
		for len(gotB) < size {
			n, err := p.b.Read(buf)
			if err != nil {
				t.Errorf("B read: %v", err)
				break
			}
			gotB = append(gotB, buf[:n]...)
		}
		done <- struct{}{}
	}()
	go func() { // B -> A（反向同时压测）
		fl := make(chan struct{})
		p.b.WriteFlush(rev, func(err error) { close(fl) })
		<-fl
		buf := make([]byte, 64*1024)
		for len(gotA) < size {
			n, err := p.a.Read(buf)
			if err != nil {
				t.Errorf("A read: %v", err)
				break
			}
			gotA = append(gotA, buf[:n]...)
		}
		done <- struct{}{}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(timeout):
			t.Fatalf("transfer timeout (loss=%v)", p.lossA)
		}
	}
	return bytes.Equal(gotA, rev), bytes.Equal(gotB, send)
}

func TestTransferNoLoss(t *testing.T) {
	p := newPipe(0, 0)
	defer p.close()
	okA, okB := runTransfer(t, p, 1<<20, 30*time.Second) // 1MB
	if !okA || !okB {
		t.Fatalf("data mismatch: okA=%v okB=%v", okA, okB)
	}
}

func TestTransferLoss20(t *testing.T) {
	p := newPipe(0.20, 5*time.Millisecond)
	defer p.close()
	okA, okB := runTransfer(t, p, 1<<20, 60*time.Second) // 20% 双向丢包仍须完整
	if !okA || !okB {
		t.Fatalf("data mismatch under loss: okA=%v okB=%v", okA, okB)
	}
}

func TestTransferLoss40(t *testing.T) {
	p := newPipe(0.40, 0)
	defer p.close()
	okA, okB := runTransfer(t, p, 256<<10, 90*time.Second)
	if !okA || !okB {
		t.Fatalf("data mismatch under 40%% loss: okA=%v okB=%v", okA, okB)
	}
}

func TestFlushCallback(t *testing.T) {
	p := newPipe(0.10, 0)
	defer p.close()
	ch := make(chan error, 1)
	payload := randBytes(10_000) // 跨多个分段
	go func() {
		p.b.Read(make([]byte, 4096)) // 保持对端在收
	}()
	p.a.WriteFlush(payload, func(err error) { ch <- err })
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("flush error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("flush callback timeout")
	}
}

func TestEOFAfterFIN(t *testing.T) {
	p := newPipe(0, 0)
	defer p.close()
	payload := randBytes(3000)
	go func() {
		p.a.Write(payload)
		p.a.CloseWrite()
	}()
	got := make([]byte, 0, 4096)
	// 读循环放在 goroutine 里并加超时：Read 是阻塞的，若 FIN 丢失它会永久挂住，
	// 只能靠 go test 的整体超时才失败——报错信息会指向"test timed out"，
	// 看不出是 FIN/EOF 的问题。这里给出精确的失败原因。
	type rd struct {
		data []byte
		err  error
	}
	done := make(chan rd, 1)
	go func() {
		var acc []byte
		b := make([]byte, 1024)
		for {
			n, err := p.b.Read(b)
			acc = append(acc, b[:n]...)
			if err != nil {
				done <- rd{acc, err}
				return
			}
		}
	}()
	select {
	case r := <-done:
		got = r.data
		if r.err.Error() != "EOF" {
			t.Fatalf("expect EOF, got %v", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Read 未在 10s 内看到 EOF：FIN 未被唤醒/未被投递")
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload mismatch before EOF")
	}
}

// TestAckSkipOverSackedSegments 回归：缺口后的段被 SACK 释放后，最终累计 ACK
// 的前跳距离可超过 2×len(unacked)+1，不得被当作乱造 ACK 丢弃（否则缺口段只能
// RTO 重传直至超限，整条通道被强杀）。
func TestAckSkipOverSackedSegments(t *testing.T) {
	// 黑洞链路：出站帧全部丢弃，两端状态仅由手工注入驱动——
	// 直连管道会把 10 段全部按序送达并同步回真实 ACK，丢包场景无法成立。
	blackhole := func(Frame) {}
	a := NewConn(0, DefaultParams(), blackhole)
	defer a.Close()
	b := NewConn(0, DefaultParams(), blackhole)
	defer b.Close()

	// 发送端 A 发 10 段，接收端 B 实际只收到 0 和 4..9（1..3 丢失）
	payloads := make([][]byte, 10)
	for i := range payloads {
		payloads[i] = []byte{byte('A' + i)}
		a.Write(payloads[i])
	}
	// 在 B 端注入 0 与 4..9（乱序缓存 4..9，0 按序消费）
	b.HandleFrame(&Frame{Channel: 0, Seq: 0, Ack: 0, Payload: payloads[0]}, time.Now())
	for i := 4; i < 10; i++ {
		b.HandleFrame(&Frame{Channel: 0, Seq: uint32(i), Ack: 0, Payload: payloads[i]}, time.Now())
	}
	// A 端模拟收到 B 的 ACK(1)+SACK：位 i 覆盖 seq = ack+i+1，位 2..7 → seq 4..9
	sack := uint32(0)
	for i := 2; i < 8; i++ {
		sack |= 1 << uint(i)
	}
	a.HandleAck(1, sack, 64, time.Now())
	a.mu.Lock()
	inflightAfterSack := a.inflight
	a.mu.Unlock()
	// ACK=1 释放 seq0，SACK 释放 seq4..9 → 未确认的只剩缺口 1,2,3
	if inflightAfterSack != 3 {
		t.Fatalf("inflight after ACK+SACK = %d, want 3", inflightAfterSack)
	}

	// B 补收 1..3 后回最终累计 ACK(10)：前跳距离 = 10-1 = 9 > 2×3+1（旧上限），
	// 修复后必须被接受并释放全部 unacked
	for i := 1; i <= 3; i++ {
		b.HandleFrame(&Frame{Channel: 0, Seq: uint32(i), Ack: 0, Payload: payloads[i]}, time.Now())
	}
	a.HandleAck(10, 0, 64, time.Now())
	a.mu.Lock()
	inflightFinal := a.inflight
	lowUnacked := a.lowUnacked
	a.mu.Unlock()
	if inflightFinal != 0 || lowUnacked != 10 {
		t.Fatalf("final cumulative ACK rejected: inflight=%d lowUnacked=%d (want 0/10)",
			inflightFinal, lowUnacked)
	}
}

func TestFrameMarshalRoundTrip(t *testing.T) {
	f := Frame{Channel: 7, Seq: 123456, Ack: 654321, Sack: 0xdeadbeef, Wnd: 999, Flags: FlagFIN, Payload: []byte("hello")}
	b := MarshalFrame(&f)
	g, err := UnmarshalFrame(b)
	if err != nil {
		t.Fatal(err)
	}
	if g.Channel != f.Channel || g.Seq != f.Seq || g.Ack != f.Ack || g.Sack != f.Sack || g.Wnd != f.Wnd || g.Flags != f.Flags || !bytes.Equal(g.Payload, f.Payload) {
		t.Fatalf("roundtrip mismatch: %+v vs %+v", g, f)
	}
	if !IsPureAck(&Frame{Payload: nil}) || IsPureAck(&Frame{Payload: []byte("x")}) {
		t.Fatal("IsPureAck wrong")
	}
}

// TestOutOfOrderBufNNoDoubleCount 回归：失序帧缓存的字节转入读队列时不得重复计入
// bufN，否则接收窗口在丢包/乱序链路上永久收缩（bufN 单调虚高）。
func TestOutOfOrderBufNNoDoubleCount(t *testing.T) {
	p := newPipe(0, 0)
	defer p.close()

	// 期望序号 0 的帧先不发（制造失序），直接发 1..5
	for i := 1; i <= 5; i++ {
		p.b.HandleFrame(&Frame{Channel: 0, Seq: uint32(i), Ack: 0, Payload: []byte("data")}, time.Now())
	}
	p.b.mu.Lock()
	oooLen := len(p.b.ooo)
	bufNAfterCache := p.b.bufN
	p.b.mu.Unlock()
	if oooLen != 5 {
		t.Fatalf("expect 5 ooo frames, got %d", oooLen)
	}
	if bufNAfterCache != 20 {
		t.Fatalf("bufN after cache = %d, want 20", bufNAfterCache)
	}

	// 补上缺失的 0 号帧：drainOOO 全部转入 readQ，bufN 应恰好等于转入字节数
	p.b.HandleFrame(&Frame{Channel: 0, Seq: 0, Ack: 0, Payload: []byte("data")}, time.Now())
	p.b.mu.Lock()
	finalBufN := p.b.bufN
	readQLen := len(p.b.readQ)
	oooLen2 := len(p.b.ooo)
	p.b.mu.Unlock()
	if finalBufN != 24 {
		t.Fatalf("bufN after drain = %d, want 24 (double-count bug if >24)", finalBufN)
	}
	if readQLen != 6 || oooLen2 != 0 {
		t.Fatalf("readQ=%d ooo=%d, want 6/0", readQLen, oooLen2)
	}
}
