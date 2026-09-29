package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"p2p/pkg/session"
	"p2p/pkg/swarm"
)

// SwarmLimits 节点级限速配置。
type SwarmLimits struct {
	mu          sync.Mutex
	limits      *swarm.Limits
	uploadBPS   int64
	downloadBPS int64
}

// SetUploadLimit 设置本节点 P2P 上传限速（字节/秒，0 = 不限速，默认不限）。
func (n *Node) SetUploadLimit(bytesPerSec int64) {
	n.limitsMu.Lock()
	defer n.limitsMu.Unlock()
	if n.limits == nil {
		n.limits = swarm.NewLimits(0, 0)
	}
	n.limits.SetUploadLimit(bytesPerSec)
}

// SetDownloadLimit 设置本节点 P2P 下载限速（字节/秒，0 = 不限速，默认不限）。
func (n *Node) SetDownloadLimit(bytesPerSec int64) {
	n.limitsMu.Lock()
	defer n.limitsMu.Unlock()
	if n.limits == nil {
		n.limits = swarm.NewLimits(0, 0)
	}
	n.limits.SetDownloadLimit(bytesPerSec)
}

func (n *Node) getLimits() *swarm.Limits {
	n.limitsMu.Lock()
	defer n.limitsMu.Unlock()
	if n.limits == nil {
		n.limits = swarm.NewLimits(0, 0)
	}
	return n.limits
}

// DownloadTask 一个文件的下载任务句柄。
type DownloadTask = swarm.DownloadTask

// DownloadProgress 下载进度。
type DownloadProgress = swarm.DownloadProgress

// DownloadFile 下载文件。分流规则（fileKey = 文件 SHA256，内容即身份）：
//   - task.SHA256 为空 → 纯 HTTP 下载（不走 swarm）；完成后自动计算 SHA256
//     并登记为 swarm，本机随即成为做种方
//   - task.SHA256 非空 → P2P 加速下载：有共享则 P2P 优先，拉不到的块由本机
//     （下载方）自动 HTTP 兜底——优先 task.URL，未提供时采用清单里共享方
//     登记的源 URL；服务器无匹配 → 回退 HTTP 下载并校验内容哈希一致（不一致报错）
//
// 下载成功后本机自动注册为该文件的块供应方（自动做种），
// 且登记信息会随服务器重连自动重新申报。
func (n *Node) DownloadFile(task *swarm.DownloadTask) error {
	if task.GroupKey != "" {
		n.AppendSwarmGroupKey(task.GroupKey) // 参与群组即信任（应答他人 swarm 打洞/握手）
	}
	task.Tracker = swarm.NewTrackerClient(n.trackerURL(), task.GroupKey)
	task.Tracker.SetIdentity(n.id.Load(), n.priv)
	task.NodeID = n.id.Load() // API 层明确写入真实节点 ID，避免公告/自节点过滤使用 0
	// 建立 swarm peer 管理器（用于 P2P 拉块与服务方上传量公告）
	mgr := newSwarmPeerManager(n, task.GroupKey)
	mgr.tracker = task.Tracker
	mgr.fileKey = swarm.FileKey(task.SHA256)
	mgr.nodeID = n.id.Load()
	// 编排器进度 → 回写 task（供 Progress()/任务管理查询）并透传给用户回调
	userProgress := task.OnProgress
	task.OnProgress = func(p swarm.DownloadProgress) {
		task.SetProgress(p)
		if userProgress != nil {
			userProgress(p)
		}
	}
	task.Dialer = func(peerID uint32, gk string) (swarm.ChunkFetcher, error) {
		sess, err := mgr.EnsureSession(peerID)
		if err != nil {
			return nil, err
		}
		return &swarmSessionFetcher{sess: sess, peerID: peerID,
			onBad: func() { mgr.Blacklist(peerID) },
			onGood: func(bytes int) {
				mgr.MarkGood(peerID)
				if batch, ok := mgr.addCredit(peerID, uint64(bytes)); ok {
					if err := sendCreditWithRetry(task.Context(), task, batch); err != nil {
						n.logf("上传贡献上报失败: seeder=%d bytes=%d err=%v", batch.seederID, batch.bytes, err)
					} else {
						mgr.ackCredit(batch.requestID)
					}
				}
			}}, nil
	}
	n.dlMu.Lock()
	n.dlTasks[task] = struct{}{}
	n.dlMu.Unlock()
	defer func() {
		n.dlMu.Lock()
		delete(n.dlTasks, task)
		n.dlMu.Unlock()
	}()

	err := swarm.DownloadFile(task, n.id.Load(), n.getLimits())
	flushManagerCredits(task, mgr)
	mgr.CloseAll()
	if err == nil {
		n.registerDownloadedHash(task) // 同步收尾：返回即完成 SHA256 登记与自动做种
	}
	return err
}

func sendCreditWithRetry(ctx context.Context, task *swarm.DownloadTask, batch creditBatch) error {
	if task.Tracker == nil || batch.bytes == 0 {
		return nil
	}
	var err error
	for i := 0; i < 3; i++ {
		err = task.Tracker.CreditContext(ctx, swarm.FileKey(task.SHA256), task.GroupKey, batch.seederID, batch.bytes, batch.requestID, time.Now().Unix())
		if err == nil {
			return nil
		}
		if ctx != nil {
			select {
			case <-ctx.Done():
				return err
			default:
			}
		}
		time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
	}
	return err
}

func flushManagerCredits(task *swarm.DownloadTask, mgr *swarmPeerManager) {
	for _, batch := range mgr.takeCredits() {
		if err := sendCreditWithRetry(context.Background(), task, batch); err != nil {
			if mgr.node != nil {
				mgr.node.logf("上传贡献尾量上报失败: seeder=%d bytes=%d err=%v", batch.seederID, batch.bytes, err)
			}
		} else {
			mgr.ackCredit(batch.requestID)
		}
	}
}

// 把本机注册为块供应方（自动做种）。登记信息进入本机注册表，服务器重连后自动重新申报。
func (n *Node) registerDownloadedHash(task *swarm.DownloadTask) {
	if task.Tracker == nil || task.OutputPath == "" {
		return
	}
	f, err := os.Open(task.OutputPath)
	if err != nil {
		return
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		f.Close()
		return
	}
	f.Close()
	sum := hex.EncodeToString(h.Sum(nil))
	task.SHA256 = sum

	// 完整清单从 tracker 取回（含块哈希），登记到内容身份下并做种
	m, mErr := task.Tracker.QueryManifest(swarm.FileKey(task.SHA256))
	if mErr != nil || m.FileKey == "" {
		return
	}
	n.registerShare(*m, task.OutputPath, task.GroupKey)
}

// validFileKeyHex 校验 fileKey 为 64 位小写十六进制（内容身份格式）。
func validFileKeyHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func fullBitmap(total int) []byte {
	if total <= 0 {
		return nil
	}
	b := make([]byte, (total+7)/8)
	for i := 0; i < total; i++ {
		swarm.SetBitmapBit(b, i)
	}
	return b
}

// ShareFile 把本地文件登记为指定源 URL 的 swarm 供应（做种）。
// 自动计算块哈希与整文件 SHA-256，fileKey 内容锚定；Web 台随即可见。
func (n *Node) ShareFile(url, groupKey, path string) error {
	n.AppendSwarmGroupKey(groupKey) // 做种方信任该群组（应答他人 swarm 打洞/握手）
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("share: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("share: %w", err)
	}
	defer f.Close()

	const cs = swarm.DefaultChunkSize
	var hashes []string
	whole := sha256.New()
	buf := make([]byte, cs)
	for {
		rn, rerr := f.Read(buf)
		if rn > 0 {
			ch := sha256.Sum256(buf[:rn])
			hashes = append(hashes, hex.EncodeToString(ch[:]))
			whole.Write(buf[:rn])
		}
		if rerr != nil {
			break
		}
	}
	sum := hex.EncodeToString(whole.Sum(nil))
	m := swarm.Manifest{FileKey: sum, URL: url, Name: filepath.Base(path), Group: groupKey,
		Size: st.Size(), ChunkSize: cs, ChunkHashes: hashes, SHA256: sum}
	if err := n.registerShare(m, path, groupKey); err != nil {
		return fmt.Errorf("share: %w", err)
	}
	n.logf("已共享: %s（SHA256 %s…，%d 块）", path, sum[:12], len(hashes))
	return nil
}

// registerShare 登记（申报）一个共享文件：写 tracker 清单 + 公告全量持有 +
// 记入本机注册表（服务器重连后自动重新申报）。
func (n *Node) registerShare(m swarm.Manifest, path, groupKey string) error {
	// FileKey 来自 tracker HTTP 响应（外部输入）：必须校验为 64 位 hex。
	// 非 hex 的短值会污染 swarmFiles 注册表（shared 展示/serveSwarmChunk 寻址）
	// 并把坏清单扩散到注册链路。
	if !validFileKeyHex(m.FileKey) {
		return fmt.Errorf("share: manifest fileKey invalid: %q", func() string {
			if len(m.FileKey) > 32 {
				return m.FileKey[:32]
			}
			return m.FileKey
		}())
	}
	n.AppendSwarmGroupKey(groupKey)
	tc := swarm.NewTrackerClient(n.trackerURL(), groupKey)
	if err := tc.RegisterManifest(&m); err != nil {
		return err
	}
	tc.AnnounceEx(m.FileKey, n.id.Load(), fullBitmap(len(m.ChunkHashes)), 0, 0, 0, 0)
	n.swarmMu.Lock()
	// ChunkSize 须从清单带入：serveSwarmChunk 按它读块，恒 0 会退化为默认
	// 256KB——未来非默认块大小的清单会导致做种方按错误边界读块、下载方哈希全败
	n.swarmFiles[m.FileKey] = &swarmShare{Manifest: m, Path: path, Group: groupKey, ChunkSize: m.ChunkSize}
	n.swarmMu.Unlock()
	return nil
}

// reannounceAll 重新申报本机全部共享文件（服务器重启/重连后数据自愈）。
func (n *Node) reannounceAll() {
	n.swarmMu.Lock()
	shares := make([]swarmShare, 0, len(n.swarmFiles))
	for _, sh := range n.swarmFiles {
		shares = append(shares, *sh)
	}
	keys := append([]string(nil), n.swarmKeys...)
	n.swarmMu.Unlock()
	for _, sh := range shares {
		// Close 后停止申报：tracker HTTP 请求有时限但无需在节点已停止后继续发出
		select {
		case <-n.closed:
			return
		default:
		}
		n.registerShare(sh.Manifest, sh.Path, sh.Group)
	}
	// 群组归属重新申报（presence 随服务器重启清零）
	for _, k := range keys {
		n.announcePresence(k)
	}
	if len(shares) > 0 {
		n.logf("已重新申报 %d 个共享文件", len(shares))
	}
}

// swarmShare 本机注册表里的一条共享记录（含完整清单，供服务器重连后重新申报）。
type swarmShare struct {
	Manifest        swarm.Manifest
	Path            string
	Group           string
	ChunkSize       int64  // 做种读块的大小（= 清单 chunk_size；0 = 默认 256KB）
	UploadedPending uint64 // 尚未公告的上传字节
	TotalUploaded   uint64 // 已累计公告的上传字节
}

// SwarmShare 本机共享的一个文件。
type SwarmShare struct {
	FileKey string
	Path    string
}

// SharedFiles 返回本机注册为供应方的文件列表。
func (n *Node) SharedFiles() []SwarmShare {
	n.swarmMu.Lock()
	defer n.swarmMu.Unlock()
	out := make([]SwarmShare, 0, len(n.swarmFiles))
	for fk, sh := range n.swarmFiles {
		out = append(out, SwarmShare{FileKey: fk, Path: sh.Path})
	}
	return out
}

// swarmSessionFetcher 将 session 的 RequestSwarmChunk 适配为 ChunkFetcher 接口。
type swarmSessionFetcher struct {
	sess   *session.Session
	peerID uint32
	onBad  func()      // 坏块回调（拉黑该 peer）
	onGood func(n int) // 成功拉块回调（上报下载贡献）
}

func (f *swarmSessionFetcher) RequestChunk(fileKey string, chunkIndex int, timeout time.Duration) ([]byte, error) {
	return f.sess.RequestSwarmChunk(fileKey, chunkIndex, timeout)
}

func (f *swarmSessionFetcher) RequestChunkContext(ctx context.Context, fileKey string, chunkIndex int, timeout time.Duration) ([]byte, error) {
	return f.sess.RequestSwarmChunkContext(ctx, fileKey, chunkIndex, timeout)
}
func (f *swarmSessionFetcher) Close()         { f.sess.Close() }
func (f *swarmSessionFetcher) NodeID() uint32 { return f.peerID }
func (f *swarmSessionFetcher) ReportBad() {
	if f.onBad != nil {
		f.onBad() // 满 3 次由 peer 管理器拒绝再连
	}
}
func (f *swarmSessionFetcher) ReportGood(n int) {
	if f.onGood != nil {
		f.onGood(n) // 下载贡献上报（节流后 POST /swarm/credit）
	}
}

// SessionCount 返回活动会话数。
func (n *Node) SessionCount() int {
	return int(n.sessCount.Load())
}

// PeerSession 活动会话的快照信息（Sessions 枚举返回）。
type PeerSession struct {
	PeerID   uint32 // 对端数字 ID
	Initiate bool   // true = 本端主动连接；false = 对端连入
}

// Sessions 返回当前全部活动会话的快照（配合 DisconnectPeer/DisconnectAll 使用）。
func (n *Node) Sessions() []PeerSession {
	n.sessMu.Lock()
	out := make([]PeerSession, 0, len(n.sessSet))
	for s := range n.sessSet {
		out = append(out, PeerSession{PeerID: s.ID(), Initiate: s.Initiator()})
	}
	n.sessMu.Unlock()
	return out
}

// GroupMembers 查询群组成员（在线用户名称 + 身份 ID），分页。
// page 从 1 起（默认 1）；size 每页数量（1~100，默认/最大 100）。
// 返回 JSON：
//
//	{"group":"xx","page":1,"size":100,"total":N,"pages":P,
//	 "members":[{"id":123,"name":"设备名","online":true}]}
//
// 数据来自服务器公开接口 /api/group（游客群组查询页同一数据源，不含 KEY/地址）。
func (n *Node) GroupMembers(groupKey string, page, size int) ([]byte, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 100
	}
	if size > 100 {
		size = 100
	}
	url := fmt.Sprintf("%s/api/group?qz=%s&page=%d&size=%d",
		n.trackerURL(), url.QueryEscape(groupKey), page, size)
	resp, err := apiHTTP.Get(url)
	if err != nil {
		return nil, fmt.Errorf("group query: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("group query: HTTP %d", resp.StatusCode)
	}
	var gr struct {
		Group   string `json:"group"`
		Page    int    `json:"page"`
		Size    int    `json:"size"`
		Total   int    `json:"devices_total"`
		Pages   int    `json:"devices_total_pages"`
		Devices []struct {
			ID     uint32 `json:"id"`
			Name   string `json:"name"`
			Online bool   `json:"online"`
		} `json:"devices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&gr); err != nil {
		return nil, fmt.Errorf("group query: %w", err)
	}
	type member struct {
		ID     uint32 `json:"id"`
		Name   string `json:"name"`
		Online bool   `json:"online"`
	}
	members := make([]member, 0, len(gr.Devices))
	for _, d := range gr.Devices {
		members = append(members, member{ID: d.ID, Name: d.Name, Online: d.Online})
	}
	return json.Marshal(map[string]any{
		"group": gr.Group, "page": gr.Page, "size": gr.Size,
		"total": gr.Total, "pages": gr.Pages, "members": members,
	})
}
