package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newOpsTestServer 构造带全部缓存结构的最小 Server（不启网络），供清理/采样类测试复用。
func newOpsTestServer(fc *FileConfig) *Server {
	if fc == nil {
		fc = defaultConfig()
	}
	lt := newLifetimeStats()
	s := &Server{
		logf:          func(string, ...any) {},
		devices:       make(map[uint32]*device),
		chalsByKey:    make(map[string]*challenge),
		rl:            newRateLimiter(),
		punchAcks:     make(map[string]chan struct{}),
		closed:        make(chan struct{}),
		replaySeen:    make(map[string]time.Time),
		connectAuth:   make(map[string]*connectAuth),
		events:        newLifetimeEventLog(fc.EventMax, lt.runID, &lt.eventSeq),
		loginGuard:    newLoginGuard(),
		metrics:       newMetricsLog(fc.MetricsMax),
		swarmRegistry: newSwarmRegistry(),
		lifetime:      lt,
		startedAt:     time.Now(),
	}
	s.fcPtr.Store(fc)
	return s
}

// TestCleanupMemoryClearsStaleCachesOnly 清理内存：punchAcks/限流桶全量清空，
// 重放 nonce/挑战/连接授权按过期值清理（在途状态不得被误杀），
// swarm 清单与 presence 保留（客户端无自愈重申报路径）。
func TestCleanupMemoryClearsStaleCachesOnly(t *testing.T) {
	s := newOpsTestServer(defaultConfig()) // SigReplayMin 默认 1440 分钟
	now := time.Now()
	fileKey := strings.Repeat("a", 64)

	s.replaySeen["old"] = now.Add(-25 * time.Hour) // 超出重放窗口
	s.replaySeen["fresh"] = now
	s.punchAcks["n1"] = make(chan struct{})
	s.punchAcks["n2"] = make(chan struct{})
	s.chalsByKey["expired"] = &challenge{expire: now.Add(-time.Minute)}
	s.chalsByKey["live"] = &challenge{expire: now.Add(time.Hour)}
	s.connectAuth["expired"] = &connectAuth{expire: now.Add(-time.Minute)}
	s.connectAuth["live"] = &connectAuth{expire: now.Add(time.Hour)}
	s.rl.allow("bucket", 1, time.Minute)
	s.loginGuard.fail("10.0.0.1") // 刚失败：防爆破窗口内应保留
	s.loginGuard.mu.Lock()
	s.loginGuard.fails["10.0.0.9"] = &loginFail{lastFail: now.Add(-time.Hour)}
	s.loginGuard.mu.Unlock()
	s.swarmRegistry.registerManifestErr(swarmManifestJSON{FileKey: fileKey, ChunkHashes: []string{"h"}}, "g")
	s.swarmRegistry.setPresence(7, "g")
	s.swarmRegistry.mu.Lock()
	sf := s.swarmRegistry.files[fileKey]
	sf.Peers[9] = &swarmPeerEntry{NodeID: 9, LastSeen: now.Add(-2 * time.Hour)} // 超 peerExpiry=30min
	sf.Peers[8] = &swarmPeerEntry{NodeID: 8, LastSeen: now}
	s.swarmRegistry.creditSeen["stale"] = creditRecord{at: now.Add(-time.Hour)}
	s.swarmRegistry.creditSeen["hot"] = creditRecord{at: now}
	s.swarmRegistry.mu.Unlock()

	s.cleanupMemory()

	if _, ok := s.replaySeen["old"]; ok {
		t.Fatal("超出重放窗口的 nonce 应被清除")
	}
	if _, ok := s.replaySeen["fresh"]; !ok {
		t.Fatal("窗口内 nonce 不得被清除（全量清空会放行重放）")
	}
	if len(s.punchAcks) != 0 {
		t.Fatalf("punchAcks 应全量清空，仍有 %d 条", len(s.punchAcks))
	}
	if _, ok := s.chalsByKey["expired"]; ok {
		t.Fatal("过期挑战应被清除")
	}
	if _, ok := s.chalsByKey["live"]; !ok {
		t.Fatal("在途挑战不得被清除（在途 ConnectReq 会被误拒）")
	}
	if _, ok := s.connectAuth["expired"]; ok {
		t.Fatal("过期连接授权应被清除")
	}
	if _, ok := s.connectAuth["live"]; !ok {
		t.Fatal("在途连接授权不得被清除")
	}
	if len(s.rl.entries) != 0 {
		t.Fatalf("限流桶应全量清空，仍有 %d 条", len(s.rl.entries))
	}
	s.loginGuard.mu.Lock()
	_, freshFail := s.loginGuard.fails["10.0.0.1"]
	_, staleFail := s.loginGuard.fails["10.0.0.9"]
	s.loginGuard.mu.Unlock()
	if !freshFail {
		t.Fatal("刚失败的登录记录应保留（防爆破窗口）")
	}
	if staleFail {
		t.Fatal("陈旧登录失败记录应被清除")
	}
	s.swarmRegistry.mu.Lock()
	_, hasFile := s.swarmRegistry.files[fileKey]
	_, hasPeerStale := s.swarmRegistry.files[fileKey].Peers[9]
	_, hasPeerLive := s.swarmRegistry.files[fileKey].Peers[8]
	_, hasCreditStale := s.swarmRegistry.creditSeen["stale"]
	_, hasCreditHot := s.swarmRegistry.creditSeen["hot"]
	_, hasPresence := s.swarmRegistry.presence[7]
	s.swarmRegistry.mu.Unlock()
	if !hasFile || !hasPresence {
		t.Fatal("swarm 清单与 presence 不得被清理（客户端无自愈重申报路径）")
	}
	if hasPeerStale {
		t.Fatal("超时 peer 应被清扫")
	}
	if !hasPeerLive {
		t.Fatal("活跃 peer 不得被清扫")
	}
	if hasCreditStale {
		t.Fatal("过期 credit 记账记录应被清除")
	}
	if !hasCreditHot {
		t.Fatal("窗口内 credit 记账记录不得被清除")
	}
	s.events.mu.Lock()
	last := Event{}
	if n := len(s.events.ring); n > 0 {
		last = s.events.ring[n-1]
	}
	s.events.mu.Unlock()
	if last.Result != "memory_cleaned" {
		t.Fatalf("应记录 memory_cleaned 事件，实际 %+v", last)
	}
}

// TestApiCleanupRequiresAuth apiCleanup 端点：未认证 401 不触发清理；
// 认证后执行清理返回 ok；非 POST 405。
func TestApiCleanupRequiresAuth(t *testing.T) {
	s := newOpsTestServer(defaultConfig())
	mux := http.NewServeMux()
	mux.HandleFunc("/api/cleanup", s.auth(s.apiCleanup))

	s.punchAcks["x"] = make(chan struct{})
	unauth := httptest.NewRecorder()
	mux.ServeHTTP(unauth, httptest.NewRequest(http.MethodPost, "/api/cleanup", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("未认证状态=%d，应 401", unauth.Code)
	}
	if len(s.punchAcks) == 0 {
		t.Fatal("未认证请求不得触发清理")
	}

	req := httptest.NewRequest(http.MethodPost, "/api/cleanup", nil)
	req.Header.Set("X-Auth-Token", newToken())
	ok := httptest.NewRecorder()
	mux.ServeHTTP(ok, req)
	if ok.Code != http.StatusOK {
		t.Fatalf("认证后状态=%d，应 200: %s", ok.Code, ok.Body.String())
	}
	if len(s.punchAcks) != 0 {
		t.Fatal("清理未生效")
	}

	getReq := httptest.NewRequest(http.MethodGet, "/api/cleanup", nil)
	getReq.Header.Set("X-Auth-Token", newToken())
	get := httptest.NewRecorder()
	mux.ServeHTTP(get, getReq)
	if get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 状态=%d，应 405", get.Code)
	}
}
