package rudp

import (
	"sync"
	"testing"
	"time"
)

// TestFilePatternSimulateWakeup 模拟文件传输：写端大块 Write，读端小块慢速 Read。
// 若窗口唤醒机制有问题，此处会以 RTO 节奏涓流。
func TestFilePattern(t *testing.T) {
	p := newPipe(0, 0)
	defer p.close()

	const total = 2 << 20 // 2MB
	payload := make([]byte, 64*1024)

	done := make(chan error, 1)
	readBytes := 0
	go func() {
		buf := make([]byte, 64*1024)
		for readBytes < total {
			n, err := p.b.Read(buf)
			readBytes += n
			if err != nil {
				done <- err
				return
			}
			time.Sleep(time.Millisecond) // 模拟读端处理耗时
		}
		done <- nil
	}()

	start := time.Now()
	written := 0
	for written < total {
		n, err := p.a.Write(payload)
		if err != nil {
			t.Fatalf("write: %v", err)
		}
		written += n
	}
	<-done
	elapsed := time.Since(start)
	t.Logf("2MB via 64KB writes: %v (%.1f MB/s)", elapsed, float64(total)/elapsed.Seconds()/1024/1024)
	if elapsed > 5*time.Second {
		t.Fatalf("too slow: %v", elapsed)
	}
}

// TestWriteWakeOnAck 验证窗口阻塞的写者在确认到达后被唤醒。
func TestWriteWakeOnAck(t *testing.T) {
	p := newPipe(0, 0)
	defer p.close()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		total := 0
		for total < 200*1024 {
			n, err := p.b.Read(buf)
			total += n
			if err != nil {
				return
			}
		}
	}()

	start := time.Now()
	data := make([]byte, 64*1024)
	for i := 0; i < 4; i++ {
		if _, err := p.a.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("4x64KB writes took %v — window wake broken", d)
	} else {
		t.Logf("4x64KB in %v", d)
	}
}
