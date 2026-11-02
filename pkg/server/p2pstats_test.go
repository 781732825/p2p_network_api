package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestLifetimeStatsMonotonicAnnouncementAndView(t *testing.T) {
	l := newLifetimeStats()
	l.recordConnect(true, true, false, true, false, true, false, "")
	l.recordSwarmAnnouncement("file", 7, 100, 900, 3, 2)
	l.recordSwarmAnnouncement("file", 7, 100, 900, 3, 2)
	l.recordSwarmAnnouncement("file", 7, 80, 700, 1, 1)
	l.recordSwarmAnnouncement("file", 7, 140, 1200, 5, 4)
	l.recordSwarmCredit(512)

	view := l.view(time.Now(), 1, 2, true, 0, 0)
	if got := view["p2p_upload_bytes"].(uint64); got != 140 {
		t.Fatalf("p2p upload bytes=%d, want 140", got)
	}
	if got := view["p2p_download_bytes"].(uint64); got != 512 {
		t.Fatalf("p2p download bytes=%d, want 512", got)
	}
	if got := view["p2p_chunks"].(uint64); got != 5 {
		t.Fatalf("p2p chunks=%d, want 5", got)
	}
	if got := view["http_chunks"].(uint64); got != 4 {
		t.Fatalf("http chunks=%d, want 4", got)
	}
	udp := view["udp"].(p2pCounterView)
	if udp.Attempts != 1 || udp.Success != 1 || udp.SuccessRate != 100 {
		t.Fatalf("udp counter=%+v", udp)
	}
	sess := view["session"].(p2pCounterView)
	if sess.Attempts != 1 || sess.Failure != 1 || sess.Timeout != 1 {
		t.Fatalf("session counter=%+v", sess)
	}
	if len(l.samplesSnapshot()) != 0 {
		t.Fatal("new lifetime owner should not contain samples before sampling")
	}
	l.addSample(l.currentSample(time.Now()))
	if len(l.samplesSnapshot()) != 1 {
		t.Fatal("sample was not retained")
	}
}

func TestSwarmSeenCleanupRemovesStaleEntries(t *testing.T) {
	l := newLifetimeStats()
	l.recordSwarmAnnouncement("fileA", 1, 100, 900, 3, 2)
	l.recordSwarmAnnouncement("fileB", 2, 50, 400, 1, 1)
	// 强制把一条记录标记为过期（直接改 lastSeen）
	l.swarmMu.Lock()
	for k, v := range l.swarmSeen {
		if k == "fileA|1" {
			v.lastSeen = time.Now().Add(-2 * time.Hour)
			l.swarmSeen[k] = v
		}
	}
	l.swarmMu.Unlock()
	l.cleanupSwarmSeen()
	l.swarmMu.Lock()
	_, hasStale := l.swarmSeen["fileA|1"]
	_, hasFresh := l.swarmSeen["fileB|2"]
	l.swarmMu.Unlock()
	if hasStale {
		t.Fatal("stale swarmSeen entry was not cleaned up")
	}
	if !hasFresh {
		t.Fatal("fresh swarmSeen entry was incorrectly removed")
	}
	// 清理后再次累计：fileA 水位归零重新起步（100+50 已计入，清理后新增 150 全额再计）
	l.recordSwarmAnnouncement("fileA", 1, 150, 1000, 4, 3)
	if got := l.p2pUploadBytes.Load(); got != 300 {
		t.Fatalf("upload after cleanup=%d, want 300", got)
	}
}

func TestEventStructuredSnapshotCompatibility(t *testing.T) {
	seq := &atomic.Uint64{}
	el := newLifetimeEventLog(4, "run-1", seq)
	el.addEvent(Event{Kind: "connect", Text: "authorized", Status: "authorized", ActorID: 1, TargetID: 2})
	el.addEvent(Event{Kind: "system", Text: "ready"})
	latest := el.latest(2)
	if len(latest) != 2 {
		t.Fatalf("events=%d, want 2", len(latest))
	}
	for _, ev := range latest {
		if ev.Time.IsZero() || ev.EventID == "" || ev.RunID != "run-1" || ev.Kind == "" || ev.Text == "" {
			t.Fatalf("incomplete event=%+v", ev)
		}
	}
	if latest[1].EventID == latest[0].EventID {
		t.Fatal("event IDs must be unique")
	}
	data, err := json.Marshal(latest[0])
	if err != nil {
		t.Fatal(err)
	}
	var compat struct {
		Time time.Time `json:"time"`
		Kind string    `json:"kind"`
		Text string    `json:"text"`
	}
	if err := json.Unmarshal(data, &compat); err != nil {
		t.Fatal(err)
	}
	if compat.Kind == "" || compat.Text == "" || compat.Time.IsZero() {
		t.Fatalf("compatibility fields missing: %+v", compat)
	}
}

func TestP2PStatsRequiresManagedToken(t *testing.T) {
	fc := defaultConfig()
	s := &Server{
		closed:        make(chan struct{}),
		devices:       make(map[uint32]*device),
		swarmRegistry: newSwarmRegistry(),
		lifetime:      newLifetimeStats(),
		startedAt:     time.Now(),
	}
	s.fcPtr.Store(fc)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/p2p-stats", s.auth(s.apiP2PStats))
	unauthorized := httptest.NewRecorder()
	mux.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/p2p-stats", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d, want %d", unauthorized.Code, http.StatusUnauthorized)
	}

	token := systemToken(t, s)
	req := httptest.NewRequest(http.MethodGet, "/api/p2p-stats", bytes.NewReader(nil))
	req.Header.Set("X-Auth-Token", token)
	authorized := httptest.NewRecorder()
	mux.ServeHTTP(authorized, req)
	if authorized.Code != http.StatusOK {
		t.Fatalf("authorized status=%d, want %d: %s", authorized.Code, http.StatusOK, authorized.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(authorized.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"started_at", "uptime_sec", "udp", "tcp", "session", "fallback", "samples"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("p2p stats missing %q: %s", key, authorized.Body.String())
		}
	}
}
