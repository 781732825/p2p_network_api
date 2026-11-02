package swarm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DownloadConfig 下载编排配置。
type DownloadConfig struct {
	URL            string
	FileKey        string // 文件 SHA256（内容锚定，必填）
	GroupKey       string
	OutputPath     string
	ChunkSize      int64
	SHA256         string
	ManifestSize   int64
	ManifestHashes []string
	PeerInfos      []PeerInfo
	Tracker        *TrackerClient
	Dialer         SwarmPeerDialer
	NodeID         uint32
	OnProgress     func(DownloadProgress)
	Cancelled      func() bool     // 返回 true 时中止下载
	Context        context.Context // 任务上下文；nil = Background
	Workers        int             // 0 = 默认 4
}

// defaultDownloadWorkers 下载默认并发拉取协程数（SetDefaultDownloadWorkers 可调）。
var defaultDownloadWorkers int32 = 4

// SetDefaultDownloadWorkers 设置下载默认并发拉取协程数（多 peer 并行分块下载）。
// n≤0 恢复默认 4；上限 64。作用于之后创建的下载任务（任务 Workers≤0 时生效）。
func SetDefaultDownloadWorkers(n int) {
	if n <= 0 {
		n = 4
	}
	if n > 64 {
		n = 64
	}
	atomic.StoreInt32(&defaultDownloadWorkers, int32(n))
}

type rangeCapability struct {
	supported bool
	total     int64
}

func parseContentRange(v string) (start, end, total int64, ok bool) {
	parts := strings.Fields(v)
	if len(parts) != 2 || parts[0] != "bytes" {
		return 0, 0, 0, false
	}
	bounds := strings.Split(parts[1], "/")
	if len(bounds) != 2 {
		return 0, 0, 0, false
	}
	se := strings.Split(bounds[0], "-")
	if len(se) != 2 {
		return 0, 0, 0, false
	}
	start, e1 := strconv.ParseInt(se[0], 10, 64)
	end, e2 := strconv.ParseInt(se[1], 10, 64)
	total, e3 := strconv.ParseInt(bounds[1], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || start < 0 || end < start || total <= end {
		return 0, 0, 0, false
	}
	return start, end, total, true
}

func probeRange(ctx context.Context, client *http.Client, rawURL string) rangeCapability {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return rangeCapability{}
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := safeDo(ctx, client, req)
	if err != nil {
		return rangeCapability{}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusPartialContent {
		return rangeCapability{}
	}
	start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || start != 0 || end != 0 {
		return rangeCapability{}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2))
	if err != nil || len(body) != 1 {
		return rangeCapability{}
	}
	return rangeCapability{supported: true, total: total}
}

type contextChunkFetcher interface {
	RequestChunkContext(context.Context, string, int, time.Duration) ([]byte, error)
}

func requestChunkContext(ctx context.Context, f ChunkFetcher, fileKey string, chunk int, timeout time.Duration) ([]byte, error) {
	if cf, ok := f.(contextChunkFetcher); ok {
		return cf.RequestChunkContext(ctx, fileKey, chunk, timeout)
	}
	return f.RequestChunk(fileKey, chunk, timeout)
}

// lockedFetcher 保持同一 peer 会话上的单请求约束；不同 peer 之间仍可并行。
type lockedFetcher struct {
	mu sync.Mutex
	f  ChunkFetcher
}

const (
	// chunkStallBudget 单块无进展总预算（P2P 重试与 HTTP 兜底共用）：
	// 死源场景此前可停滞小时级（600 次重试 × 15s 超时 / 空转等源 50 分钟）。
	chunkStallBudget = 2 * time.Minute
	// maxZeroSourceRounds 连续刷新无新源的轮次上限（刷新节流 5s ⇒ ~60s），
	// 超过后停止等源，尽快落到 HTTP 兜底或判死。
	maxZeroSourceRounds = 12
)

func (l *lockedFetcher) RequestChunk(fileKey string, chunkIndex int, timeout time.Duration) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.RequestChunk(fileKey, chunkIndex, timeout)
}
func (l *lockedFetcher) RequestChunkContext(ctx context.Context, fileKey string, chunkIndex int, timeout time.Duration) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if cf, ok := l.f.(contextChunkFetcher); ok {
		return cf.RequestChunkContext(ctx, fileKey, chunkIndex, timeout)
	}
	return l.f.RequestChunk(fileKey, chunkIndex, timeout)
}
func (l *lockedFetcher) Close()           { l.f.Close() }
func (l *lockedFetcher) ReportBad()       { l.f.ReportBad() }
func (l *lockedFetcher) ReportGood(n int) { l.f.ReportGood(n) }

// peerHandle 是调度器内部的 peer 状态，不暴露到 ChunkFetcher 接口。
type peerHandle struct {
	id       uint32
	info     PeerInfo
	fetcher  ChunkFetcher
	mu       sync.Mutex
	inflight bool
	success  int
	failures int
	bad      int
	cooldown time.Time
}

// peerScheduler 按块可用性与健康度选择 peer。
type peerScheduler struct {
	mu    sync.Mutex
	peers []*peerHandle
}

func newPeerScheduler(peers []*peerHandle) *peerScheduler {
	return &peerScheduler{peers: peers}
}

// candidates 返回当前块的候选：明确拥有该块的 peer 优先，未知位图其次；
// 退避中的 peer 暂不尝试，健康度与并发状态用于打散 worker 竞争。
func (s *peerScheduler) candidates(chunk int) []*peerHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	// 位图是调度提示而非硬约束：公告可能落后于实际会话，
	// 明确拥有该块优先，已知不持有/未知作为后备，避免陈旧位图误触发 HTTP 兜底。
	owned := make([]*peerHandle, 0, len(s.peers))
	fallback := make([]*peerHandle, 0, len(s.peers))
	for _, p := range s.peers {
		p.mu.Lock()
		ready := !p.inflight && !now.Before(p.cooldown)
		known := len(p.info.Bitmap) > 0
		has := GetBitmapBit(p.info.Bitmap, chunk)
		p.mu.Unlock()
		if !ready {
			continue
		}
		if known && has {
			owned = append(owned, p)
		} else {
			fallback = append(fallback, p)
		}
	}
	order := func(list []*peerHandle) {
		sort.SliceStable(list, func(i, j int) bool {
			pi, pj := list[i], list[j]
			pi.mu.Lock()
			si, fi := pi.success, pi.failures
			pi.mu.Unlock()
			pj.mu.Lock()
			sj, fj := pj.success, pj.failures
			pj.mu.Unlock()
			return (si - fi) > (sj - fj)
		})
	}
	order(owned)
	order(fallback)
	return append(owned, fallback...)
}

func (s *peerScheduler) update(id uint32, info PeerInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.peers {
		if p.id == id {
			p.mu.Lock()
			p.info = info
			p.mu.Unlock()
			return
		}
	}
}

func (s *peerScheduler) add(p *peerHandle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.peers {
		if old.id == p.id {
			old.mu.Lock()
			old.info = p.info
			old.mu.Unlock()
			return
		}
	}
	s.peers = append(s.peers, p)
}

func (s *peerScheduler) snapshot() []*peerHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*peerHandle(nil), s.peers...)
}

// refreshPeers 向 tracker 查询最新提供者列表：新增 peer 拨号接入、已知 peer
// 刷新位图；服务器已剔除的 peer（30 分钟无公告被清扫，典型为已离线节点）
// 主动移出调度器并关闭会话，把"连不上→冷却→重试"的无效窗口缩短到一次
// 刷新周期。查询失败时不做剔除（瞬时网络错误不得清空候选）。
// refreshPeers 向 tracker 查询最新提供者列表：新增 peer 拨号接入、已知 peer
// 刷新位图；服务器已剔除的 peer（30 分钟无公告被清扫，典型为已离线节点）
// 主动移出调度器并关闭会话，把"连不上→冷却→重试"的无效窗口缩短到一次
// 刷新周期。查询失败时不做剔除（瞬时网络错误不得清空候选）。
// 返回（新增接入的 peer 数, 是否实际发起过查询）——节流窗口内的调用
// 返回 (0,false)，调用方不得计入"连续无源"轮次。
func (d *SwarmDownloader) refreshPeers(ctx context.Context, scheduler *peerScheduler, existing map[uint32]bool) (added int, queried bool) {
	if d.cfg.Tracker == nil || d.cfg.Dialer == nil {
		return 0, false
	}
	d.refreshMu.Lock()
	if time.Since(d.lastRefresh) < 5*time.Second {
		d.refreshMu.Unlock()
		return 0, false
	}
	d.lastRefresh = time.Now()
	d.refreshMu.Unlock()
	state, err := d.cfg.Tracker.QueryPeersContext(ctx, d.cfg.FileKey)
	if err != nil || state == nil {
		return 0, true
	}
	seen := make(map[uint32]bool, len(state.Peers))
	for _, info := range state.Peers {
		seen[info.NodeID] = true
		if info.NodeID == d.cfg.NodeID {
			continue
		}
		// existing 同时是并发拨号的单飞标记：先标记后拨号，失败回退标记，
		// 下次刷新（≥5s 后）可重试——瞬时打洞失败不应把 peer 永久排除出本任务
		d.peerIDsMu.Lock()
		known := existing[info.NodeID]
		if !known {
			existing[info.NodeID] = true
		}
		d.peerIDsMu.Unlock()
		if known {
			scheduler.update(info.NodeID, info)
			continue
		}
		if f, err := d.cfg.Dialer(info.NodeID, d.cfg.GroupKey); err == nil {
			scheduler.add(&peerHandle{id: info.NodeID, info: info, fetcher: &lockedFetcher{f: f}})
			added++
		} else {
			d.peerIDsMu.Lock()
			delete(existing, info.NodeID)
			d.peerIDsMu.Unlock()
		}
	}
	for _, h := range scheduler.snapshot() {
		if seen[h.id] {
			continue
		}
		scheduler.removeAndClose(h)
		d.peerIDsMu.Lock()
		delete(existing, h.id)
		d.peerIDsMu.Unlock()
	}
	return added, true
}

func (s *peerScheduler) remove(p *peerHandle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, old := range s.peers {
		if old == p {
			s.peers = append(s.peers[:i], s.peers[i+1:]...)
			return
		}
	}
}

// removeAndClose 移出调度器并关闭底层 fetcher（会话）：
// 服务器已剔除的 peer 与坏块 peer 不再参与调度，会话随即释放，
// 不能等任务收尾的 closeAll（可能数分钟后才发生）。
func (s *peerScheduler) removeAndClose(p *peerHandle) {
	s.remove(p)
	p.fetcher.Close()
}

func (s *peerScheduler) closeAll() {
	for _, p := range s.snapshot() {
		p.fetcher.Close()
	}
}

func (s *peerScheduler) begin(p *peerHandle) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inflight || time.Now().Before(p.cooldown) {
		return false
	}
	p.inflight = true
	return true
}

func (s *peerScheduler) empty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.peers) == 0
}

// busy 是否有 peer 当前不可用但稍后会可用（在途 inflight 或冷却中）。
//
// 用途：区分"彻底没有源"与"源正忙"。前者应尽快落到 HTTP 兜底或报错；
// 后者只应短暂等待——否则并发 worker 会把自己唯一的做种方挤掉：
// 单 peer + 4 worker 时，1 个 worker 在传，另外 3 个立刻转 HTTP，
// 结果是 "P2P=1 HTTP=11"，P2P 加速形同虚设。
func (s *peerScheduler) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, p := range s.peers {
		p.mu.Lock()
		inflight := p.inflight
		cooling := now.Before(p.cooldown)
		p.mu.Unlock()
		if inflight || cooling {
			return true
		}
	}
	return false
}

func (s *peerScheduler) success(p *peerHandle) {
	p.mu.Lock()
	p.inflight = false
	p.success++
	if p.failures > 0 {
		p.failures--
	}
	p.cooldown = time.Time{}
	p.mu.Unlock()
}

// evictAfterFailures 连续净失败剔除阈值（成功一次抵消一次失败）。
// 每次块请求超时上限 15s：净失败达 3 意味着该 peer 已连续 ~45s 供不出
// 一块（256KB/15s ≈ 17KB/s），对本任务不可用。被剔除的 peer 保留在
// existing 集合中：本任务内 refreshPeers 不会再重拨（跨任务不受影响，
// 慢速是暂时状态，不应永久污染后续任务）。
const evictAfterFailures = 3

// failure 记录一次失败并让 peer 进入短退避（瞬时网络失败不拉黑）。
// 非 bad 失败的净失败达 evictAfterFailures 时剔除该 peer（移出调度器并
// 关闭会话），返回是否发生了剔除；bad（坏块）路径由调用方显式移除。
func (s *peerScheduler) failure(p *peerHandle, bad bool) (evicted bool) {
	p.mu.Lock()
	p.inflight = false
	if bad {
		p.bad++
	}
	p.failures++
	// 短退避：坏块延长一些，瞬时网络失败不永久拉黑
	d := 100 * time.Millisecond
	if bad {
		d = 2 * time.Second
	}
	p.cooldown = time.Now().Add(d)
	evicted = !bad && p.failures >= evictAfterFailures
	p.mu.Unlock()
	if evicted {
		s.removeAndClose(p)
	}
	return evicted
}

// SwarmDownloader 多源下载编排器。
type SwarmDownloader struct {
	cfg            DownloadConfig
	limits         *Limits
	mu             sync.Mutex
	rangeProbeDone bool // HTTP 源 Range 支持已探测（懒探测一次）
	rangeSupported bool
	refreshMu      sync.Mutex
	lastRefresh    time.Time
	peerIDsMu      sync.Mutex
	probeMu        sync.Mutex
	// httpGateMu/httpNextAt 是全 worker 共享的 HTTP 兜底限频：
	// 死源 URL 一旦被并发 worker 同时打，连接数与带宽会被瞬间打满。
	httpGateMu sync.Mutex
	httpNextAt time.Time
}

// httpFallbackBackoff 一次 HTTP 兜底**失败**后，全 worker 共同退避的时长。
//
// 语义必须区分成功与失败：
//   - 成功：不限频。HTTP 源常常是唯一可用源（清单自带 URL、或 P2P 全体失联），
//     此时限频会把下载速度钉死在 "1 块 / 间隔"，等于功能退化。
//   - 失败：全 worker 退避一段时间。死源被 N 个 worker 同时打会瞬间耗尽
//     连接数与带宽，且对端只会更慢。
//
// 早期实现是 per-worker 的 "距上次请求 ≥5s"，两个毛病：成功也限频（唯一源场景
// 直接卡死），且节流是 worker 级——4 个 worker 实际速率是 4×(1/5s)。
const httpFallbackBackoff = 5 * time.Second

// peerAcquireWait 等待"忙碌中的 peer"释放的轮询间隔与总时限。
//
// 背景：peer 是块级独占的（begin 置 inflight）。单做种方 + 4 worker 时，
// 只有 1 个 worker 能拿到它，另外 3 个 fetch 不到数据就落 HTTP 兜底，
// 实测 3MB/12 块只有 1 块走 P2P（P2P=1 HTTP=11）——自动更新的 P2P 加速
// 在最常见场景（早期只有一两个做种方）直接失效。
//
// 正确语义：源"忙"不等于"不可用"。应当等它空出来，而不是立刻降级。
// 总时限与单块超时同量级：真死源由 chunkStallBudget 负责判死，
// 这里只覆盖"健康的单源被并发 worker 挤掉"这一种情况。
const (
	peerAcquirePoll = 5 * time.Millisecond
	peerAcquireWait = 3 * time.Second
)

// acquire 阻塞式获取一个可用 peer：优先取拥有该块的，其次未知位图的。
// 与 candidates+begin 的区别是它会**等待**在途/冷却中的 peer，
// 而不是把它们跳过——跳过会让调用方的并发度变成"源数量的倒挂"。
// 返回 nil 表示超时无源（调用方再决定 HTTP 兜底或失败）。
func (s *peerScheduler) acquire(ctx context.Context, chunk int, wait time.Duration) *peerHandle {
	deadline := time.Now().Add(wait)
	for {
		for _, p := range s.candidates(chunk) {
			if s.begin(p) {
				return p
			}
		}
		if s.empty() || time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(peerAcquirePoll):
		}
	}
}

// httpFallbackAllowed 全 worker 共享的失败退避判定。
// 处于退避期返回 false；否则返回 true（成功路径不占位、不限频）。
func (d *SwarmDownloader) httpFallbackAllowed() bool {
	d.httpGateMu.Lock()
	defer d.httpGateMu.Unlock()
	return !time.Now().Before(d.httpNextAt)
}

// httpFallbackFailed 记录一次兜底失败，进入全局退避。
func (d *SwarmDownloader) httpFallbackFailed() {
	d.httpGateMu.Lock()
	defer d.httpGateMu.Unlock()
	next := time.Now().Add(httpFallbackBackoff)
	// 只延长不缩短：并发失败时避免后到者把退避时间改小
	if next.After(d.httpNextAt) {
		d.httpNextAt = next
	}
}

// httpFallbackSucceeded 成功即清除退避（源是健康的，不应受惩罚）。
func (d *SwarmDownloader) httpFallbackSucceeded() {
	d.httpGateMu.Lock()
	defer d.httpGateMu.Unlock()
	d.httpNextAt = time.Time{}
}

// rangeUsable 懒探测 HTTP 源是否支持 Range。不支持 Range 的源对分块请求
// 返回 200 全量响应，按块 offset 写入会把文件开头写进任意块偏移（写坏文件）。
func (d *SwarmDownloader) rangeUsable(ctx context.Context) bool {
	d.probeMu.Lock()
	defer d.probeMu.Unlock()
	d.mu.Lock()
	done, ok := d.rangeProbeDone, d.rangeSupported
	d.mu.Unlock()
	if done {
		return ok
	}
	cap := probeRange(ctx, httpChunkClient, d.cfg.URL)
	d.mu.Lock()
	d.rangeProbeDone, d.rangeSupported = true, cap.supported
	d.mu.Unlock()
	return cap.supported
}

func NewSwarmDownloader(cfg DownloadConfig, limits *Limits) *SwarmDownloader {
	return &SwarmDownloader{cfg: cfg, limits: limits}
}

func (d *SwarmDownloader) Run() error {
	ctx := d.cfg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if d.cfg.Cancelled != nil && d.cfg.Cancelled() {
		return context.Canceled
	}
	fk := FileKey(d.cfg.FileKey) // 内容锚定：文件 SHA256
	cs := chunkSizeOrDefault(d.cfg.ChunkSize)
	var manifestSize int64
	var hashes []string
	if d.cfg.ManifestSize > 0 {
		manifestSize = d.cfg.ManifestSize
		hashes = append([]string(nil), d.cfg.ManifestHashes...)
	} else if d.cfg.Tracker != nil {
		if m, mErr := d.cfg.Tracker.QueryManifestContext(ctx, fk); mErr == nil && m.FileKey == fk {
			manifestSize = m.Size
			hashes = append([]string(nil), m.ChunkHashes...)
			if m.ChunkSize > 0 {
				cs = m.ChunkSize
			}
		}
	}

	var size int64
	var err error
	if manifestSize > 0 {
		size = manifestSize // P2P 清单路径不依赖 HTTP HEAD
	} else {
		size, err = d.getFileSize(ctx)
		if err != nil {
			return err
		}
	}
	total := TotalChunks(size, cs)
	if len(hashes) > 0 && len(hashes) != total {
		return fmt.Errorf("manifest chunk count mismatch: got %d want %d", len(hashes), total)
	}

	var handles []*peerHandle
	peerIDs := make(map[uint32]bool)
	if d.cfg.Dialer != nil && (d.cfg.Tracker != nil || len(d.cfg.PeerInfos) > 0) {
		var state *SwarmState
		if len(d.cfg.PeerInfos) > 0 {
			state = &SwarmState{Peers: d.cfg.PeerInfos}
		} else {
			state, _ = d.cfg.Tracker.QueryPeersContext(ctx, fk)
		}
		if state != nil {
			for _, p := range state.Peers {
				if p.NodeID == d.cfg.NodeID {
					continue
				}
				if f, fErr := d.cfg.Dialer(p.NodeID, d.cfg.GroupKey); fErr == nil {
					handles = append(handles, &peerHandle{id: p.NodeID, info: p, fetcher: &lockedFetcher{f: f}})
					peerIDs[p.NodeID] = true
				}
			}
		}
	}
	scheduler := newPeerScheduler(handles)
	defer scheduler.closeAll()

	// 断点续传：写入 <output>.p2ppart，完成后校验并改名为正式文件。
	// 此前直接 O_TRUNC 写正式名：下载一半失败会留下"看起来完整、内容残缺"
	// 的文件，且每次重试都从 0 开始。
	if !acquirePart(d.cfg.OutputPath) {
		return errPartBusy
	}
	defer releasePart(d.cfg.OutputPath)

	meta := partMeta{
		FileKey:   fk,
		Size:      size,
		ChunkSize: cs,
		Total:     total,
		SHA256:    d.cfg.SHA256,
	}
	file, bitmap, resumed, err := preparePartFile(d.cfg.OutputPath, meta)
	if err != nil {
		return err
	}
	_, metaPath := partPaths(d.cfg.OutputPath)

	start := time.Now()

	// 并发拉取：N 个 worker 从块队列取任务。P2P 失败自动 HTTP 兜底；
	// 任一块最终失败即中止整体（firstErr + abort）。
	workers := d.cfg.Workers
	if workers <= 0 {
		workers = int(atomic.LoadInt32(&defaultDownloadWorkers))
	}
	if workers > total {
		workers = total
	}
	var (
		mu         sync.Mutex
		doneBytes  int64
		doneCount  int
		p2pChunks  int
		httpChunks int
		firstErr   error
		abort      = make(chan struct{})
		once       sync.Once
		wg         sync.WaitGroup
	)
	fail := func(err error) {
		once.Do(func() {
			firstErr = err
			close(abort)
		})
	}

	// 失败/取消时保留 .p2ppart 并落盘位图，使下次 Run 从断点续传。
	// 成功改名为正式文件后 partDone 置真，defer 不再写 meta。
	partDone := false
	defer func() {
		_ = file.Close()
		if partDone {
			return
		}
		mu.Lock()
		snapBM := append([]byte(nil), bitmap...)
		mu.Unlock()
		meta.Bitmap = snapBM
		savePartMeta(metaPath, meta)
	}()

	// 续传：先把已有进度上报一次，让调用方立刻看到非零起点
	if resumed {
		if done := CountBitmapBits(bitmap); done > 0 {
			pre := DownloadProgress{
				FileKey: fk, TotalBytes: size,
				DoneBytes: int64(done) * cs, ChunkDone: done, ChunkTotal: total,
				Resumed: true,
			}
			if pre.DoneBytes > size {
				pre.DoneBytes = size
			}
			if d.cfg.OnProgress != nil {
				d.cfg.OnProgress(pre)
			}
		}
	}

	queue := make(chan int)
	go func() {
		defer close(queue)
		for i := 0; i < total; i++ {
			mu.Lock()
			have := GetBitmapBit(bitmap, i)
			mu.Unlock()
			if have {
				continue
			}
			select {
			case queue <- i:
			case <-abort:
				return
			}
		}
	}()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				var i int
				select {
				case idx, ok := <-queue:
					if !ok {
						return
					}
					i = idx
				case <-abort:
					return
				}
				if d.cfg.Cancelled != nil && d.cfg.Cancelled() {
					fail(fmt.Errorf("cancelled"))
					return
				}
				offset := int64(i) * cs
				chunkSz := cs
				if remain := size - offset; remain < chunkSz {
					chunkSz = remain
				}
				var hash string
				if i < len(hashes) {
					hash = hashes[i]
				}

				var data []byte
				fromP2P := false
				var lastPeerErr error
				var lastHTTPErr error
				zeroSourceRounds := 0
				// 单块无进展预算：此前 600 次重试 × 15s 请求超时（或空转等源
				// 50 分钟）才能判死，死源场景整体下载停滞小时级。
				budget := time.Now().Add(chunkStallBudget)
				for attempt := 0; attempt < 600 && data == nil; attempt++ {
					var p2pPeers []*peerHandle
					if h := scheduler.acquire(ctx, i, peerAcquireWait); h != nil {
						p2pPeers = []*peerHandle{h}
					}
					for _, h := range p2pPeers {
						var ferr error
						data, ferr = requestChunkContext(ctx, h.fetcher, fk, i, 15*time.Second)
						if ferr == nil && len(data) > 0 && int64(len(data)) == chunkSz {
							if hash != "" {
								sum := sha256.Sum256(data)
								if hex.EncodeToString(sum[:]) != hash {
									data = nil
									h.fetcher.ReportBad()
									scheduler.failure(h, true)
									scheduler.removeAndClose(h)
									continue
								}
							}
							h.fetcher.ReportGood(len(data))
							scheduler.success(h)
							fromP2P = true
							break
						}
						if ferr != nil {
							lastPeerErr = ferr
						} else if int64(len(data)) != chunkSz {
							lastPeerErr = fmt.Errorf("peer returned %d bytes, want %d", len(data), chunkSz)
						}
						data = nil
						if scheduler.failure(h, false) {
							// 剔除原因并入最终错误：全源失败时用户看到的是
							// "节点已剔除"而非孤立的最后一次超时
							lastPeerErr = fmt.Errorf("对端 %d 连续 %d 次失败，已剔除（最近错误: %v）",
								h.id, evictAfterFailures, lastPeerErr)
						}
					}
					if data == nil && d.cfg.URL != "" && d.rangeUsable(ctx) && d.httpFallbackAllowed() {
						// HTTP 兜底（限频 5s 防打爆死源 URL）：P2P 未果的块由
						// 下载方自己从 HTTP 源补齐。兜底失败不再立即判死整体——
						// 清单 URL 可能过期而新 P2P 源还可能接入，与 P2P 共用
						// 无进展预算继续尝试。
						//
						// 限频状态在 SwarmDownloader 上（全 worker 共享）：
						// 此前是 per-worker 局部变量，4 个 worker 就是每 5s
						// 打 4 次，16 个就是 16 次——限频意图完全失效。
						hdata, herr := fetchRange(ctx, d.cfg.URL, offset, chunkSz, size)
						if herr != nil {
							lastHTTPErr = herr
							d.httpFallbackFailed() // 死源：全 worker 一起退避
						} else {
							data = hdata
							d.httpFallbackSucceeded()
						}
					}
					if data == nil {
						// 有 peer 在途/冷却（等它释放即可能成功）或 tracker 还能
						// 补充新源时，等待下一轮刷新而不是立即判死；彻底无源
						// （调度器空且无 tracker）时不等，让 HTTP 兜底/失败尽快接管。
						if !scheduler.empty() || (d.cfg.Tracker != nil && d.cfg.Dialer != nil) {
							select {
							case <-ctx.Done():
								fail(ctx.Err())
								return
							case <-time.After(25 * time.Millisecond):
							}
							if added, queried := d.refreshPeers(ctx, scheduler, peerIDs); queried {
								if added > 0 {
									zeroSourceRounds = 0
								} else {
									zeroSourceRounds++
								}
							}
							// 连续多轮刷新无新源或预算耗尽：停止干等，落到兜底/判死
							if zeroSourceRounds >= maxZeroSourceRounds || time.Now().After(budget) {
								break
							}
						} else {
							break
						}
					}
				}
				if data == nil {
					switch {
					case d.cfg.URL == "" && lastPeerErr != nil:
						fail(fmt.Errorf("chunk %d: P2P: %w", i, lastPeerErr))
					case d.cfg.URL == "":
						fail(fmt.Errorf("chunk %d: 无可用源（对端未持有且未提供 HTTP 兜底 URL）", i))
					case lastHTTPErr != nil && lastPeerErr != nil:
						fail(fmt.Errorf("chunk %d: P2P 最后错误: %v；HTTP 兜底: %v", i, lastPeerErr, lastHTTPErr))
					case lastHTTPErr != nil:
						fail(fmt.Errorf("chunk %d: %v", i, lastHTTPErr))
					case !d.rangeUsable(ctx):
						fail(fmt.Errorf("chunk %d: HTTP 源不支持 Range，无法作为分块兜底", i))
					default:
						fail(fmt.Errorf("chunk %d: 无可用源", i))
					}
					return
				}
				if d.limits != nil {
					d.limits.WaitDownload(len(data))
				}
				if _, werr := file.WriteAt(data, offset); werr != nil {
					fail(fmt.Errorf("write chunk %d: %w", i, werr))
					return
				}

				mu.Lock()
				if fromP2P {
					p2pChunks++
				} else {
					httpChunks++
				}
				doneBytes += int64(len(data))
				doneCount++
				SetBitmapBit(bitmap, i)
				snap := DownloadProgress{
					FileKey: fk, TotalBytes: size, DoneBytes: doneBytes,
					ChunkDone: doneCount, ChunkTotal: total,
					PeerSources: len(handles),
					P2PChunks:   p2pChunks, HTTPChunks: httpChunks,
					Speed: float64(doneBytes) / maxF(time.Since(start).Seconds(), 0.001),
				}
				announce := d.cfg.Tracker != nil && doneCount%10 == 0
				var bmSnap []byte
				if announce {
					bmSnap = append([]byte(nil), bitmap...)
				}
				// 周期性落盘断点位图：只在 defer（Run 返回）时写的话，
				// 进程被 kill -9 / 断电时全部进度丢失，续传退化为从 0 开始。
				// 每 partMetaSaveEvery 块写一次（默认 8 块 ≈ 2MB，代价可忽略）。
				persist := doneCount%partMetaSaveEvery == 0
				var metaBM []byte
				if persist {
					metaBM = append([]byte(nil), bitmap...)
				}
				mu.Unlock()
				if persist {
					// 顺序至关重要：必须先 Sync 数据再写 meta。
					// 反过来（先写 meta 后落数据）在崩溃时会出现"meta 声称块已完成、
					// 但磁盘上还是空洞"的情况——续传会跳过这些块，最终整包哈希失败，
					// 之前的下载全白做。Sync 失败只是本次落盘延后，不中止下载
					// （真正的写错误会在下一次 WriteAt 暴露）。
					_ = file.Sync()
					meta.Bitmap = metaBM
					savePartMeta(metaPath, meta)
				}

				if d.cfg.OnProgress != nil {
					d.cfg.OnProgress(snap)
				}
				if announce {
					_ = d.cfg.Tracker.AnnounceEx(fk, d.cfg.NodeID, bmSnap, 0,
						uint64(snap.DoneBytes), snap.P2PChunks, snap.HTTPChunks)
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		// 保留 .p2ppart：defer 会落盘已成功块，下次 Run 从断点续传。
		return firstErr
	}

	// 全部块就绪：校验并改名为正式文件。
	// finishPart 内部负责 Sync + SHA-256 校验 + Rename；校验失败会丢弃残片
	// （内容已坏，保留只会让下次续传的"已完成块"全是错的）。
	if err := finishPart(d.cfg.OutputPath, file, d.cfg.SHA256); err != nil {
		return err
	}
	partDone = true // 已改名为正式文件，defer 不再写 meta

	if d.cfg.Tracker != nil {
		mu.Lock()
		full := append([]byte(nil), bitmap...)
		snapP2P, snapHTTP := p2pChunks, httpChunks
		mu.Unlock()
		_ = d.cfg.Tracker.AnnounceEx(fk, d.cfg.NodeID, full, 0, uint64(size), snapP2P, snapHTTP)
	}
	return nil
}

// HTTP clients have bounded timeouts; request contexts still allow task cancellation
// to interrupt an in-flight HEAD/Range/whole-file request.
var (
	httpClient      = &http.Client{Timeout: 30 * time.Second}
	httpChunkClient = &http.Client{Timeout: 60 * time.Second}
)

func fetchRange(ctx context.Context, rawURL string, offset, size, total int64) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("invalid range size")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	end := offset + size - 1
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))
	// safeDo 而非直接 Do：rawURL 可能来自 manifest.URL（其他节点申报的
	// 任意字符串），不校验就等于把下载方变成 SSRF 代理。
	resp, err := safeDo(ctx, httpChunkClient, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("HTTP range status %d", resp.StatusCode)
	}
	start, gotEnd, gotTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || start != offset || gotEnd != end || (total > 0 && gotTotal != total) {
		return nil, fmt.Errorf("invalid Content-Range %q", resp.Header.Get("Content-Range"))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != size {
		return nil, fmt.Errorf("short or long range body %d/%d", len(data), size)
	}
	return data, nil
}

func (d *SwarmDownloader) getFileSize(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, d.cfg.URL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := safeDo(ctx, httpClient, req)
	if err != nil {
		return 0, fmt.Errorf("http head: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return 0, fmt.Errorf("http head: status %d", resp.StatusCode)
	}
	if resp.ContentLength <= 0 {
		return 0, fmt.Errorf("no Content-Length")
	}
	return resp.ContentLength, nil
}

func chunkSizeOrDefault(cs int64) int64 {
	if cs <= 0 {
		return DefaultChunkSize
	}
	return cs
}
func maxF(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
