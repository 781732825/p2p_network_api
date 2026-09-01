package server

import (
	"math/rand"
	"testing"
)

// TestAllocIDGrowth 低位段占用超 80% 后自动升级 ID 位数。
func TestAllocIDGrowth(t *testing.T) {
	newServer := func() *Server {
		return &Server{
			devices: make(map[uint32]*device),
			idCount: make(map[int]int),
			rng:     rand.New(rand.NewSource(1)),
		}
	}

	// 新服务器 → 4 位
	s := newServer()
	if id := s.allocID(); id < 1000 || id > 9999 {
		t.Fatalf("fresh server should allocate 4-digit id, got %d", id)
	}

	// 占满 4 位段至阈值以上（7200/9000 = 80%）→ 升到 5 位
	s = newServer()
	for i := 0; i < 7200; i++ {
		id := uint32(1000 + i)
		s.devices[id] = &device{}
		s.idCount[idDigits(id)]++
	}
	if id := s.allocID(); id < 10000 || id > 99999 {
		t.Fatalf("expected 5-digit id after 4-digit saturation, got %d", id)
	}

	// 4~8 位全占满 → 兜底 9 位
	s = newServer()
	s.idCount = map[int]int{4: 9000, 5: 90000, 6: 900000, 7: 9000000, 8: 90000000}
	if id := s.allocID(); id < 100000000 {
		t.Fatalf("expected 9-digit fallback id, got %d", id)
	}
}
