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
// 头索引环形存储：addEvent 恒 O(1)——此前满环后每条事件整体 memmove
// （EventMax 可配 10 万，热路径单条 ~30MB 拷贝且持锁）。
type eventLog struct {
	mu       sync.Mutex
	buf      []Event // cap == max（max>0 时）；head==0 且 len<cap 为填充期，len==cap 后进入环形覆盖
	head     int     // 最老条目的物理下标（仅环形期非 0）
	max      int     // 0 = 不限制（退化为无界追加）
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
	return &eventLog{buf: make([]Event, 0, max), max: max, runID: runID, sequence: sequence}
}

// physicalIdx 逻辑下标（0=最老）→ 物理下标。调用方须持锁。
func (el *eventLog) physicalIdx(i int) int {
	return (el.head + i) % cap(el.buf)
}

// orderedLocked 按最老→最新返回全部有效条目的拷贝。调用方须持锁。
func (el *eventLog) orderedLocked() []Event {
	out := make([]Event, len(el.buf))
	for i := range el.buf {
		out[i] = el.buf[el.physicalIdx(i)]
	}
	return out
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
	defer el.mu.Unlock()
	if el.max <= 0 || len(el.buf) < el.max {
		el.buf = append(el.buf, ev)
		return
	}
	// 环满：覆盖最老条目，head 前移（O(1)，不再整体搬移）
	el.buf[el.head] = ev
	el.head = (el.head + 1) % el.max
}

// addEvent 统一写入服务端结构化事件；测试和精简 Server 实例可能没有事件日志。
func (s *Server) addEvent(ev Event) {
	if s != nil && s.events != nil {
		s.events.addEvent(ev)
	}
}

// SetMax 动态调整事件保留上限（0=不限制，可随时切换）。
// 重建为 head==0 的规范态：保留最新 min(len, n) 条原有顺序。
func (el *eventLog) SetMax(n int) {
	el.mu.Lock()
	defer el.mu.Unlock()
	if n < 0 {
		n = 0
	}
	ord := el.orderedLocked()
	if n > 0 && len(ord) > n {
		ord = ord[len(ord)-n:]
	}
	el.max = n
	el.head = 0
	el.buf = make([]Event, len(ord), max(n, len(ord)))
	copy(el.buf, ord)
}

func (el *eventLog) latest(n int) []Event {
	el.mu.Lock()
	defer el.mu.Unlock()
	total := len(el.buf)
	if n <= 0 || n > total {
		n = total
	}
	out := make([]Event, n)
	// 最新→最老直接落位，免去再反转
	for i := 0; i < n; i++ {
		out[i] = el.buf[el.physicalIdx(total-1-i)]
	}
	return out
}

func (el *eventLog) count() int {
	el.mu.Lock()
	defer el.mu.Unlock()
	return len(el.buf)
}

// currentMax 线程安全读取当前保留上限（0=不限制）。
func (el *eventLog) currentMax() int {
	el.mu.Lock()
	defer el.mu.Unlock()
	return el.max
}
