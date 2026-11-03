package swarm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseContentRange(t *testing.T) {
	cases := []struct {
		in          string
		ok          bool
		s, e, total int64
	}{
		{"bytes 0-0/10", true, 0, 0, 10},
		{"bytes 10-19/100", true, 10, 19, 100},
		{"bytes 0-1/*", false, 0, 0, 0},
		{"bytes 1-0/10", false, 0, 0, 0},
		{"bytes 0-10/10", false, 0, 0, 0},
		{"", false, 0, 0, 0},
	}
	for _, tc := range cases {
		s, e, total, ok := parseContentRange(tc.in)
		if ok != tc.ok || s != tc.s || e != tc.e || total != tc.total {
			t.Errorf("parseContentRange(%q) = %d,%d,%d,%v", tc.in, s, e, total, ok)
		}
	}
}

func TestFetchRangeStrictValidation(t *testing.T) {
	data := []byte("0123456789")
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 2-5/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[2:6])
	}))
	defer good.Close()
	got, err := fetchRange(context.Background(), good.URL, 2, 4, int64(len(data)))
	if err != nil || !bytes.Equal(got, data[2:6]) {
		t.Fatalf("valid range failed: %v got=%q", err, got)
	}

	badRange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[:4])
	}))
	defer badRange.Close()
	if _, err := fetchRange(context.Background(), badRange.URL, 2, 4, int64(len(data))); err == nil {
		t.Fatal("mismatched Content-Range should fail")
	}

	full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer full.Close()
	if _, err := fetchRange(context.Background(), full.URL, 2, 4, int64(len(data))); err == nil {
		t.Fatal("200 full response must not be accepted as a range")
	}
}

func TestProbeRangeRequiresOneByteAndContentRange(t *testing.T) {
	data := []byte("abcdefgh")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Fatalf("probe range header = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 0-0/8")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[:1])
	}))
	defer srv.Close()
	cap := probeRange(context.Background(), http.DefaultClient, srv.URL)
	if !cap.supported || cap.total != int64(len(data)) {
		t.Fatalf("probe = %+v", cap)
	}
}

type fakeFetcher struct {
	mu      sync.Mutex
	chunks  map[int][]byte
	calls   []int
	bad     int
	good    int
	closed  bool
	delay   time.Duration
	failErr error // 非空时所有请求返回该错误（模拟离线/无响应节点）
}

func (f *fakeFetcher) RequestChunk(_ string, idx int, _ time.Duration) ([]byte, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, idx)
	if f.failErr != nil {
		return nil, f.failErr
	}
	return append([]byte(nil), f.chunks[idx]...), nil
}
func (f *fakeFetcher) Close()           { f.mu.Lock(); f.closed = true; f.mu.Unlock() }
func (f *fakeFetcher) ReportBad()       { f.mu.Lock(); f.bad++; f.mu.Unlock() }
func (f *fakeFetcher) ReportGood(n int) { f.mu.Lock(); f.good += n; f.mu.Unlock() }

// fakeTrackerServer 可变的 /swarm/peers 假 tracker：peers 列表与故障开关可变。
type fakeTrackerServer struct {
	mu    sync.Mutex
	peers []PeerInfo
	fail  bool
	srv   *httptest.Server
}

func newFakeTrackerServer() *fakeTrackerServer {
	ft := &fakeTrackerServer{}
	ft.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ft.mu.Lock()
		defer ft.mu.Unlock()
		if ft.fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"peers": ft.peers})
	}))
	return ft
}
func (ft *fakeTrackerServer) setPeers(ps ...PeerInfo) {
	ft.mu.Lock()
	ft.peers = append([]PeerInfo(nil), ps...)
	ft.mu.Unlock()
}
func (ft *fakeTrackerServer) setFail(on bool) {
	ft.mu.Lock()
	ft.fail = on
	ft.mu.Unlock()
}
func (ft *fakeTrackerServer) Close() { ft.srv.Close() }

// TestRefreshPeersEvictsServerSweptPeers 回归：服务器已剔除的 peer（离线超时
// 被清扫）须被移出调度器并关闭会话；瞬时拨号失败须在下次刷新重试；
// tracker 查询失败时不得剔除任何本地候选。
func TestRefreshPeersEvictsServerSweptPeers(t *testing.T) {
	ft := newFakeTrackerServer()
	defer ft.Close()
	ft.setPeers(PeerInfo{NodeID: 7, Bitmap: []byte{0x01}})

	fetch7 := &fakeFetcher{}
	var dials int
	var mu sync.Mutex
	d := NewSwarmDownloader(DownloadConfig{
		FileKey: strings.Repeat("a", 64),
		Tracker: NewTrackerClient(ft.srv.URL, ""),
		Dialer: func(id uint32, _ string) (ChunkFetcher, error) {
			mu.Lock()
			dials++
			mu.Unlock()
			if id == 7 {
				return fetch7, nil
			}
			return nil, fmt.Errorf("dial failed")
		},
		NodeID: 99,
	}, nil)
	sched := newPeerScheduler(nil)
	existing := make(map[uint32]bool)

	d.refreshPeers(context.Background(), sched, existing)
	if got := sched.snapshot(); len(got) != 1 || got[0].id != 7 {
		t.Fatalf("first refresh should dial peer 7: %v", got)
	}
	if !existing[7] {
		t.Fatal("dialed peer should be marked existing")
	}

	// tracker 查询失败：不剔除（瞬时网络错误不得清空候选）
	ft.setFail(true)
	d.lastRefresh = time.Now().Add(-6 * time.Second)
	d.refreshPeers(context.Background(), sched, existing)
	if got := sched.snapshot(); len(got) != 1 {
		t.Fatalf("query failure must not evict peers: %v", got)
	}

	// 服务器剔除 7（30 分钟无公告清扫）：本地 handle 移除 + 会话关闭 + 标记清除
	ft.setFail(false)
	ft.setPeers()
	d.lastRefresh = time.Now().Add(-6 * time.Second)
	d.refreshPeers(context.Background(), sched, existing)
	if got := sched.snapshot(); len(got) != 0 {
		t.Fatalf("server-swept peer must be evicted: %v", got)
	}
	fetch7.mu.Lock()
	closed := fetch7.closed
	fetch7.mu.Unlock()
	if !closed {
		t.Fatal("evicted peer fetcher must be closed")
	}
	if existing[7] {
		t.Fatal("evicted peer must be removed from existing (re-appearance re-dials)")
	}

	// 服务器重新出现 peer 8，拨号持续失败：不得永久排除，每次刷新都重试
	ft.setPeers(PeerInfo{NodeID: 8})
	for i := 0; i < 2; i++ {
		d.lastRefresh = time.Now().Add(-6 * time.Second)
		d.refreshPeers(context.Background(), sched, existing)
	}
	mu.Lock()
	gotDials := dials
	mu.Unlock()
	if gotDials != 3 { // 7 一次 + 8 两次
		t.Fatalf("failed dial should be retried on later refreshes: dials=%d", gotDials)
	}
	if existing[8] {
		t.Fatal("failed dial must not mark peer existing")
	}
}

func TestPeerSchedulerBitmapAndHealth(t *testing.T) {
	good := &peerHandle{id: 1, info: PeerInfo{Bitmap: []byte{0x01}}, fetcher: &fakeFetcher{}}
	unknown := &peerHandle{id: 2, info: PeerInfo{}, fetcher: &fakeFetcher{}}
	s := newPeerScheduler([]*peerHandle{unknown, good})
	got := s.candidates(0)
	if len(got) != 2 || got[0] != good {
		t.Fatalf("bitmap owner should be first: %#v", got)
	}
	s.success(good)
	s.failure(unknown, false)
	got = s.candidates(0)
	if len(got) == 0 || got[0] != good {
		t.Fatalf("healthy peer should outrank failed peer: %#v", got)
	}
}

func TestSwarmDownloaderUsesManifestWithoutHTTP(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 8)
	h := sha256.Sum256(data)
	chunkHash := sha256.Sum256(data[:4])
	chunkHash2 := sha256.Sum256(data[4:])
	fetch := &fakeFetcher{chunks: map[int][]byte{0: data[:4], 1: data[4:]}}
	cfg := DownloadConfig{
		URL:            "http://127.0.0.1:1/unreachable",
		FileKey:        hex.EncodeToString(h[:]),
		OutputPath:     filepath.Join(t.TempDir(), "out.bin"),
		ChunkSize:      4,
		ManifestSize:   int64(len(data)),
		ManifestHashes: []string{hex.EncodeToString(chunkHash[:]), hex.EncodeToString(chunkHash2[:])},
		PeerInfos:      []PeerInfo{{NodeID: 7, Bitmap: []byte{0x03}}},
		Dialer:         func(uint32, string) (ChunkFetcher, error) { return fetch, nil },
		NodeID:         99,
		Workers:        2,
	}
	if err := NewSwarmDownloader(cfg, nil).Run(); err != nil {
		t.Fatalf("manifest-only P2P failed: %v", err)
	}
	got, err := os.ReadFile(cfg.OutputPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("output mismatch: %v %q", err, got)
	}
}

func TestWholeFallbackWithoutContentLength(t *testing.T) {
	data := []byte("chunked-response-data")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "out.bin")
	tk := &DownloadTask{URL: srv.URL, OutputPath: out}
	if err := DownloadFile(tk, 1, nil); err != nil {
		t.Fatalf("whole fallback failed: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("whole output = %q, err=%v", got, err)
	}
}

func TestDownloadTaskCancellationCannotBecomeDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "4")
			return
		}
		once.Do(func() { close(started) })
		<-r.Context().Done()
	}))
	defer srv.Close()
	tk := &DownloadTask{URL: srv.URL, OutputPath: filepath.Join(t.TempDir(), "out.bin")}
	if err := tk.SetContext(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- DownloadFile(tk, 1, nil) }()
	select {
	case <-started:
		tk.Cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not stop download")
	}
	if tk.State() != "error" {
		t.Fatalf("cancelled task state = %q", tk.State())
	}
}

// TestPeerSchedulerEvictsSlowPeer 净失败剔除语义：成功一次抵消一次失败，
// 非坏块净失败达 evictAfterFailures 才剔除并关闭会话；坏块路径不按阈值
// 自动剔除（由调用方显式移除）。
func TestPeerSchedulerEvictsSlowPeer(t *testing.T) {
	fetch := &fakeFetcher{}
	p := &peerHandle{id: 5, fetcher: fetch}
	s := newPeerScheduler([]*peerHandle{p})

	// 连续两次失败（阈值是 3，所以都还不该驱逐）。
	// 注意 failure() 有副作用，必须真的调用两次：写成
	// `if s.failure(...) || s.failure(...)` 会在左侧为 false 时才求值右侧，
	// 语义上虽然调了两次，但读起来像重复表达式（staticcheck SA4000 会报），
	// 且一旦左侧变成 true 就只调了一次——显式分开更清楚。
	if s.failure(p, false) {
		t.Fatal("below threshold must not evict (1st)")
	}
	if s.failure(p, false) {
		t.Fatal("below threshold must not evict (2nd)")
	}
	if got := s.snapshot(); len(got) != 1 || got[0] != p {
		t.Fatalf("peer must stay before threshold: %v", got)
	}
	s.success(p) // 成功一次抵消一次失败：净失败回到 1（2 次失败 - 1 次成功）
	if s.failure(p, false) {
		t.Fatal("net failure reset by success must not evict yet")
	}
	if got := s.snapshot(); len(got) != 1 || got[0] != p {
		t.Fatalf("peer must stay while net failures below threshold: %v", got)
	}
	if !s.failure(p, false) {
		t.Fatal("net failures reaching threshold must evict")
	}
	if got := s.snapshot(); len(got) != 0 {
		t.Fatalf("evicted peer must leave scheduler: %v", got)
	}
	fetch.mu.Lock()
	closed := fetch.closed
	fetch.mu.Unlock()
	if !closed {
		t.Fatal("evicted peer session must be closed")
	}

	bad := &peerHandle{id: 6, fetcher: &fakeFetcher{}}
	s2 := newPeerScheduler([]*peerHandle{bad})
	for i := 0; i < evictAfterFailures; i++ {
		if s2.failure(bad, true) {
			t.Fatal("bad failures must not evict via threshold (caller removes)")
		}
	}
	if got := s2.snapshot(); len(got) != 1 || got[0] != bad {
		t.Fatalf("bad-failing peer stays until caller removes: %v", got)
	}
}

// TestDownloadEvictsDeadPeerFailsFast 唯一 peer 持续失败且无 HTTP 兜底：
// 净失败达阈值即剔除并快速失败，最终错误须指明剔除原因而非裸超时。
func TestDownloadEvictsDeadPeerFailsFast(t *testing.T) {
	fetch := &fakeFetcher{failErr: errors.New("connection reset")}
	cfg := DownloadConfig{
		FileKey:      strings.Repeat("a", 64),
		OutputPath:   filepath.Join(t.TempDir(), "out.bin"),
		ChunkSize:    4,
		ManifestSize: 4,
		PeerInfos:    []PeerInfo{{NodeID: 7, Bitmap: []byte{0x01}}},
		Dialer:       func(uint32, string) (ChunkFetcher, error) { return fetch, nil },
		NodeID:       99,
	}
	start := time.Now()
	err := NewSwarmDownloader(cfg, nil).Run()
	if err == nil {
		t.Fatal("dead peer without HTTP fallback must fail")
	}
	for _, want := range []string{"对端 7", "已剔除", "connection reset"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should contain %q", err.Error(), want)
		}
	}
	fetch.mu.Lock()
	calls, closed := len(fetch.calls), fetch.closed
	fetch.mu.Unlock()
	if calls != evictAfterFailures {
		t.Fatalf("evicted peer should be tried exactly %d times, got %d", evictAfterFailures, calls)
	}
	if !closed {
		t.Fatal("evicted peer session must be closed")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("no-tracker eviction should fail fast, took %v", elapsed)
	}
}

// TestDownloadEvictsSlowPeerOtherPeerServes 慢速节点（持续失败）在下载中途
// 被剔除，其余健康节点接手完成下载。慢速节点声明持有位图（优先被调度），
// 健康节点位图未知（后备）；workers=1 且慢速节点延迟 > 退避时长，保证每个
// 块轮次都会先试慢速节点，时序确定。
func TestDownloadEvictsSlowPeerOtherPeerServes(t *testing.T) {
	data := bytes.Repeat([]byte("z"), 12)
	hashes := make([]string, 3)
	for i := range hashes {
		sum := sha256.Sum256(data[i*4 : (i+1)*4])
		hashes[i] = hex.EncodeToString(sum[:])
	}
	dead := &fakeFetcher{delay: 150 * time.Millisecond, failErr: errors.New("i/o timeout")}
	// 健康节点延迟(120ms) > 失败退避(100ms)：每个块轮次开始时慢速节点必然
	// 已过退避期，保证 3 个块恰好消耗 3 次失败后触发剔除
	good := &fakeFetcher{delay: 120 * time.Millisecond, chunks: map[int][]byte{0: data[:4], 1: data[4:8], 2: data[8:12]}}
	cfg := DownloadConfig{
		FileKey:        strings.Repeat("b", 64),
		OutputPath:     filepath.Join(t.TempDir(), "out.bin"),
		ChunkSize:      4,
		ManifestSize:   int64(len(data)),
		ManifestHashes: hashes,
		PeerInfos:      []PeerInfo{{NodeID: 7, Bitmap: []byte{0x07}}, {NodeID: 8}},
		Dialer: func(id uint32, _ string) (ChunkFetcher, error) {
			if id == 7 {
				return dead, nil
			}
			return good, nil
		},
		NodeID:  99,
		Workers: 1,
	}
	if err := NewSwarmDownloader(cfg, nil).Run(); err != nil {
		t.Fatalf("download should complete via healthy peer: %v", err)
	}
	got, err := os.ReadFile(cfg.OutputPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("output mismatch: %v %q", err, got)
	}
	dead.mu.Lock()
	calls, closed := len(dead.calls), dead.closed
	dead.mu.Unlock()
	if calls != evictAfterFailures || !closed {
		t.Fatalf("slow peer should be evicted after %d tries: calls=%d closed=%v",
			evictAfterFailures, calls, closed)
	}
}

// TestDownloadRecoversAfterEvictionViaRefresh 慢速节点被剔除后调度器清空：
// 有 tracker 时任务等待新源刷新接入（而不是立即失败）；被剔除节点虽仍被
// tracker 公告，但本任务内不会被重拨（existing 标记保留，跨任务不受影响）。
func TestDownloadRecoversAfterEvictionViaRefresh(t *testing.T) {
	data := bytes.Repeat([]byte("y"), 8)
	hashes := make([]string, 2)
	for i := range hashes {
		sum := sha256.Sum256(data[i*4 : (i+1)*4])
		hashes[i] = hex.EncodeToString(sum[:])
	}
	dead := &fakeFetcher{failErr: errors.New("no route")}
	good := &fakeFetcher{chunks: map[int][]byte{0: data[:4], 1: data[4:]}}
	ft := newFakeTrackerServer()
	defer ft.Close()
	ft.setPeers(PeerInfo{NodeID: 7, Bitmap: []byte{0x03}}) // 初始只有慢速节点 7

	var mu sync.Mutex
	dials := map[uint32]int{}
	d := NewSwarmDownloader(DownloadConfig{
		FileKey:        strings.Repeat("c", 64),
		OutputPath:     filepath.Join(t.TempDir(), "out.bin"),
		ChunkSize:      4,
		ManifestSize:   int64(len(data)),
		ManifestHashes: hashes,
		Tracker:        NewTrackerClient(ft.srv.URL, ""),
		Dialer: func(id uint32, _ string) (ChunkFetcher, error) {
			mu.Lock()
			dials[id]++
			mu.Unlock()
			if id == 7 {
				return dead, nil
			}
			return good, nil
		},
		NodeID: 99,
	}, nil)

	// 持续老化刷新时钟：绕过 5s 节流，让每轮等待后都能立即查询 tracker
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			d.refreshMu.Lock()
			d.lastRefresh = time.Now().Add(-6 * time.Second)
			d.refreshMu.Unlock()
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	// 剔除信号（会话关闭）后：tracker 公告新节点 8（慢速节点 7 仍在公告中）
	go func() {
		for {
			dead.mu.Lock()
			closed := dead.closed
			dead.mu.Unlock()
			if closed {
				break
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		ft.setPeers(PeerInfo{NodeID: 7, Bitmap: []byte{0x03}}, PeerInfo{NodeID: 8, Bitmap: []byte{0x03}})
	}()

	if err := d.Run(); err != nil {
		t.Fatalf("download should recover via refreshed peer: %v", err)
	}
	got, err := os.ReadFile(d.cfg.OutputPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("output mismatch: %v %q", err, got)
	}
	dead.mu.Lock()
	calls, closed := len(dead.calls), dead.closed
	dead.mu.Unlock()
	if calls != evictAfterFailures || !closed {
		t.Fatalf("slow peer should be evicted after %d tries: calls=%d closed=%v",
			evictAfterFailures, calls, closed)
	}
	mu.Lock()
	d7, d8 := dials[7], dials[8]
	mu.Unlock()
	if d7 != 1 {
		t.Fatalf("evicted peer must not be re-dialed in this task: dials=%d", d7)
	}
	if d8 != 1 {
		t.Fatalf("refreshed peer should be dialed exactly once: dials=%d", d8)
	}
}
