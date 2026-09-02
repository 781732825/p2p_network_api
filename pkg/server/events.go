package server

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Event 管理台历史事件。
type Event struct {
	Time       time.Time `json:"time"`
	Kind       string    `json:"kind"` // register/login/connect/keyfail/system/manage
	Text       string    `json:"text"`
	EventID    string    `json:"event_id,omitempty"`
	RunID      string    `json:"run_id,omitempty"`
	Status     string    `json:"status,omitempty"`
	Result     string    `json:"result,omitempty"`
	Transport  string    `json:"transport,omitempty"`
	ActorID    uint32    `json:"actor_id,omitempty"`
	ActorName  string    `json:"actor_name,omitempty"`
	ActorAddr  string    `json:"actor_addr,omitempty"`
	TargetID   uint32    `json:"target_id,omitempty"`
	TargetName string    `json:"target_name,omitempty"`
	TargetAddr string    `json:"target_addr,omitempty"`
	Group      string    `json:"group,omitempty"`
	OS         string    `json:"os,omitempty"`
	Arch       string    `json:"arch,omitempty"`
	Version    string    `json:"version,omitempty"`
	Error      string    `json:"error,omitempty"`
	LatencyMS  int64     `json:"latency_ms,omitempty"`
}

// eventLog 事件环形缓冲（纯内存）。
type eventLog struct {
	mu       sync.Mutex
	ring     []Event
	max      int
	runID    string
	sequence *atomic.Uint64
}

func newLifetimeEventLog(max int, runID string, sequence *atomic.Uint64) *eventLog {
	if sequence == nil {
		sequence = &atomic.Uint64{}
	}
	// max <= 0 表示不限制（仅受内存约束）；运行时可通过 SetMax 动态调整。
	if max < 0 {
		max = 0
	}
	return &eventLog{ring: make([]Event, 0, max), max: max, runID: runID, sequence: sequence}
}

func (el *eventLog) addEvent(ev Event) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	if el.sequence == nil {
		el.sequence = &atomic.Uint64{}
	}
	if ev.EventID == "" {
		seq := el.sequence.Add(1)
		if el.runID != "" {
			ev.EventID = fmt.Sprintf("%s-%d", el.runID, seq)
		} else {
			ev.EventID = fmt.Sprintf("event-%d", seq)
		}
	}
	if ev.RunID == "" {
		ev.RunID = el.runID
	}
	el.mu.Lock()
	el.ring = append(el.ring, ev)
	trimEventRing(el)
	el.mu.Unlock()
}

// trimEventRing 把 ring 裁剪到 max 条。直接 reslice（ring[n-max:]）不释放
// 底层数组头部——最坏驻留约 2 倍上限的内存且周期性扩容复制；copy 到满容量
// 前缀让被淘汰条目可被 GC 回收。
func trimEventRing(el *eventLog) {
	if el.max <= 0 || len(el.ring) <= el.max {
		return
	}
	k := len(el.ring) - el.max
	copy(el.ring, el.ring[k:])
	el.ring = el.ring[:el.max]
}

// addEvent 统一写入服务端结构化事件；测试和精简 Server 实例可能没有事件日志。
func (s *Server) addEvent(ev Event) {
	if s != nil && s.events != nil {
		s.events.addEvent(ev)
	}
}

func (el *eventLog) add(kind, text string) {
	el.addEvent(Event{Kind: kind, Text: text})
}

// SetMax 动态调整事件保留上限（0=不限制，可随时切换）。
func (el *eventLog) SetMax(n int) {
	el.mu.Lock()
	if n < 0 {
		n = 0
	}
	el.max = n
	trimEventRing(el)
	el.mu.Unlock()
}

func (el *eventLog) latest(n int) []Event {
	el.mu.Lock()
	defer el.mu.Unlock()
	if n <= 0 || n > len(el.ring) {
		n = len(el.ring)
	}
	out := make([]Event, n)
	copy(out, el.ring[len(el.ring)-n:])
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func (el *eventLog) count() int {
	el.mu.Lock()
	defer el.mu.Unlock()
	return len(el.ring)
}

// currentMax 线程安全读取当前保留上限（0=不限制）。
func (el *eventLog) currentMax() int {
	el.mu.Lock()
	defer el.mu.Unlock()
	return el.max
}
