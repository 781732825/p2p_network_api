package rudp

import (
	"fmt"
	"testing"
	"time"
)

// BenchmarkThroughput 吞吐基准（1MB 数据，无丢包）。
func BenchmarkThroughput(b *testing.B) {
	for _, size := range []int{64 * 1024, 256 * 1024, 1024 * 1024} {
		b.Run(fmt.Sprintf("%dKB", size/1024), func(b *testing.B) {
			p := newPipe(0, 0)
			defer p.close()
			payload := make([]byte, size)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				p.a.Write(payload)
				buf := make([]byte, 64*1024)
				read := 0
				for read < size {
					n, _ := p.b.Read(buf)
					read += n
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(size*b.N)/1024/1024/b.Elapsed().Seconds(), "MB/s")
		})
	}
}

// BenchmarkLoss20 丢包 20% 吞吐。
func BenchmarkLoss20(b *testing.B) {
	p := newPipe(0.2, 0)
	defer p.close()
	payload := make([]byte, 256*1024)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.a.Write(payload)
		buf := make([]byte, 64*1024)
		read := 0
		for read < len(payload) {
			n, _ := p.b.Read(buf)
			read += n
		}
	}
	b.ReportMetric(float64(len(payload)*b.N)/1024/1024/b.Elapsed().Seconds(), "MB/s")
}

// TestLatencyMeasure 延迟测量。
func TestLatencyMeasure(t *testing.T) {
	p := newPipe(0, 0)
	defer p.close()
	msg := []byte("latency-test")
	buf := make([]byte, len(msg))
	var latencies []time.Duration
	for i := 0; i < 20; i++ {
		start := time.Now()
		p.a.Write(msg)
		p.b.Read(buf)
		latencies = append(latencies, time.Since(start))
	}
	var sum time.Duration
	min := latencies[0]
	for _, l := range latencies {
		sum += l
		if l < min {
			min = l
		}
	}
	avg := sum / time.Duration(len(latencies))
	t.Logf("延迟: avg=%v min=%v", avg, min)
	if avg > 100*time.Millisecond {
		t.Fatalf("latency too high: %v", avg)
	}
}
