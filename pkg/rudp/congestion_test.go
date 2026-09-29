package rudp

import (
	"testing"
	"time"
)

// 回归：拥塞控制此前只有"最终传对"的间接覆盖，从不断言 CWND 行为。
// 本测试验证：无丢包时慢启动使 CWND 越过初始窗口；持续丢包触发坍缩。

// startDrain 后台持续排空接收侧，让接收窗口保持开放、确认得以回流。
func startDrain(p *pipe) {
	go func() {
		buf := make([]byte, 64*1024)
		for {
			if _, err := p.b.Read(buf); err != nil {
				return // 连接关闭（p.close）后自然退出
			}
		}
	}()
}

// pumpAWnd 让 A 大量发送且被确认，返回观察到的最大 CWND。
func pumpAWnd(t *testing.T, p *pipe, rounds int) int {
	t.Helper()
	maxCwnd := 0
	payload := randBytes(1000)
	for i := 0; i < rounds; i++ {
		fl := make(chan struct{})
		p.a.WriteFlush(payload, func(err error) {
			if err != nil {
				t.Errorf("write: %v", err)
			}
			close(fl)
		})
		select {
		case <-fl:
		case <-time.After(10 * time.Second):
			t.Fatal("flush stuck")
		}
		if s := p.a.Stats(); s.CWND > maxCwnd {
			maxCwnd = s.CWND
		}
	}
	return maxCwnd
}

func TestCongestionSlowStartGrowsWindow(t *testing.T) {
	p := newPipe(0, 0) // 无丢包
	startDrain(p)
	defer p.close()
	// 慢启动：CWND 从 InitialWindow(16) 线性增长，确认回流后应显著越过
	maxCwnd := pumpAWnd(t, p, 40)
	if maxCwnd <= 16 {
		t.Fatalf("slow start did not grow CWND: max=%d, want > 16", maxCwnd)
	}
}

func TestCongestionLossCollapsesWindow(t *testing.T) {
	p := newPipe(0, 0)
	startDrain(p)
	defer p.close()
	// 先在无丢包下把窗口养大
	base := pumpAWnd(t, p, 30)
	if base <= 16 {
		t.Fatalf("precondition: window never grew (max=%d)", base)
	}
	// 注入 60% 单向丢包：RTO 超时坍缩（ssthresh=cwnd/2, cwnd 减半）。
	// 单写超时须覆盖完整重传退避梯子（200ms 倍增至 3s × MaxRTX ≈ 27s）；
	// 另注意：通道被判死后 WriteFlush 在入口即返回、回调不触发，须先探测
	// 通道死活再判定是否真卡死（CI 上曾两度误报）。
	p.lossA = 0.6
	payload := randBytes(1000)
	alive := true
	for i := 0; i < 10 && alive; i++ {
		fl := make(chan struct{})
		p.a.WriteFlush(payload, func(err error) { close(fl) })
		select {
		case <-fl:
		case <-time.After(60 * time.Second):
			if _, err := p.a.Write([]byte{0}); err != nil {
				// 重传超限判死：坍缩必然先于判死发生（rtx≥2 即坍缩），
				// 直接进入下方 CWND 断言
				t.Logf("conn died under loss: %v", err)
				alive = false
				break
			}
			t.Fatal("write stuck under loss")
		}
	}
	if got := p.a.Stats().CWND; got >= base {
		t.Fatalf("CWND did not collapse under loss: peak=%d now=%d", base, got)
	}
}
