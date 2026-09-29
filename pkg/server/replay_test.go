package server

import (
	"encoding/binary"
	"testing"
	"time"
)

// 回归：此前先插入 nonce 再判硬上限，超限后惰性清理永不可达——
// map 每包 +1 无界增长、所有新包被当重放丢弃。修复后超限必须
// 拒收且不插入，且过期条目仍可被清理回收。
func TestReplayOKCapRejectsWithoutGrowing(t *testing.T) {
	fc := defaultConfig()
	s := &Server{replaySeen: make(map[string]time.Time)}
	s.fcPtr.Store(fc)

	now := time.Now()
	key := make([]byte, 8)
	for i := 0; i < maxReplaySeen; i++ {
		binary.BigEndian.PutUint32(key[:4], uint32(i))
		s.replaySeen[string(key)] = now
	}
	if len(s.replaySeen) != maxReplaySeen {
		t.Fatalf("precondition: filled=%d want %d", len(s.replaySeen), maxReplaySeen)
	}

	// 满表 + 全部未过期：新 nonce 拒收且 map 不再增长
	filled := len(s.replaySeen)
	before := filled
	ok, stale := s.replayOK(now.Unix(), make([]byte, 16))
	if ok || stale {
		t.Fatalf("over-cap fresh nonce: ok=%v stale=%v, want false,false", ok, stale)
	}
	if after := len(s.replaySeen); after != before {
		t.Fatalf("rejected nonce must not be inserted: %d -> %d", before, after)
	}

	// 过期条目应能被清理回收，随后恢复接收（窗口默认 1440 分钟，须回拨超出窗口）
	for k, t0 := range s.replaySeen {
		s.replaySeen[k] = t0.Add(-25 * time.Hour)
	}
	s.replaySwept = now.Add(-time.Hour) // 解除清理限频，强制本轮全表扫
	ok, stale = s.replayOK(now.Unix(), make([]byte, 16))
	if !ok || stale {
		t.Fatalf("after sweep: ok=%v stale=%v, want true,false", ok, stale)
	}
	if after := len(s.replaySeen); after >= filled {
		t.Fatalf("expired entries must be swept: size=%d still >= filled=%d", after, filled)
	}
}

// 正常路径：同一 nonce 二次出现判重放，不同 nonce 放行。
func TestReplayOKDuplicates(t *testing.T) {
	fc := defaultConfig()
	s := &Server{replaySeen: make(map[string]time.Time)}
	s.fcPtr.Store(fc)

	nonce := []byte{1, 2, 3, 4}
	if ok, stale := s.replayOK(time.Now().Unix(), nonce); !ok || stale {
		t.Fatalf("first use: ok=%v stale=%v, want true,false", ok, stale)
	}
	if ok, _ := s.replayOK(time.Now().Unix(), nonce); ok {
		t.Fatal("replayed nonce must be rejected")
	}
	if ok, _ := s.replayOK(time.Now().Unix(), []byte{5, 6, 7, 8}); !ok {
		t.Fatal("fresh nonce must be accepted")
	}
}
