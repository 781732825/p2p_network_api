package swarm

import (
	"sync"
	"testing"
	"time"
)

// 不限速（rate ≤ 0）必须立即返回，不得有任何延迟。
//
// 这是默认配置：绝大多数部署不限速。若这里引入延迟，
// 所有下载都会莫名变慢且难以定位。
func TestTokenBucketUnlimitedReturnsImmediately(t *testing.T) {
	for _, rate := range []int64{0, -1} {
		tb := NewTokenBucket(rate)
		start := time.Now()
		for i := 0; i < 1000; i++ {
			if d := tb.Wait(1 << 20); d != 0 {
				t.Fatalf("rate=%d 时 Wait 应返回 0，实际 %v", rate, d)
			}
		}
		if el := time.Since(start); el > 100*time.Millisecond {
			t.Errorf("rate=%d 不限速却耗时 %v", rate, el)
		}
	}
}

// 桶耗尽后的长期平均速率必须符合设定值。
//
// 这是限速的核心契约：用户设了 10000 B/s，就得是 10000 B/s。
// 桶满时的初始突发是设计内的（上限 = 1 秒量），所以先耗尽再测。
func TestTokenBucketSteadyRate(t *testing.T) {
	if testing.Short() {
		t.Skip("需要真实时间")
	}
	const rate = 20000 // 20 KB/s
	tb := NewTokenBucket(rate)
	tb.Wait(rate) // 耗尽初始满桶
	time.Sleep(20 * time.Millisecond)

	// 再要 1 秒的量，应耗时约 1 秒
	start := time.Now()
	tb.Wait(rate)
	el := time.Since(start)
	if el < 800*time.Millisecond {
		t.Errorf("耗时 %v 明显短于理想的 1s → 限速失效（令牌超发）", el)
	}
	if el > 1500*time.Millisecond {
		t.Errorf("耗时 %v 明显长于理想的 1s → 限速过严", el)
	}
}

// 并发场景：多个 goroutine 共享一个桶时总速率仍受控。
//
// 这条曾经是隐患点：每个 goroutine 各自算出 need 再各自 sleep，
// 看起来会超发。实测（桶耗尽后 10×1000B @ 10000B/s ≈ 950ms）是正确的，
// 但仍必须有测试守护，否则未来改动无法察觉。
func TestTokenBucketConcurrentSteadyRate(t *testing.T) {
	if testing.Short() {
		t.Skip("需要真实时间")
	}
	const rate = 10000
	tb := NewTokenBucket(rate)
	tb.Wait(rate) // 耗尽初始满桶
	time.Sleep(20 * time.Millisecond)

	const workers = 10
	const each = 1000
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tb.Wait(each)
		}()
	}
	wg.Wait()
	el := time.Since(start)

	// 总需求 workers*each = rate ≈ 1s
	if el < 700*time.Millisecond {
		t.Errorf("并发耗时 %v 明显短于理想 1s → 令牌超发", el)
	}
	if el > 2500*time.Millisecond {
		t.Errorf("并发耗时 %v 明显长于理想 1s", el)
	}
}

// 空闲突发上限 = 1 秒的量：长时间空闲后不能攒出无限令牌。
//
// 注意新桶是**满的**（tokens = rate），所以必须先 Wait(rate) 排空，
// 否则测的是"初始满桶"而不是"空闲累积的上限"。
func TestTokenBucketIdleBurstCapped(t *testing.T) {
	const rate = 1000
	tb := NewTokenBucket(rate)
	tb.Wait(rate) // 排空（新建桶本就是满的，此步立即返回）

	// 空闲 1.5 秒：按速率可攒 1500，但上限是 rate=1000
	time.Sleep(1500 * time.Millisecond)

	// 取 rate（1 秒量）：应几乎立即——上限刚好是这个量
	start := time.Now()
	tb.Wait(rate)
	if el := time.Since(start); el > 100*time.Millisecond {
		t.Errorf("空闲后突发应在上限内立即满足，实际等了 %v", el)
	}

	// 再取 rate：桶已被上一步取空，必须等满 1 秒（证明上限没有继续放大）
	start = time.Now()
	tb.Wait(rate)
	el := time.Since(start)
	if el < 800*time.Millisecond {
		t.Errorf("第二次取应等约 1s（上限生效），实际 %v", el)
	}
}

// 单次请求大于桶容量（大于 1 秒的量）时应按欠账等待，不得丢弃或死锁。
//
// 场景：用户设 1000 B/s，而一个块是 256KB —— 必须能下完，只是慢。
func TestTokenBucketLargeRequestAccumulatesDebt(t *testing.T) {
	if testing.Short() {
		t.Skip("需要真实时间")
	}
	const rate = 100000 // 100 KB/s
	tb := NewTokenBucket(rate)
	// 新桶已有 1 秒的量，所以取 2 秒量 → 只需再等 1 秒
	start := time.Now()
	tb.Wait(2 * rate)
	el := time.Since(start)
	if el < 800*time.Millisecond {
		t.Errorf("超额请求应等待约 1s（欠账 1 秒量），实际 %v（可能未记账）", el)
	}
	if el > 2000*time.Millisecond {
		t.Errorf("超额请求等待 %v 过长", el)
	}
}

// SetRate 动态改速率要立即生效。
func TestTokenBucketSetRate(t *testing.T) {
	tb := NewTokenBucket(1000)
	tb.Wait(1000)
	tb.SetRate(0) // 关掉限速
	start := time.Now()
	tb.Wait(1 << 20)
	if el := time.Since(start); el > 50*time.Millisecond {
		t.Errorf("改回不限速后应立刻返回，实际 %v", el)
	}
}

// Limits：默认不限速时两个方向都不等待。
func TestLimitsUnlimitedNoWait(t *testing.T) {
	l := NewLimits(0, 0)
	start := time.Now()
	for i := 0; i < 100; i++ {
		l.WaitUpload(1 << 20)
		l.WaitDownload(1 << 20)
	}
	if el := time.Since(start); el > 100*time.Millisecond {
		t.Errorf("不限速时不应等待，实际 %v", el)
	}
}

// Limits：上传/下载两个方向独立受限，互不影响。
func TestLimitsDirectionsIndependent(t *testing.T) {
	if testing.Short() {
		t.Skip("需要真实时间")
	}
	l := NewLimits(10000, 0) // 只限上传
	l.WaitUpload(10000)      // 耗尽上传桶
	time.Sleep(20 * time.Millisecond)

	// 下载不限速：应立刻返回
	start := time.Now()
	l.WaitDownload(1 << 20)
	if el := time.Since(start); el > 50*time.Millisecond {
		t.Errorf("下载未限速却等待了 %v", el)
	}

	// 上传受限：应等待约 1s
	start = time.Now()
	l.WaitUpload(10000)
	if el := time.Since(start); el < 800*time.Millisecond {
		t.Errorf("上传应受限于 1s，实际 %v", el)
	}
}

// SetUploadLimit / SetDownloadLimit：动态开关与调整。
func TestLimitsDynamicSet(t *testing.T) {
	l := NewLimits(0, 0)
	// 开上传限速
	l.SetUploadLimit(5000)
	l.mu.Lock()
	hasUp := l.upBucket != nil
	l.mu.Unlock()
	if !hasUp {
		t.Error("SetUploadLimit(>0) 后应有上传桶")
	}
	// 关掉
	l.SetUploadLimit(0)
	l.mu.Lock()
	hasUp = l.upBucket != nil
	l.mu.Unlock()
	if hasUp {
		t.Error("SetUploadLimit(0) 后上传桶应被清除")
	}
	// 关掉后应立即不等待
	start := time.Now()
	l.WaitUpload(1 << 20)
	if el := time.Since(start); el > 50*time.Millisecond {
		t.Errorf("关掉限速后应立刻返回，实际 %v", el)
	}

	l.SetDownloadLimit(3000)
	l.mu.Lock()
	hasDown := l.downBucket != nil
	l.mu.Unlock()
	if !hasDown {
		t.Error("SetDownloadLimit(>0) 后应有下载桶")
	}
}

// 并发调用 SetUploadLimit 与 WaitUpload 不得数据竞争（-race 下验证）。
func TestLimitsConcurrentAccess(t *testing.T) {
	l := NewLimits(1000, 1000)
	done := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			l.SetUploadLimit(int64(1000 + i))
			l.SetDownloadLimit(int64(1000 + i))
		}
	}()

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					l.WaitUpload(10)
					l.WaitDownload(10)
				}
			}
		}()
	}
	time.Sleep(80 * time.Millisecond)
	close(done)
	wg.Wait()
}
