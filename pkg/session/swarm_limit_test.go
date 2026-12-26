package session

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestCtrlSwarmChunkReqBounded 回归测试：CtrlSwarmChunkReq 必须受有界
// 并发闸门限制，槽满时丢弃请求，不能无界开协程。
func TestCtrlSwarmChunkReqBounded(t *testing.T) {
	_, b := newTestPair(t, Params{})
	var inflight, peak atomic.Int32
	release := make(chan struct{})
	b.SetSwarmProvider(func(fileKey string, chunkIndex int, group string) ([]byte, error) {
		cur := inflight.Add(1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		<-release
		inflight.Add(-1)
		return []byte("chunk"), nil
	})
	frame := make([]byte, swarmChunkReqSize)
	copy(frame[:32], "0123456789abcdef0123456789abcdef")

	for i := 0; i < cap(b.swarmSem)+32; i++ {
		b.dispatchCtrl(&FrameCtrl{Type: CtrlSwarmChunkReq, Payload: frame})
	}
	// 等待所有 goroutine 启动并抢占槽位（不依赖固定 sleep）。
	deadline := time.Now().Add(2 * time.Second)
	for inflight.Load() < int32(cap(b.swarmSem)) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := peak.Load(); got > int32(cap(b.swarmSem)) {
		t.Fatalf("并发块请求峰值 %d 超过上限 %d", got, cap(b.swarmSem))
	}
	if got := inflight.Load(); got != int32(cap(b.swarmSem)) {
		t.Fatalf("在途请求 %d，期望填满上限 %d", got, cap(b.swarmSem))
	}
	close(release)
}
