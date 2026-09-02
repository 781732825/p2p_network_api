package server

import (
	"sync"
)

// MetricSample 服务器指标时序采样。
type MetricSample struct {
	Time       string  `json:"time"`
	Online     int     `json:"online"`
	Registered int     `json:"registered"`
	ConnTotal  uint64  `json:"conn_total"`
	SwarmUp    uint64  `json:"swarm_up"`   // swarm 累计上传字节（全文件合计）
	SwarmDown  uint64  `json:"swarm_down"` // swarm 累计下载字节
	MemMB      float64 `json:"mem_mb"`     // 内存占用（MB，HeapInuse）
	Goroutines int     `json:"goroutines"` // 协程数
}

// metricsLog 指标环形缓冲（纯内存）。
type metricsLog struct {
	mu   sync.Mutex
	ring []MetricSample
	max  int
}

func newMetricsLog(max int) *metricsLog {
	if max <= 0 {
		max = 1440
	}
	return &metricsLog{ring: make([]MetricSample, 0, max), max: max}
}

func (m *metricsLog) add(s MetricSample) {
	m.mu.Lock()
	m.ring = append(m.ring, s)
	if len(m.ring) > m.max {
		// copy 裁剪而非 reslice：reslice 不释放底层数组头部（最坏驻留约 2 倍上限）
		k := len(m.ring) - m.max
		copy(m.ring, m.ring[k:])
		m.ring = m.ring[:m.max]
	}
	m.mu.Unlock()
}

func (m *metricsLog) all() []MetricSample {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MetricSample, len(m.ring))
	copy(out, m.ring)
	return out
}

// SetMax 动态调整容量上限（保留最新 max 条）。
func (m *metricsLog) SetMax(n int) {
	m.mu.Lock()
	if n <= 0 {
		n = 1440
	}
	m.max = n
	if len(m.ring) > m.max {
		// copy 裁剪而非 reslice：reslice 不释放底层数组头部（最坏驻留约 2 倍上限）
		k := len(m.ring) - m.max
		copy(m.ring, m.ring[k:])
		m.ring = m.ring[:m.max]
	}
	m.mu.Unlock()
}
