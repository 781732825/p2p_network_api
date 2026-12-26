package swarm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"p2p/pkg/secure"

	"p2p/pkg/wire"
)

// SwarmPeerDialer 由 api 层提供：连接到指定 peer 并返回可用的块请求接口。
type SwarmPeerDialer func(peerID uint32, groupKey string) (ChunkFetcher, error)

// ChunkFetcher 从一个 peer 获取块数据的接口。
type ChunkFetcher interface {
	RequestChunk(fileKey string, chunkIndex int, timeout time.Duration) ([]byte, error)
	Close()
	// ReportBad 通知该源提供了未通过哈希校验的坏块（由调用方在验证失败时调用，
	// 源实现可据此拉黑对端）。
	ReportBad()
	// ReportGood 通知该源成功提供了 n 字节的有效块（哈希校验通过后调用，
	// 用于下载贡献统计上报）。
	ReportGood(n int)
}

// TrackerClient p2pserver /swarm/* HTTP 接口的客户端。
type TrackerClient struct {
	serverURL string // 如 "http://1.2.3.4:9100"
	groupKey  string
	http      *http.Client
	mu        sync.RWMutex
	nodeID    uint32
	priv      []byte
}

func NewTrackerClient(serverURL, groupKey string) *TrackerClient {
	return &TrackerClient{
		serverURL: serverURL,
		groupKey:  groupKey,
		http:      &http.Client{Timeout: 10 * time.Second},
	}
}

// SetIdentity 绑定下载设备身份，用于签名 credit 请求。
func (t *TrackerClient) SetIdentity(nodeID uint32, priv []byte) {
	t.mu.Lock()
	t.nodeID = nodeID
	t.priv = append([]byte(nil), priv...)
	t.mu.Unlock()
}

func (t *TrackerClient) do(method, path string, body any, out any) error {
	return t.doContext(context.Background(), method, path, body, out)
}

func (t *TrackerClient) doContext(ctx context.Context, method, path string, body any, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, t.serverURL+path, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// 协议版本：服务器据此做 min_api_version 门槛判定。
	// 缺失视为 0（未声明），因此升级服务器不会立刻打断未升级的客户端——
	// 是否拒绝由服务器配置决定，而不是由客户端发没发头决定。
	req.Header.Set("X-Protocol-Version", strconv.FormatUint(uint64(wire.ProtocolVersion), 10))
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	req.Header.Set("X-Group-HMAC", GroupHMAC(t.groupKey, payload))

	resp, err := t.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// 426 是版本门槛：必须把服务器给的文案带出来。
		// 只报状态码会让用户看到 "tracker /swarm/register: 426"，
		// 而不知道是版本问题——文案里本来就写着门槛和当前版本。
		if resp.StatusCode == http.StatusUpgradeRequired {
			var e struct {
				Error string `json:"error"`
			}
			if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Error != "" {
				return fmt.Errorf("tracker %s: %s", path, e.Error)
			}
		}
		return fmt.Errorf("tracker %s: %d", path, resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// RegisterManifest 首下者登记清单。
func (t *TrackerClient) RegisterManifest(m *Manifest) error {
	if m == nil {
		return errors.New("tracker: nil manifest")
	}
	copyM := *m
	copyM.FileKey = FileKey(copyM.FileKey)
	copyM.SHA256 = FileKey(copyM.SHA256)
	return t.do("POST", "/swarm/register", &copyM, nil)
}

// AnnounceEx 附带块来源计数（p2pChunks/httpChunks，本次下载分别从 peer/HTTP 取到的块数）。
// uploaded/downloaded 语义为本节点累计收发字节数（服务器按单调取大记录，非增量）。
func (t *TrackerClient) AnnounceEx(fileKey string, nodeID uint32, bitmap []byte,
	uploaded, downloaded uint64, p2pChunks, httpChunks int) error {
	fileKey = FileKey(fileKey)
	return t.do("POST", "/swarm/announce", map[string]any{
		"file_key": fileKey, "node_id": nodeID,
		"bitmap": bitmap, "uploaded": uploaded, "downloaded": downloaded,
		"p2p_chunks": p2pChunks, "http_chunks": httpChunks,
	}, nil)
}

// Credit 上报下载贡献：本次从 seeder 成功拉取 bytes 字节。
// 服务器据此记入做种方的设备累计上传；请求由下载设备私钥签名并可安全重试。
func (t *TrackerClient) Credit(fileKey, group string, seederID uint32, bytes uint64, requestID string, ts int64) error {
	return t.CreditContext(context.Background(), fileKey, group, seederID, bytes, requestID, ts)
}

// CreditContext 上报下载贡献，支持调用方取消等待。
func (t *TrackerClient) CreditContext(ctx context.Context, fileKey, group string, seederID uint32, bytes uint64, requestID string, ts int64) error {
	fileKey = FileKey(fileKey)
	t.mu.RLock()
	nodeID, priv := t.nodeID, append([]byte(nil), t.priv...)
	t.mu.RUnlock()
	if nodeID == 0 || len(priv) != 64 {
		return fmt.Errorf("tracker credit: identity not configured")
	}
	if requestID == "" {
		return fmt.Errorf("tracker credit: request id required")
	}
	sig := secure.CreditSig(priv, fileKey, group, nodeID, seederID, bytes, ts, requestID)
	return t.doContext(ctx, "POST", "/swarm/credit", map[string]any{
		"file_key": fileKey, "group": group, "downloader_id": nodeID,
		"seeder_id": seederID, "credit_bytes": bytes, "request_id": requestID,
		"ts": ts, "device_sig": hex.EncodeToString(sig),
	}, nil)
}

// QueryPeers 查询该文件的 peer 列表。
func (t *TrackerClient) QueryPeers(fileKey string) (*SwarmState, error) {
	var state SwarmState
	err := t.do("GET", "/swarm/peers?file_key="+fileKey, nil, &state)
	return &state, err
}

// Presence 申报本节点在群组中的存在（设置群组密钥后立即上报，
// 管理台设备表“群组”列即时可见，无需等首次共享/下载）。
// 白名单模式下服务器以 HMAC 命中的密钥为准；开放模式取 body 中的 group。
func (t *TrackerClient) Presence(nodeID uint32, group string) error {
	return t.do("POST", "/swarm/presence", map[string]any{
		"node_id": nodeID, "group": group,
	}, nil)
}

func (t *TrackerClient) QueryManifestContext(ctx context.Context, fileKey string) (*Manifest, error) {
	var m Manifest
	err := t.doContext(ctx, "GET", "/swarm/manifest?file_key="+fileKey, nil, &m)
	return &m, err
}

// QueryPeersContext 查询文件 peer 列表，支持任务取消。
func (t *TrackerClient) QueryPeersContext(ctx context.Context, fileKey string) (*SwarmState, error) {
	var state SwarmState
	err := t.doContext(ctx, "GET", "/swarm/peers?file_key="+fileKey, nil, &state)
	return &state, err
}

// QueryManifest 查询块哈希表。
func (t *TrackerClient) QueryManifest(fileKey string) (*Manifest, error) {
	var m Manifest
	err := t.do("GET", "/swarm/manifest?file_key="+fileKey, nil, &m)
	return &m, err
}

// DownloadTask 一个文件的下载任务。
type DownloadTask struct {
	URL        string
	GroupKey   string
	OutputPath string
	ChunkSize  int64
	// 非空 = 内容锚定：下载完成后按整包 SHA-256 校验，并可据此登记到内容身份下做种。
	// 注意：fileKey 就是整包 SHA-256（swarm.FileKey 仅做小写/去空白），**与 URL 无关**——
	// 同一内容无论来自哪个 URL 都属同一 swarm。切勿把 URL 掺入 fileKey，那会破坏内容寻址。
	SHA256     string
	Tracker    *TrackerClient
	Dialer     SwarmPeerDialer
	NodeID     uint32
	Workers    int // 并发拉取协程数（0 = 默认 4；多 peer 并行分块下载）
	OnProgress func(DownloadProgress)
	OnComplete func(error)

	mu           sync.Mutex
	state        string
	err          error
	started      bool
	name         string // 原始文件名（清单登记名 → URL 文件名 → 本地输出名）
	progress     DownloadProgress
	cancelled    bool
	ctx          context.Context
	cancel       context.CancelFunc
	cancelOnce   sync.Once
	completeOnce sync.Once
	stateDone    chan struct{}
	doneOnce     sync.Once
}

// ensureContext lazily creates a task context so zero-value DownloadTask remains usable.
func (t *DownloadTask) ensureContext() context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx == nil {
		t.ctx, t.cancel = context.WithCancel(context.Background())
		if t.cancelled {
			t.cancel()
		}
	}
	return t.ctx
}

// Context 返回任务上下文，供下载编排层和上层组合取消逻辑使用。
func (t *DownloadTask) Context() context.Context { return t.ensureContext() }

// SetContext 设置任务父上下文；必须在任务开始前调用。
func (t *DownloadTask) SetContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state != "" {
		return fmt.Errorf("download task already started")
	}
	if t.cancel != nil {
		t.cancel()
	}
	t.ctx, t.cancel = context.WithCancel(ctx)
	return nil
}

// SetName 设置任务的展示文件名（由下载编排层按信息优先级写入）。
func (t *DownloadTask) SetName(name string) {
	t.mu.Lock()
	if name != "" {
		t.name = name
	}
	t.mu.Unlock()
}

// DisplayName 返回任务的原始文件名（清单登记名 → URL 文件名 → 本地输出名）。
func (t *DownloadTask) DisplayName() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.name
}

// State 返回任务状态（running/done/error）。
func (t *DownloadTask) State() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

// Err 返回任务失败原因（未失败为 nil）。
func (t *DownloadTask) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// Progress 返回当前进度快照（含 P2P/HTTP 块来源计数）。
func (t *DownloadTask) Progress() DownloadProgress {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.progress
}

// SetProgress 写入进度快照（由编排层回写；应用一般无需调用）。
func (t *DownloadTask) SetProgress(p DownloadProgress) {
	t.mu.Lock()
	t.progress = p
	t.mu.Unlock()
}

// DownloadProgress 下载进度。
type DownloadProgress struct {
	FileKey     string
	TotalBytes  int64
	DoneBytes   int64
	ChunkDone   int
	ChunkTotal  int
	PeerSources int
	HTTPSources int
	P2PChunks   int     // 本次下载从 peer（P2P）取到的块数
	HTTPChunks  int     // 本次下载从 HTTP 兜底取到的块数
	Speed       float64 // B/s
	// Resumed 表示本次运行从断点续传（.p2ppart + meta）而非从零开始。
	// 续传时 ChunkDone/DoneBytes 的初值包含上次已完成的部分。
	Resumed bool
}

func (t *DownloadTask) Wait() error {
	for {
		t.mu.Lock()
		st, e := t.state, t.err
		done := t.stateDone
		t.mu.Unlock()
		if st != "running" {
			return e
		}
		if done == nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		<-done
	}
}

func (t *DownloadTask) Cancel() {
	t.cancelOnce.Do(func() {
		t.mu.Lock()
		t.cancelled = true
		if t.state == "running" {
			t.state = "error"
			t.err = context.Canceled
		}
		cancel := t.cancel
		done := t.stateDone
		cb := t.OnComplete
		t.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			t.doneOnce.Do(func() { close(done) })
		}
		if cb != nil {
			t.completeOnce.Do(func() { go cb(context.Canceled) })
		}
	})
}

func (t *DownloadTask) IsCancelled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelled
}

func (t *DownloadTask) setState(st string, err error) {
	t.mu.Lock()
	// 终态不可被后续异步路径覆盖；取消优先级高于成功回写。
	if t.state == "done" || t.state == "error" {
		t.mu.Unlock()
		return
	}
	if t.cancelled && st == "done" {
		t.mu.Unlock()
		return
	}
	if st == "running" && t.stateDone == nil {
		t.stateDone = make(chan struct{})
	}
	t.state = st
	t.err = err
	cb := t.OnComplete
	done := t.stateDone
	t.mu.Unlock()
	// 仅终态（done/error）触发完成回调；每个任务最多触发一次。
	if st == "done" || st == "error" {
		if done != nil {
			t.doneOnce.Do(func() { close(done) })
		}
		t.completeOnce.Do(func() {
			if cb != nil {
				go cb(err)
			}
		})
	}
}

// DownloadFile 执行下载。分流规则（fileKey = 文件 SHA256，内容即身份）：
//   - task.SHA256 为空 → 纯 HTTP 下载（不走 swarm）；完成后自动计算 SHA256
//     并登记为 swarm（本机随即成为做种方）
//   - task.SHA256 非空 → 查询 tracker：有清单 → P2P 优先，拉不到的块由下载方
//     自动 HTTP 兜底（优先 task.URL，其次清单登记的源 URL）；
//     无清单 → 若提供了 URL 则 HTTP 下载并校验内容哈希一致（不一致报错），
//     未提供 URL → 报错
func DownloadFile(task *DownloadTask, nodeID uint32, limits *Limits) error {
	task.mu.Lock()
	if task.started || task.state == "done" || task.state == "error" {
		task.mu.Unlock()
		return fmt.Errorf("download task already started or finished")
	}
	task.started = true
	task.mu.Unlock()
	ctx := task.ensureContext()
	if task.IsCancelled() {
		err := context.Canceled
		task.setState("error", err)
		return err
	}
	if task.IsCancelled() {
		return context.Canceled
	}
	fk := FileKey(task.SHA256)
	if fk == "" && task.URL == "" {
		err := fmt.Errorf("download: SHA256 与 URL 至少提供一个")
		task.setState("error", err)
		return err
	}
	// SHA256 是外部输入（CLI/DLL/HTTP），长度或格式非法时直接拒绝：
	// 防止后续展示层 shaPrefix 截断与查询语义在非法值上静默漂移。
	if fk != "" && !validSHA256(fk) {
		err := fmt.Errorf("download: SHA256 非法（需 64 位十六进制）: %q", shaPrefix(fk, 64))
		task.setState("error", err)
		return err
	}
	task.ChunkSize = chunkSizeOrDefault(task.ChunkSize)
	task.SetName(displayName(task.URL, task.OutputPath)) // 初始名：URL 文件名 / 本地输出名
	task.setState("running", nil)

	if fk == "" {
		// 纯 HTTP 下载：完成后自动计算 SHA256 并登记 swarm（自动做种）
		return httpDownloadAndRegister(ctx, task, "", nodeID, limits)
	}

	tc := task.Tracker
	if tc == nil {
		tc = NewTrackerClient("", task.GroupKey)
	}

	manifest, mErr := tc.QueryManifestContext(ctx, fk)
	if mErr != nil || manifest.FileKey != fk {
		// 服务器无匹配的 swarm：回退 HTTP 下载，完成后校验内容哈希并登记
		if task.URL == "" {
			err := fmt.Errorf("服务器无 SHA256=%s… 的共享，且未提供 HTTP 兜底源", shaPrefix(fk, 12))
			task.setState("error", err)
			return err
		}
		return httpDownloadAndRegister(ctx, task, fk, nodeID, limits)
	}

	// 有清单：登记名优先（原始文件名），P2P 优先 + HTTP 兜底
	if manifest.Name != "" {
		task.SetName(manifest.Name)
	}

	// 清单元数据是 P2P 分块的权威来源：大小、块大小与块哈希必须自洽。
	if manifest.Size <= 0 || manifest.ChunkSize <= 0 || len(manifest.ChunkHashes) != TotalChunks(manifest.Size, manifest.ChunkSize) {
		err := fmt.Errorf("invalid swarm manifest metadata")
		task.setState("error", err)
		return err
	}
	return downloadWithManifest(ctx, task, fk, manifest, nodeID, limits)
}

// httpDownloadAndRegister HTTP 全量下载（首下者）：分块拉取、逐块哈希、持续登记。
// httpDownloadAndRegister 纯 HTTP 下载（分块拉取、逐块哈希、整包哈希）。
// expectSHA 非空时：完成后校验内容哈希一致（不一致报错且不登记 swarm）；
// 一致（或未提供）→ 以内容 SHA256 为 fileKey 登记清单并公告（本机成为做种方）。
func httpDownloadAndRegister(ctx context.Context, task *DownloadTask, expectSHA string, nodeID uint32, limits *Limits) error {
	if ctx == nil {
		ctx = task.Context()
	}

	// HEAD 获取大小
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, task.URL, nil)
	if err != nil {
		task.setState("error", err)
		return err
	}
	resp, err := safeDo(ctx, httpClient, req)
	if err != nil {
		task.setState("error", fmt.Errorf("http head: %w", err))
		return err
	}
	// HEAD 可能被服务器拒绝/不返回长度：回退到 GET whole，避免误判不可下载。
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		_ = resp.Body.Close()
		return httpDownloadWhole(ctx, task, nodeID, limits)
	}
	_ = resp.Body.Close()
	size := resp.ContentLength
	chunkSize := chunkSizeOrDefault(task.ChunkSize)
	if size <= 0 {
		// 无 Content-Length：直接切换到 whole 流式下载，由实际读取字节数决定大小
		return httpDownloadWhole(ctx, task, nodeID, limits)
	}
	totalChunks := TotalChunks(size, chunkSize)

	// Range 能力探测：严格要求 206 + Content-Range + 1 字节响应；
	// 不支持时改走单请求 whole 下载，绝不把 200 全量响应按块写入。
	cap := probeRange(ctx, httpChunkClient, task.URL)
	if !cap.supported {
		return httpDownloadWhole(ctx, task, nodeID, limits)
	}

	// 写入 <output>.p2ppart，全部块成功后再校验并改名为正式文件。
	// 此前直接 O_TRUNC 写正式名：失败会留下"看起来完整、内容残缺"的文件。
	if !acquirePart(task.OutputPath) {
		task.setState("error", errPartBusy)
		return errPartBusy
	}
	defer releasePart(task.OutputPath)
	out, _, _, err := preparePartFile(task.OutputPath, partMeta{
		FileKey: expectSHA, Size: size, ChunkSize: chunkSize, Total: totalChunks,
	})
	if err != nil {
		task.setState("error", err)
		return err
	}
	committed := false
	defer func() {
		_ = out.Close()
		if !committed {
			// 失败：保留 .p2ppart 数据残片（用户可见的证据，也可能是后续
			// 手工恢复的材料），但删除 meta——本路径不使用断点续传，
			// 残留 meta 会让下次 preparePartFile 误判为可续传并跳过未写块。
			removePartMeta(task.OutputPath)
		}
	}()

	var hashes []string
	wholeHash := sha256.New()
	var doneBytes int64
	start := time.Now()

	for i := 0; i < totalChunks; i++ {
		if task.IsCancelled() {
			task.setState("error", fmt.Errorf("cancelled"))
			return fmt.Errorf("cancelled")
		}
		offset := int64(i) * chunkSize
		end := offset + chunkSize - 1
		if end >= size {
			end = size - 1
		}
		chunkCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		data, err := fetchRange(chunkCtx, task.URL, offset, end-offset+1, size)
		cancel()
		if err != nil {
			e := fmt.Errorf("http chunk %d: %w", i, err)
			task.setState("error", e)
			return e
		}
		if limits != nil {
			limits.WaitDownload(len(data))
		}
		h := sha256.Sum256(data)
		hash := hex.EncodeToString(h[:])
		hashes = append(hashes, hash)
		if _, err := out.WriteAt(data, offset); err != nil {
			e := fmt.Errorf("http chunk %d write: %w", i, err)
			task.setState("error", e)
			return e
		}
		wholeHash.Write(data)
		doneBytes += int64(len(data))

		elapsed := time.Since(start).Seconds()
		task.mu.Lock()
		task.progress = DownloadProgress{
			FileKey: expectSHA, TotalBytes: size, DoneBytes: doneBytes,
			ChunkDone: i + 1, ChunkTotal: totalChunks,
			HTTPSources: 1,
			HTTPChunks:  i + 1,
			Speed:       float64(doneBytes) / maxF(elapsed, 0.001),
		}
		p := task.progress
		cb := task.OnProgress
		task.mu.Unlock()
		if cb != nil {
			cb(p)
		}
	}

	// 完成：整包 SHA256 即 fileKey（内容即身份）
	wholeSHA := hex.EncodeToString(wholeHash.Sum(nil))
	if expectSHA != "" && wholeSHA != expectSHA {
		e := fmt.Errorf("内容校验失败：实际 SHA256 %s… 与期望 %s… 不符", shaPrefix(wholeSHA, 12), shaPrefix(expectSHA, 12))
		task.setState("error", e)
		return e
	}

	// 校验并落定为正式文件（失败会丢弃残片）
	if err := finishPart(task.OutputPath, out, wholeSHA); err != nil {
		task.setState("error", err)
		return err
	}
	committed = true

	manifest := Manifest{
		FileKey:     wholeSHA,
		URL:         task.URL,
		Name:        displayName(task.URL, task.OutputPath),
		Group:       task.GroupKey,
		Size:        size,
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
		SHA256:      wholeSHA,
	}
	if tc := task.Tracker; tc != nil {
		_ = tc.RegisterManifest(&manifest)
		full := make([]byte, (totalChunks+7)/8)
		for j := 0; j < totalChunks; j++ {
			full = SetBitmapBit(full, j)
		}
		_ = tc.AnnounceEx(wholeSHA, nodeID, full, 0, uint64(size), 0, totalChunks)
	}
	task.setState("done", nil)
	return nil
}

// downloadWithManifest 有清单时的下载：P2P 优先 + HTTP 兜底。
// V1 简化：peer 列表来自 tracker，但 P2P 拉块依赖 swarm 会话（由上层接线）。
// 如果没有可用 peer 或 P2P 拉取失败，回退到 HTTP。
func downloadWithManifest(ctx context.Context, task *DownloadTask, fk string, manifest *Manifest,
	nodeID uint32, limits *Limits) error {

	// P2P 优先 + HTTP 兜底：由 SwarmDownloader 编排。
	// fetchers 来自上层注入的 Dialer（swarm 会话拉块），拉不到的块自动 HTTP 兜底。
	// 兜底源优先用任务自带的 URL；任务未提供时自动采用清单登记的源 URL
	//（共享方 ShareFile/首下登记时写入）——对端连不上/未持有/缺块时，
	// 由下载方自己直连 HTTP 源补齐，而非依赖对端中转。
	fallbackURL := task.URL
	if fallbackURL == "" {
		fallbackURL = manifest.URL
	}
	d := NewSwarmDownloader(DownloadConfig{
		URL:            fallbackURL,
		FileKey:        fk,
		GroupKey:       task.GroupKey,
		OutputPath:     task.OutputPath,
		ChunkSize:      manifest.ChunkSize,
		SHA256:         task.SHA256,
		ManifestSize:   manifest.Size,
		ManifestHashes: append([]string(nil), manifest.ChunkHashes...),
		Tracker:        task.Tracker,
		Dialer:         task.Dialer,
		NodeID:         task.NodeID,
		Workers:        task.Workers,
		Context:        ctx,
		OnProgress:     task.OnProgress,
		Cancelled:      task.IsCancelled,
	}, limits)
	if err := d.Run(); err != nil {
		task.setState("error", err)
		return err
	}
	task.setState("done", nil)
	return nil
}

// displayName 展示名：优先 URL 的文件名部分，URL 为空（纯 P2P 共享）则用本地输出文件名。
func displayName(url, outputPath string) string {
	if url != "" {
		p := url
		if i := strings.IndexAny(p, "?#"); i >= 0 {
			p = p[:i]
		}
		if i := strings.LastIndexAny(p, "/\\"); i >= 0 {
			p = p[i+1:]
		}
		if p != "" {
			return p
		}
	}
	if outputPath != "" {
		return filepath.Base(outputPath)
	}
	return ""
}

// httpDownloadWhole 单请求全量下载（服务器不支持 Range 时）：流式写盘，
// 顺带计算块哈希与整包 SHA256，完成后登记 swarm（同分块下载路径）。
func httpDownloadWhole(ctx context.Context, task *DownloadTask, nodeID uint32, limits *Limits) error {
	if ctx == nil {
		ctx = task.Context()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, task.URL, nil)
	if err != nil {
		task.setState("error", err)
		return err
	}
	// 这里可能是用户显式给的 URL，也可能是我们从清单拿到的兜底源；
	// 一律走 safeDo 校验目标地址（防被当作 SSRF 代理）。
	resp, err := safeDo(ctx, httpClient, req)
	if err != nil {
		e := fmt.Errorf("http get: %w", err)
		task.setState("error", e)
		return e
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		e := fmt.Errorf("http get: status %d", resp.StatusCode)
		task.setState("error", e)
		return e
	}

	// whole 路径支持 chunked 响应且检查所有写盘错误。
	// 同样写 .p2ppart，成功后才改名为正式文件。
	if !acquirePart(task.OutputPath) {
		task.setState("error", errPartBusy)
		return errPartBusy
	}
	defer releasePart(task.OutputPath)
	// whole 路径的总大小可能未知（chunked）：先用响应长度，未知时按 0 占位，
	// 写完后按实际大小截断再校验。
	wholeSize := resp.ContentLength
	if wholeSize < 0 {
		wholeSize = 0
	}
	out, _, _, err := preparePartFile(task.OutputPath, partMeta{
		FileKey: task.SHA256, Size: wholeSize, ChunkSize: DefaultChunkSize,
		Total: TotalChunks(wholeSize, DefaultChunkSize),
	})
	if err != nil {
		task.setState("error", err)
		return err
	}
	committed2 := false
	defer func() {
		_ = out.Close()
		if !committed2 {
			removePartMeta(task.OutputPath)
		}
	}()

	const chunkSize = DefaultChunkSize
	totalChunks := int(-1)
	if resp.ContentLength > 0 {
		totalChunks = TotalChunks(resp.ContentLength, chunkSize)
	}
	var hashes []string
	whole := sha256.New()
	var doneBytes int64
	var hashedBytes int64 // 已落入 hashes 的字节数（块边界水位）
	start := time.Now()
	buf := make([]byte, 32*1024)
	chunkHasher := sha256.New()
	for {
		if task.IsCancelled() {
			task.setState("error", fmt.Errorf("cancelled"))
			return fmt.Errorf("cancelled")
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if limits != nil {
				limits.WaitDownload(n)
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				e := fmt.Errorf("http write: %w", werr)
				task.setState("error", e)
				return e
			}
			whole.Write(buf[:n])
			chunkHasher.Write(buf[:n])
			doneBytes += int64(n)
			if doneBytes%chunkSize == 0 { // 块边界
				hashes = append(hashes, hex.EncodeToString(chunkHasher.Sum(nil)))
				chunkHasher.Reset()
				hashedBytes = doneBytes
			}
			if task.Tracker != nil {
				task.mu.Lock()
				task.progress = DownloadProgress{
					FileKey: task.SHA256, TotalBytes: resp.ContentLength, DoneBytes: doneBytes,
					ChunkDone: len(hashes), ChunkTotal: totalChunks,
					HTTPSources: 1, HTTPChunks: len(hashes),
					Speed: float64(doneBytes) / maxF(time.Since(start).Seconds(), 0.001),
				}
				p := task.progress
				cb := task.OnProgress
				task.mu.Unlock()
				if cb != nil {
					cb(p)
				}
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				e := fmt.Errorf("http read: %w", rerr)
				task.setState("error", e)
				return e
			}
			break
		}
	}
	// 收尾最后一块（不能依赖 n < len(buf) 判断 EOF——最后一次读可能恰好填满缓冲）
	if doneBytes > hashedBytes {
		hashes = append(hashes, hex.EncodeToString(chunkHasher.Sum(nil)))
	}

	wholeSHA := hex.EncodeToString(whole.Sum(nil))
	if task.SHA256 != "" && wholeSHA != task.SHA256 {
		e := fmt.Errorf("内容校验失败：实际 SHA256 %s… 与期望 %s… 不符", shaPrefix(wholeSHA, 12), shaPrefix(task.SHA256, 12))
		task.setState("error", e)
		return e
	}

	// 落定为正式文件：whole 路径的总大小在 chunked 响应下事先未知，
	// 需先截断到实际字节数（预分配时按 0 或 ContentLength 占位）。
	if err := out.Truncate(doneBytes); err != nil {
		e := fmt.Errorf("truncate part: %w", err)
		task.setState("error", e)
		return e
	}
	if err := finishPart(task.OutputPath, out, wholeSHA); err != nil {
		task.setState("error", err)
		return err
	}
	committed2 = true

	if tc := task.Tracker; tc != nil {
		m := Manifest{FileKey: wholeSHA, URL: task.URL,
			Name: displayName(task.URL, task.OutputPath), Group: task.GroupKey,
			Size: doneBytes, ChunkSize: chunkSize, ChunkHashes: hashes, SHA256: wholeSHA}
		_ = tc.RegisterManifest(&m)
		full := make([]byte, (len(hashes)+7)/8)
		for j := 0; j < len(hashes); j++ {
			full = SetBitmapBit(full, j)
		}
		_ = tc.AnnounceEx(wholeSHA, nodeID, full, 0, uint64(doneBytes), 0, len(hashes))
	}
	task.setState("done", nil)
	return nil
}
