package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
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
		webRL:         newRateLimiter(),
		punchAcks:     make(map[string]chan struct{}),
		punchAckAt:    make(map[string]time.Time),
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

// TestCleanupMemoryClearsStaleCachesOnly 清理内存：punchAcks 只清过期项，
// 限流桶全量清空，重放 nonce/挑战/连接授权按过期值清理（在途状态不得被误杀），
// swarm 清单与 presence 保留（客户端无自愈重申报路径）。
func TestCleanupMemoryClearsStaleCachesOnly(t *testing.T) {
	s := newOpsTestServer(defaultConfig()) // SigReplayMin 默认 1440 分钟
	now := time.Now()
	fileKey := strings.Repeat("a", 64)

	s.replaySeen["old"] = now.Add(-25 * time.Hour) // 超出重放窗口
	s.replaySeen["fresh"] = now
	s.punchAcks["stale"] = make(chan struct{})
	s.punchAckAt["stale"] = now.Add(-10 * time.Second)
	s.punchAcks["live"] = make(chan struct{})
	s.punchAckAt["live"] = now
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
	if _, ok := s.punchAcks["stale"]; ok {
		t.Fatal("过期的 punchAck 应被清除")
	}
	if _, ok := s.punchAcks["live"]; !ok {
		t.Fatal("在途 punchAck 不得被清除（否则在途 PUNCH_ACK 无法唤醒）")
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
	last := Event{}
	if latest := s.events.latest(1); len(latest) > 0 {
		last = latest[0]
	}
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
	s.punchAckAt["x"] = time.Now().Add(-10 * time.Second)
	unauth := httptest.NewRecorder()
	mux.ServeHTTP(unauth, httptest.NewRequest(http.MethodPost, "/api/cleanup", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("未认证状态=%d，应 401", unauth.Code)
	}
	if len(s.punchAcks) == 0 {
		t.Fatal("未认证请求不得触发清理")
	}

	req := httptest.NewRequest(http.MethodPost, "/api/cleanup", nil)
	req.Header.Set("X-Auth-Token", systemToken(t, s))
	ok := httptest.NewRecorder()
	mux.ServeHTTP(ok, req)
	if ok.Code != http.StatusOK {
		t.Fatalf("认证后状态=%d，应 200: %s", ok.Code, ok.Body.String())
	}
	if len(s.punchAcks) != 0 || len(s.punchAckAt) != 0 {
		t.Fatal("清理未生效")
	}

	getReq := httptest.NewRequest(http.MethodGet, "/api/cleanup", nil)
	getReq.Header.Set("X-Auth-Token", systemToken(t, s))
	get := httptest.NewRecorder()
	mux.ServeHTTP(get, getReq)
	if get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 状态=%d，应 405", get.Code)
	}
}

// Close 必须等到后台常驻循环退出，而不是"关完就返回"。
//
// 为什么重要：Close 返回后调用方会立刻释放端口、删临时目录、退出进程。
// 若 gcLoop 还在跑，它可能往已关闭的 groupDB 查询（ErrClosed），
// 或者 tcpObserveLoop 还在 Accept 已关闭的 listener 上——在测试里这表现为
// 偶发的 "use of closed network connection" 噪声，在生产里是退出时的竞态。
func TestCloseWaitsForBackgroundLoops(t *testing.T) {
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	s := newOpsTestServer(fc)

	var ran atomic.Int32
	blocked := make(chan struct{})
	s.goBG(func() {
		ran.Add(1)
		<-blocked // 模拟一个慢循环
	})

	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Close()
	}()
	select {
	case <-done:
		t.Fatal("Close 不应在后台循环退出前返回")
	case <-time.After(150 * time.Millisecond):
	}
	close(blocked)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("循环退出后 Close 应尽快完成")
	}
	if ran.Load() != 1 {
		t.Fatalf("循环应执行 1 次，实际 %d", ran.Load())
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("关闭耗时过长: %v", el)
	}
}

// 超时必须兜底：某个循环卡死不return，Close 也要在 closeWaitTimeout 后返回。
func TestCloseTimeoutOnStuckLoop(t *testing.T) {
	s := newOpsTestServer(defaultConfig())
	never := make(chan struct{})
	defer close(never)
	s.goBG(func() { <-never }) // 永不退出

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.closing.Store(true)
		s.waitBackground(100 * time.Millisecond)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waitBackground 超时后应返回，不得无限等待")
	}
}

// 进入关闭流程后不得再启动新循环（避免 Add/Wait 竞争）。
func TestGoBGRefusesAfterClosing(t *testing.T) {
	s := newOpsTestServer(defaultConfig())
	s.closing.Store(true)

	var ran atomic.Bool
	s.goBG(func() { ran.Store(true) })
	time.Sleep(50 * time.Millisecond)
	if ran.Load() {
		t.Error("已进入关闭流程时不应再启动后台循环")
	}
}
