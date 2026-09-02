package swarm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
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
	resp, err := client.Do(req)
	if err != nil {
		return rangeCapability{}
	}
	defer resp.Body.Close()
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

func (d *SwarmDownloader) refreshPeers(ctx context.Context, scheduler *peerScheduler, existing map[uint32]bool) {
	if d.cfg.Tracker == nil || d.cfg.Dialer == nil {
		return
	}
	d.refreshMu.Lock()
	if time.Since(d.lastRefresh) < 5*time.Second {
		d.refreshMu.Unlock()
		return
	}
	d.lastRefresh = time.Now()
	d.refreshMu.Unlock()
	state, err := d.cfg.Tracker.QueryPeersContext(ctx, d.cfg.FileKey)
	if err != nil || state == nil {
		return
	}
	for _, info := range state.Peers {
		if info.NodeID == d.cfg.NodeID {
			continue
		}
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
		}
	}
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

func (s *peerScheduler) waiting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.peers {
		p.mu.Lock()
		waiting := p.inflight || time.Now().Before(p.cooldown)
		p.mu.Unlock()
		if waiting {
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

func (s *peerScheduler) failure(p *peerHandle, bad bool) {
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
	if p.failures > 4 {
		d = 5 * time.Second
	}
	p.cooldown = time.Now().Add(d)
	p.mu.Unlock()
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
	bitmap := make([]byte, (total+7)/8)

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

	file, err := os.OpenFile(d.cfg.OutputPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("open output: %w", err)
	}
	defer file.Close()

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
				for attempt := 0; attempt < 600 && data == nil; attempt++ {
					candidates := scheduler.candidates(i)
					for _, h := range candidates {
						if !scheduler.begin(h) {
							continue
						}
						var ferr error
						data, ferr = requestChunkContext(ctx, h.fetcher, fk, i, 15*time.Second)
						if ferr == nil && len(data) > 0 && int64(len(data)) == chunkSz {
							if hash != "" {
								sum := sha256.Sum256(data)
								if hex.EncodeToString(sum[:]) != hash {
									data = nil
									h.fetcher.ReportBad()
									scheduler.failure(h, true)
									scheduler.remove(h)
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
						scheduler.failure(h, false)
					}
					if data == nil && scheduler.waiting() {
						select {
						case <-ctx.Done():
							fail(ctx.Err())
							return
						case <-time.After(25 * time.Millisecond):
						}
					}
					if data == nil {
						d.refreshPeers(ctx, scheduler, peerIDs)
					}
				}
				if data == nil {
					if d.cfg.URL == "" {
						if lastPeerErr != nil {
							fail(fmt.Errorf("chunk %d: P2P: %w", i, lastPeerErr))
						} else {
							fail(fmt.Errorf("chunk %d: 无可用源（对端未持有且未提供 HTTP 兜底 URL）", i))
						}
						return
					}
					if !d.rangeUsable(ctx) {
						if lastPeerErr != nil {
							fail(fmt.Errorf("chunk %d: HTTP 源不支持 Range，P2P 最后错误: %w", i, lastPeerErr))
						} else {
							fail(fmt.Errorf("chunk %d: HTTP 源不支持 Range，无法作为分块兜底", i))
						}
						return
					}
					var herr error
					data, herr = fetchRange(ctx, d.cfg.URL, offset, chunkSz, size)
					if herr != nil {
						fail(fmt.Errorf("chunk %d: %w", i, herr))
						return
					}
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
				mu.Unlock()

				if d.cfg.OnProgress != nil {
					d.cfg.OnProgress(snap)
				}
				if announce {
					d.cfg.Tracker.AnnounceEx(fk, d.cfg.NodeID, bmSnap, 0,
						uint64(snap.DoneBytes), snap.P2PChunks, snap.HTTPChunks)
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}

	if d.cfg.SHA256 != "" {
		// 最终校验必须可感知失败：打开/读取出错时静默跳过会把未验证内容登记做种
		f, err := os.Open(d.cfg.OutputPath)
		if err != nil {
			return fmt.Errorf("final sha256 verify: open: %w", err)
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			f.Close()
			return fmt.Errorf("final sha256 verify: read: %w", err)
		}
		f.Close()
		if hex.EncodeToString(h.Sum(nil)) != d.cfg.SHA256 {
			return fmt.Errorf("sha256 mismatch")
		}
	}

	if d.cfg.Tracker != nil {
		mu.Lock()
		full := append([]byte(nil), bitmap...)
		snapP2P, snapHTTP := p2pChunks, httpChunks
		mu.Unlock()
		d.cfg.Tracker.AnnounceEx(fk, d.cfg.NodeID, full, 0, uint64(size), snapP2P, snapHTTP)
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
	resp, err := httpChunkClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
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
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("http head: %w", err)
	}
	defer resp.Body.Close()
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
