package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"p2p/pkg/secure"
)

// swarmFile 服务器端登记的一个文件 swarm。
type swarmFile struct {
	Manifest swarmManifestJSON          `json:"manifest"`
	Group    string                     `json:"group"` // 登记时使用的群组密钥（即群组名）
	Peers    map[uint32]*swarmPeerEntry `json:"peers"`
}

type swarmManifestJSON struct {
	FileKey     string   `json:"file_key"`
	Name        string   `json:"name,omitempty"`  // 文件名（登记方提供）
	Group       string   `json:"group,omitempty"` // 登记方申报的群组名（开放模式）
	URL         string   `json:"url"`
	Size        int64    `json:"size"`
	ChunkSize   int64    `json:"chunk_size"`
	ChunkHashes []string `json:"chunk_hashes"`
	SHA256      string   `json:"sha256"`
}

type swarmPeerEntry struct {
	NodeID     uint32    `json:"node_id"`
	Addr       string    `json:"addr,omitempty"` // 公告来源 IP:Port
	Bitmap     []byte    `json:"bitmap"`
	ChunkCount int       `json:"chunk_count"`
	Uploaded   uint64    `json:"uploaded"`
	Downloaded uint64    `json:"downloaded"`
	P2PChunks  int       `json:"p2p_chunks"`  // 本次下载从 peer 取到的块数
	HTTPChunks int       `json:"http_chunks"` // 本次下载从 HTTP 兜底取到的块数
	LastSeen   time.Time `json:"last_seen"`
}

// swarmRegistry 内存登记表 + JSONL 落盘。
type swarmRegistry struct {
	mu          sync.Mutex
	files       map[string]*swarmFile
	presence    map[uint32]map[string]struct{} // 节点主动申报的群组归属（设置群组密钥即上报，无需等共享文件）
	creditSeen  map[string]creditRecord
	groupCredit map[string]groupCreditTotals
}

type creditRecord struct {
	at       time.Time
	accepted bool
	ready    chan struct{}
}

type groupCreditTotals struct {
	uploadedBySeeder map[uint32]uint64
	downloaded       uint64
}

func newSwarmRegistry() *swarmRegistry {
	return &swarmRegistry{
		files: make(map[string]*swarmFile), presence: make(map[uint32]map[string]struct{}),
		creditSeen: make(map[string]creditRecord), groupCredit: make(map[string]groupCreditTotals),
	}
}

// swarm/清单的容量上限（开放模式可无鉴权登记，防内存耗尽）
const (
	maxSwarmEntries   = 5000
	maxManifestHashes = 100000
	maxCreditBytes    = 64 << 20
	maxCreditSeen     = 100000
	creditTimeWindow  = 10 * time.Minute
	maxGroupNameLen   = 128 // presence 群组名长度上限
	maxGroupsPerNode  = 64  // 每节点可申报的群组数上限
)

// registerManifestErr 带容量校验的登记；超限返回错误文本。
func (r *swarmRegistry) registerManifestErr(m swarmManifestJSON, group string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.files[m.FileKey]; !ok && len(r.files) >= maxSwarmEntries {
		return "swarm registry full"
	}
	if len(m.ChunkHashes) > maxManifestHashes {
		return "too many chunks"
	}
	sf, ok := r.files[m.FileKey]
	if !ok {
		sf = &swarmFile{Peers: make(map[uint32]*swarmPeerEntry)}
		r.files[m.FileKey] = sf
	} else if sf.Group != group || !manifestEquivalent(sf.Manifest, m) {
		return "manifest conflict"
	}
	sf.Manifest = m
	sf.Group = group
	return ""
}

func manifestEquivalent(a, b swarmManifestJSON) bool {
	if a.FileKey != b.FileKey || a.URL != b.URL || a.Size != b.Size || a.ChunkSize != b.ChunkSize || a.SHA256 != b.SHA256 || !equalStrings(a.ChunkHashes, b.ChunkHashes) {
		return false
	}
	return true
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

var peerExpiry = 30 * time.Minute

// sweepExpired 清除 swarm 内长时间未活动的 peer（调用方须持 r.mu）。
func (r *swarmRegistry) sweepExpired(sf *swarmFile, now time.Time) {
	for id, p := range sf.Peers {
		if now.Sub(p.LastSeen) > peerExpiry {
			delete(sf.Peers, id)
		}
	}
}

func validBitmap(bitmap []byte, total int) bool {
	if total < 0 || len(bitmap) > (total+7)/8 {
		return false
	}
	if len(bitmap) == 0 {
		return true
	}
	if total%8 != 0 && len(bitmap) == (total+7)/8 {
		return bitmap[len(bitmap)-1]&^byte((1<<uint(total%8))-1) == 0
	}
	return true
}

// 按单调取大记录（客户端可能重复公告同一累计值，不可增量累加——
// 曾因按 += 累加导致 965 块的文件显示 ↓227.6 GB 的天文数字）。
func (r *swarmRegistry) announce(fileKey string, nodeID uint32, addr string, bitmap []byte,
	uploaded, downloaded uint64, p2pChunks, httpChunks int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sf, ok := r.files[fileKey]
	if !ok {
		return // 未见清单，忽略
	}
	p, ok := sf.Peers[nodeID]
	if !ok {
		p = &swarmPeerEntry{NodeID: nodeID}
		sf.Peers[nodeID] = p
	}
	if addr != "" {
		p.Addr = addr
	}
	if bitmap != nil { // 位图缺省 = 保持不变（如服务方只公告上传量时）
		p.Bitmap = bitmap
		p.ChunkCount = countBits(bitmap)
	}
	if uploaded > p.Uploaded {
		p.Uploaded = uploaded
	}
	if downloaded > p.Downloaded {
		p.Downloaded = downloaded
	}
	if p2pChunks > p.P2PChunks {
		p.P2PChunks = p2pChunks
	}
	if httpChunks > p.HTTPChunks {
		p.HTTPChunks = httpChunks
	}
	p.LastSeen = time.Now()
	r.sweepExpired(sf, p.LastSeen)
}

func (r *swarmRegistry) getManifest(fileKey string) (swarmManifestJSON, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sf, ok := r.files[fileKey]
	if !ok {
		return swarmManifestJSON{}, false
	}
	return sf.Manifest, true
}

// snapshotFile 深拷贝一条 swarm（Peers map 复制；Manifest 内 slice 注册后不变，可共享）。
func snapshotFile(sf *swarmFile) swarmFile {
	out := *sf
	out.Peers = make(map[uint32]*swarmPeerEntry, len(sf.Peers))
	for id, p := range sf.Peers {
		pc := *p
		out.Peers[id] = &pc
	}
	return out
}

// getPeers 返回文件 swarm 的快照（深拷贝 Peers）：调用方无须持锁即可安全遍历。
func (r *swarmRegistry) getPeers(fileKey string) (swarmFile, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sf, ok := r.files[fileKey]
	if !ok {
		return swarmFile{}, false
	}
	r.sweepExpired(sf, time.Now())
	return snapshotFile(sf), true
}

// remove 删除一个 swarm 登记（管理操作：清理垃圾/被污染清单）。
// 返回是否确有删除：不存在的 key 不产生"已删除"事件。
func (r *swarmRegistry) remove(fileKey string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.files[fileKey]; !ok {
		return false
	}
	delete(r.files, fileKey)
	return true
}

// clear 清空全部 swarm 登记。
func (r *swarmRegistry) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files = make(map[string]*swarmFile)
	r.creditSeen = make(map[string]creditRecord)
	r.groupCredit = make(map[string]groupCreditTotals)
	r.presence = make(map[uint32]map[string]struct{})
}

// sweepPeers 清除各 swarm 内长时间未活动的 peer 登记条目（保留清单与 presence：
// 客户端不会因内存清理重新申报，清掉清单会让 P2P 下载退化且无自愈路径）。
func (r *swarmRegistry) sweepPeers(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sf := range r.files {
		r.sweepExpired(sf, now)
	}
}

// sweepCreditSeen 清理过期的记账请求记录（全量）。供 gcLoop 周期调用。
func (r *swarmRegistry) sweepCreditSeen(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, rec := range r.creditSeen {
		if now.Sub(rec.at) > creditTimeWindow {
			delete(r.creditSeen, k)
		}
	}
}

// sweepCreditSeenLocked 分摊式过期清理（调用方须持 r.mu）：最多清 limit 条，
// 让热路径（每个新 credit 请求）避免持锁遍历十万级 map 阻塞其他端点。
func (r *swarmRegistry) sweepCreditSeenLocked(now time.Time, limit int) {
	for k, rec := range r.creditSeen {
		if now.Sub(rec.at) > creditTimeWindow {
			delete(r.creditSeen, k)
			if limit > 0 {
				limit--
				if limit == 0 {
					return
				}
			}
		}
	}
}

func (r *swarmRegistry) groupCreditSnapshot(group string) (uploaded, downloaded uint64, bySeeder map[uint32]uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	stats := r.groupCredit[group]
	bySeeder = make(map[uint32]uint64, len(stats.uploadedBySeeder))
	for seeder, bytes := range stats.uploadedBySeeder {
		bySeeder[seeder] = bytes
		uploaded += bytes
	}
	return uploaded, stats.downloaded, bySeeder
}

// nodeGroups 每个节点参与的群组列表（设备表/详情展示用）。
// 合并两处来源：swarm 文件 peers（实际参与做种/下载）+ 节点主动申报的 presence
// （设置群组密钥后立即上报，无需等首次共享）。
func (r *swarmRegistry) nodeGroups() map[uint32][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[uint32][]string)
	add := func(nid uint32, g string) {
		if g == "" {
			g = "未分组"
		}
		for _, x := range out[nid] {
			if x == g {
				return
			}
		}
		out[nid] = append(out[nid], g)
	}
	for _, sf := range r.files {
		g := sf.Group
		if g == "" {
			g = "未分组"
		}
		for nid := range sf.Peers {
			add(nid, g)
		}
	}
	for nid, groups := range r.presence {
		for g := range groups {
			add(nid, g)
		}
	}
	return out
}

// setPresence 记录节点申报的群组归属（设备表“群组”列即时可见）。
// 群组名长度与每节点群组数设上限：开放模式下恶意节点此前可用超长群组名
// 或海量群组申报膨胀内存。
func (r *swarmRegistry) setPresence(nodeID uint32, group string) {
	if nodeID == 0 || group == "" || len(group) > maxGroupNameLen {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.presence[nodeID] == nil {
		if len(r.presence) >= 50000 {
			return // 防伪造 node_id 无限膨胀
		}
		r.presence[nodeID] = make(map[string]struct{})
	}
	if len(r.presence[nodeID]) >= maxGroupsPerNode {
		if _, ok := r.presence[nodeID][group]; !ok {
			return // 已达上限且是新群组：拒绝申报
		}
	}
	r.presence[nodeID][group] = struct{}{}
}

// presenceNodes 申报过归属指定群组的节点 ID 列表（群组查询页成员来源之一）。
func (r *swarmRegistry) presenceNodes(group string) []uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []uint32
	for nid, groups := range r.presence {
		if _, ok := groups[group]; ok {
			out = append(out, nid)
		}
	}
	return out
}

// uploadStat 单设备的有效累计上传（全局周期清零；同 IP 互传默认不计入）。
type uploadStat struct {
	Total uint64 `json:"total"`
}

// uploads 设备累计上传表（内存；随服务器重启清零）+ 各设备的已知来源 IP。
var (
	uploadMu    sync.Mutex
	uploadStats = make(map[uint32]*uploadStat)
	deviceIPs   = make(map[uint32]string) // nodeID → 最近公告来源 IP

	// 上传清零周期锚点：设置生效（保存/启动）当日 0 点。
	// 清零发生在锚点起第 N 天的 0 点，不足一天按次日 0 点。
	uploadCycleMu    sync.Mutex
	uploadCycleStart = time.Now()
)

// ResetUploadCycleAnchor 上传清零周期锚点重置为“当日 0 点”（设置保存/进程启动时调用）。
func ResetUploadCycleAnchor() {
	now := time.Now()
	uploadCycleMu.Lock()
	uploadCycleStart = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	uploadCycleMu.Unlock()
}

// cycleResetAt 锚点起第 days 天的 0 点（本次周期的清零时刻）。
func cycleResetAt(anchor time.Time, days int) time.Time {
	day0 := time.Date(anchor.Year(), anchor.Month(), anchor.Day(), 0, 0, 0, 0, anchor.Location())
	return day0.AddDate(0, 0, days)
}

// NextUploadReset 下一次累计上传清零时间；days<=0 返回零值（未开启清零）。
func NextUploadReset(days int) time.Time {
	if days <= 0 {
		return time.Time{}
	}
	uploadCycleMu.Lock()
	anchor := uploadCycleStart
	uploadCycleMu.Unlock()
	t := cycleResetAt(anchor, days)
	now := time.Now()
	for t.Before(now) {
		t = cycleResetAt(t, days)
	}
	return t
}

// rollUploadCycle 到达清零点则清空全部设备累计上传并推进锚点。返回是否发生清零。
func rollUploadCycle(days int) bool {
	if days <= 0 {
		return false
	}
	uploadCycleMu.Lock()
	defer uploadCycleMu.Unlock()
	now := time.Now()
	t := cycleResetAt(uploadCycleStart, days)
	if now.Before(t) {
		return false
	}
	uploadMu.Lock()
	uploadStats = make(map[uint32]*uploadStat)
	deviceIPs = make(map[uint32]string)
	uploadMu.Unlock()
	for !now.Before(t) {
		uploadCycleStart = t
		t = cycleResetAt(t, days)
	}
	return true
}

// noteDeviceIP 记录节点公告来源 IP（供同 IP 排除判断）。
func noteDeviceIP(nodeID uint32, ip string) {
	if nodeID == 0 || ip == "" {
		return
	}
	uploadMu.Lock()
	if _, ok := deviceIPs[nodeID]; !ok && len(deviceIPs) >= 50000 {
		uploadMu.Unlock()
		return // 开放模式下 node_id 攻击者可控：超上限不再记录（防内存耗尽）
	}
	deviceIPs[nodeID] = ip
	uploadMu.Unlock()
}

func clearDeviceUpload(id uint32) {
	uploadMu.Lock()
	delete(uploadStats, id)
	delete(deviceIPs, id)
	uploadMu.Unlock()
}

// sameIPCounts=false 时，下载方来源 IP 与做种方已知 IP 相同则不计入（同 IP 互传排除）。
func (r *swarmRegistry) creditUploadTo(seederID uint32, downloaderIP string, bytes uint64, days int, sameIPCounts bool) bool {
	if days > 0 {
		rollUploadCycle(days)
	}
	if bytes == 0 || bytes > maxCreditBytes {
		return false
	}
	if !sameIPCounts {
		uploadMu.Lock()
		seederIP := deviceIPs[seederID]
		uploadMu.Unlock()
		if seederIP != "" && normalizeIP(seederIP) == normalizeIP(downloaderIP) {
			return false // 同 IP 互传：排除
		}
	}
	uploadMu.Lock()
	defer uploadMu.Unlock()
	st := uploadStats[seederID]
	if st == nil {
		if len(uploadStats) >= 50000 {
			return false // 防伪造 node_id 无限膨胀
		}
		st = &uploadStat{}
		uploadStats[seederID] = st
	}
	if ^uint64(0)-st.Total < bytes {
		return false
	}
	st.Total += bytes
	return true
}

func normalizeIP(s string) string {
	if ip := net.ParseIP(strings.TrimSpace(s)); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String()
		}
		return ip.String()
	}
	return strings.TrimSpace(s)
}

// uploadedTotal 查询设备当前周期的累计上传（先按周期判断是否清零）。
func uploadedTotal(nodeID uint32, days int) uint64 {
	if days > 0 {
		rollUploadCycle(days)
	}
	uploadMu.Lock()
	defer uploadMu.Unlock()
	if st := uploadStats[nodeID]; st != nil {
		return st.Total
	}
	return 0
}

// totals 全局累计收发字节（供指标采样）。
func (r *swarmRegistry) totals() (up, down uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sf := range r.files {
		for _, p := range sf.Peers {
			up += p.Uploaded
			down += p.Downloaded
		}
	}
	return up, down
}

// listAll 返回全部 swarm 的快照（manifest + 群组 + peers），按 FileKey 排序。
func (r *swarmRegistry) listAll() []swarmFile {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]swarmFile, 0, len(r.files))
	now := time.Now()
	for _, sf := range r.files {
		r.sweepExpired(sf, now)
		out = append(out, snapshotFile(sf)) // 深拷贝：调用方无锁遍历不与 announce 竞态
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Manifest.FileKey < out[j].Manifest.FileKey })
	return out
}

func countBits(bitmap []byte) int {
	n := 0
	for _, b := range bitmap {
		for i := 0; i < 8; i++ {
			if b&(1<<uint(i)) != 0 {
				n++
			}
		}
	}
	return n
}

// ---------- HTTP handlers（挂载到 Web 管理台 mux） ----------

// swarmAuth 校验群组 HMAC；通过后把命中的群组密钥传给 next（作为群组名）。
// 服务器未配置群组密钥（SwarmGroupKeys 为空）时为开放模式：tracker 不做限制，
// 群组鉴权完全由客户端之间完成（块服务的 GroupKey HMAC）。
func (s *Server) swarmAuth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 请求体统一上限：开放模式下这些端点无鉴权，无限制可被用于内存消耗
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		sig := r.Header.Get("X-Group-HMAC")
		if len(s.conf().SwarmGroupKeys) == 0 {
			next(w, r, "")
			return
		}
		if sig == "" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		// 读取 body 用于 HMAC 校验
		body := readRequestBody(r)
		matched := ""
		for _, key := range s.conf().SwarmGroupKeys {
			if verifyGroupHMAC(key, body, sig) {
				matched = key
				break
			}
		}
		if matched == "" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next(w, r, matched)
	}
}

func (s *Server) mountSwarmEndpoints(mux *http.ServeMux) {
	mux.HandleFunc("/swarm/register", s.swarmAuth(s.swarmRegister))
	mux.HandleFunc("/swarm/announce", s.swarmAuth(s.swarmAnnounce))
	mux.HandleFunc("/swarm/presence", s.swarmAuth(s.swarmPresence))
	mux.HandleFunc("/swarm/peers", s.swarmAuth(s.swarmPeers))
	mux.HandleFunc("/swarm/manifest", s.swarmAuth(s.swarmManifest))
	mux.HandleFunc("/swarm/credit", s.swarmAuth(s.swarmCredit))
}

func (s *Server) swarmRegister(w http.ResponseWriter, r *http.Request, group string) {
	var m swarmManifestJSON
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	// 开放模式（服务器未配置群组白名单）：群组名由客户端在清单中申报，仅作展示
	// 元数据，实际访问控制由客户端间完成；白名单模式以 HMAC 命中的密钥为准
	if group == "" && m.Group != "" {
		group = m.Group
	}
	if errMsg := s.swarmRegistry.registerManifestErr(m, group); errMsg != "" {
		http.Error(w, `{"error":"`+errMsg+`"}`, http.StatusTooManyRequests)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) swarmAnnounce(w http.ResponseWriter, r *http.Request, group string) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		FileKey    string `json:"file_key"`
		NodeID     uint32 `json:"node_id"`
		Bitmap     []byte `json:"bitmap"`
		Uploaded   uint64 `json:"uploaded"`
		Downloaded uint64 `json:"downloaded"`
		P2PChunks  int    `json:"p2p_chunks"`
		HTTPChunks int    `json:"http_chunks"`
	}
	if err := decodeStrictJSON(r, &req); err != nil || req.NodeID == 0 || req.P2PChunks < 0 || req.HTTPChunks < 0 || req.P2PChunks > maxManifestHashes || req.HTTPChunks > maxManifestHashes {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	req.FileKey = strings.ToLower(strings.TrimSpace(req.FileKey))
	if !validFileKey(req.FileKey) {
		http.Error(w, `{"error":"bad file key"}`, http.StatusBadRequest)
		return
	}
	host := requestHost(r)
	s.mu.Lock()
	d := s.devices[req.NodeID]
	registered := d != nil && !d.banned
	s.mu.Unlock()
	if !registered {
		http.Error(w, `{"error":"unknown node"}`, http.StatusForbidden)
		return
	}
	m, ok := s.swarmRegistry.getManifest(req.FileKey)
	if !ok {
		http.Error(w, `{"error":"file not found"}`, http.StatusNotFound)
		return
	}
	if group != "" && m.Group != group {
		http.Error(w, `{"error":"file group mismatch"}`, http.StatusForbidden)
		return
	}
	if !validBitmap(req.Bitmap, len(m.ChunkHashes)) {
		http.Error(w, `{"error":"invalid bitmap"}`, http.StatusBadRequest)
		return
	}
	s.swarmRegistry.announce(req.FileKey, req.NodeID, host, req.Bitmap, req.Uploaded, req.Downloaded, req.P2PChunks, req.HTTPChunks)
	if s.lifetime != nil {
		s.lifetime.recordSwarmAnnouncement(req.FileKey, req.NodeID, req.Uploaded, req.Downloaded, req.P2PChunks, req.HTTPChunks)
	}
	noteDeviceIP(req.NodeID, host)
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) swarmCredit(w http.ResponseWriter, r *http.Request, group string) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		FileKey    string `json:"file_key"`
		Group      string `json:"group"`
		Downloader uint32 `json:"downloader_id"`
		Seeder     uint32 `json:"seeder_id"`
		Bytes      uint64 `json:"credit_bytes"`
		RequestID  string `json:"request_id"`
		Timestamp  int64  `json:"ts"`
		DeviceSig  string `json:"device_sig"`
	}
	if err := decodeStrictJSON(r, &req); err != nil || !validFileKey(req.FileKey) || req.Downloader == 0 || req.Seeder == 0 || req.Downloader == req.Seeder || req.Bytes == 0 || req.Bytes > maxCreditBytes || req.RequestID == "" || len(req.RequestID) > 128 {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	if req.Group == "" {
		req.Group = group
	}
	if group != "" && req.Group != group {
		http.Error(w, `{"error":"group mismatch"}`, http.StatusForbidden)
		return
	}
	if req.Timestamp <= 0 || time.Since(time.Unix(req.Timestamp, 0)) > creditTimeWindow || time.Until(time.Unix(req.Timestamp, 0)) > creditTimeWindow {
		http.Error(w, `{"error":"stale request"}`, http.StatusUnauthorized)
		return
	}
	var pub []byte
	s.mu.Lock()
	dl := s.devices[req.Downloader]
	if dl != nil && !dl.banned {
		pub = hexDec(dl.rec.Pub)
	}
	s.mu.Unlock()
	if len(pub) != 32 || !validHexSig(req.DeviceSig) || !secure.VerifyCreditSig(pub, req.FileKey, req.Group, req.Downloader, req.Seeder, req.Bytes, req.Timestamp, req.RequestID, decodeHex(req.DeviceSig)) {
		http.Error(w, `{"error":"invalid device signature"}`, http.StatusUnauthorized)
		return
	}
	s.swarmRegistry.mu.Lock()
	sf, ok := s.swarmRegistry.files[req.FileKey]
	if !ok {
		s.swarmRegistry.mu.Unlock()
		http.Error(w, `{"error":"file not found"}`, http.StatusNotFound)
		return
	}
	if sf.Group != req.Group {
		s.swarmRegistry.mu.Unlock()
		http.Error(w, `{"error":"file group mismatch"}`, http.StatusForbidden)
		return
	}
	s.swarmRegistry.sweepExpired(sf, time.Now())
	peer := sf.Peers[req.Seeder]
	if peer == nil || peer.ChunkCount <= 0 || time.Since(peer.LastSeen) > peerExpiry {
		s.swarmRegistry.mu.Unlock()
		http.Error(w, `{"error":"seeder not authorized"}`, http.StatusForbidden)
		return
	}
	key := fmt.Sprintf("%s|%d|%d|%s", req.FileKey, req.Downloader, req.Seeder, req.RequestID)
	now := time.Now()
	if rec, ok := s.swarmRegistry.creditSeen[key]; ok && now.Sub(rec.at) <= creditTimeWindow {
		if rec.ready != nil {
			ready := rec.ready
			s.swarmRegistry.mu.Unlock()
			select {
			case <-ready:
			case <-time.After(2 * time.Second):
				writeJSON(w, map[string]any{"ok": false, "accepted": false, "processing": true, "duplicate": true})
				return
			}
			s.swarmRegistry.mu.Lock()
			rec = s.swarmRegistry.creditSeen[key]
			s.swarmRegistry.mu.Unlock()
			writeJSON(w, map[string]any{"ok": rec.accepted, "accepted": rec.accepted, "duplicate": true})
			return
		}
		s.swarmRegistry.mu.Unlock()
		writeJSON(w, map[string]any{"ok": rec.accepted, "accepted": rec.accepted, "duplicate": true})
		return
	}
	// 过期清理分摊：热路径最多清 64 条，全量扫描由 gcLoop 周期执行
	s.swarmRegistry.sweepCreditSeenLocked(now, 64)
	if len(s.swarmRegistry.creditSeen) >= maxCreditSeen {
		s.swarmRegistry.mu.Unlock()
		http.Error(w, `{"error":"credit request capacity reached"}`, http.StatusTooManyRequests)
		return
	}
	ready := make(chan struct{})
	// 先记录处理中状态，避免相同 request_id 并发重复记账。
	s.swarmRegistry.creditSeen[key] = creditRecord{at: now, ready: ready}
	s.swarmRegistry.mu.Unlock()

	accepted := s.swarmRegistry.creditUploadTo(req.Seeder, requestHost(r), req.Bytes, s.conf().EffectiveResetDays(), s.conf().CreditSameIP)
	if accepted && s.lifetime != nil {
		s.lifetime.recordSwarmCredit(req.Bytes)
	}
	s.swarmRegistry.mu.Lock()
	if accepted {
		// groupCredit 条目上限：开放模式下 req.Group 取请求体任意值，
		// 每个新 group 名都会创建永不过期的记录——不设上限可被撑爆内存
		//（其余 registry 表均有上限，此处补齐）。超限拒绝记账。
		if _, known := s.swarmRegistry.groupCredit[req.Group]; !known &&
			len(s.swarmRegistry.groupCredit) >= maxGroupCredit {
			s.swarmRegistry.mu.Unlock()
			close(ready)
			http.Error(w, `{"error":"group credit capacity reached"}`, http.StatusTooManyRequests)
			return
		}
		stats := s.swarmRegistry.groupCredit[req.Group]
		if stats.uploadedBySeeder == nil {
			stats.uploadedBySeeder = make(map[uint32]uint64)
		}
		if ^uint64(0)-stats.downloaded >= req.Bytes {
			stats.downloaded += req.Bytes
		}
		if ^uint64(0)-stats.uploadedBySeeder[req.Seeder] >= req.Bytes {
			stats.uploadedBySeeder[req.Seeder] += req.Bytes
		}
		s.swarmRegistry.groupCredit[req.Group] = stats
	}
	s.swarmRegistry.creditSeen[key] = creditRecord{at: now, accepted: accepted}
	close(ready)
	s.swarmRegistry.mu.Unlock()
	writeJSON(w, map[string]any{"ok": accepted, "accepted": accepted})
}

// maxGroupCredit groupCredit 记录条目上限（与其他 registry 表的 5 万量级对齐）。
const maxGroupCredit = 50000

func validFileKey(v string) bool {
	if len(v) != 64 {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil
}

func validHexSig(v string) bool { return len(v) == 128 }
func decodeHex(v string) []byte { b, _ := hex.DecodeString(v); return b }
func requestHost(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	return normalizeIP(host)
}
func decodeStrictJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("trailing json")
		}
		return err
	}
	return nil
}

// swarmPresence 节点群组归属申报：设置群组密钥后立即上报，管理台设备表
// “群组”列即时可见（无需等首次共享/下载）。
// 白名单模式：组名取 HMAC 命中的密钥（swarmAuth 传入，请求体 group 不予采信）；
// 开放模式：组名取请求体 group（群组鉴权由客户端之间完成，与开放模式 announce 一致）。
func (s *Server) swarmPresence(w http.ResponseWriter, r *http.Request, group string) {
	var req struct {
		NodeID uint32 `json:"node_id"`
		Group  string `json:"group"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.NodeID == 0 {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	if group == "" {
		group = strings.TrimSpace(req.Group)
	}
	if group == "" {
		http.Error(w, `{"error":"group required"}`, http.StatusBadRequest)
		return
	}
	if len(group) > maxGroupNameLen {
		http.Error(w, `{"error":"group name too long"}`, http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	d := s.devices[req.NodeID]
	registered := d != nil && !d.banned
	s.mu.Unlock()
	if !registered {
		http.Error(w, `{"error":"unknown node"}`, http.StatusForbidden)
		return
	}
	s.swarmRegistry.setPresence(req.NodeID, group)
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) swarmPeers(w http.ResponseWriter, r *http.Request, group string) {
	fileKey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("file_key")))
	if fileKey == "" || !validFileKey(fileKey) {
		http.Error(w, `{"error":"bad file key"}`, http.StatusBadRequest)
		return
	}
	if group != "" {
		m, ok := s.swarmRegistry.getManifest(fileKey)
		if !ok || m.Group != group {
			http.Error(w, `{"error":"file group mismatch"}`, http.StatusForbidden)
			return
		}
	}
	sf, ok := s.swarmRegistry.getPeers(fileKey)
	if !ok {
		writeJSON(w, map[string]any{"peers": []any{}})
		return
	}
	peers := make([]swarmPeerEntry, 0, len(sf.Peers))
	for _, p := range sf.Peers {
		peers = append(peers, *p)
	}
	writeJSON(w, map[string]any{"peers": peers, "manifest": sf.Manifest})
}

func (s *Server) swarmManifest(w http.ResponseWriter, r *http.Request, group string) {
	fileKey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("file_key")))
	if fileKey == "" || !validFileKey(fileKey) {
		http.Error(w, `{"error":"bad file key"}`, http.StatusBadRequest)
		return
	}
	m, ok := s.swarmRegistry.getManifest(fileKey)
	if !ok {
		http.Error(w, `{"error":"not found"}`, 404)
		return
	}
	if group != "" && m.Group != group {
		http.Error(w, `{"error":"file group mismatch"}`, http.StatusForbidden)
		return
	}
	writeJSON(w, m)
}

// readRequestBody 读取 body 供 HMAC 校验（需在 decode 前调用）；上限 1MB。
func readRequestBody(r *http.Request) []byte {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil
	}
	// 回填 body 供后续 decode 完整读取
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	return body
}

// verifyGroupHMAC 校验群组 HMAC（复用 swarm 包逻辑）。
func verifyGroupHMAC(key string, body []byte, sig string) bool {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	return strings.EqualFold(expected, sig)
}
