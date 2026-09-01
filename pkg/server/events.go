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

func newEventLog(max int, runID ...string) *eventLog {
	if max <= 0 {
		max = 1000
	}
	id := ""
	if len(runID) > 0 {
		id = runID[0]
	}
	return &eventLog{ring: make([]Event, 0, max), max: max, runID: id, sequence: &atomic.Uint64{}}
}

func newLifetimeEventLog(max int, runID string, sequence *atomic.Uint64) *eventLog {
	if sequence == nil {
		sequence = &atomic.Uint64{}
	}
	if max <= 0 {
		max = 1000
	}
	return &eventLog{ring: make([]Event, 0, max), max: max, runID: runID, sequence: sequence}
}

// addEvent 添加一条结构化快照。所有字段均为可选，time/kind/text 保持旧 API 兼容。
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
	if len(el.ring) > el.max {
		el.ring = el.ring[len(el.ring)-el.max:]
	}
	el.mu.Unlock()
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
