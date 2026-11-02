package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"

	"p2p/pkg/endpoint"
	"p2p/pkg/natdisco"
	"p2p/pkg/secure"
	"p2p/pkg/session"
	"p2p/pkg/swarm"
	"p2p/pkg/tcpunch"
)

// ConnectSwarm 连接到 swarm peer 并返回会话（GroupKey 认证）。
func (n *Node) ConnectSwarm(peerID uint32, groupKey string) (*session.Session, error) {
	started := time.Now()
	var once sync.Once
	udpAttempt, udpSuccess, udpTimeout := !n.cfg.DisableUDPPunch, false, false
	tcpAttempt, tcpSuccess, tcpTimedOut := false, false, false
	sessionSuccess, transport := false, ""
	var challenge []byte
	defer func() {
		once.Do(func() {
			n.reportConnect(challenge, peerID, true, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimedOut, sessionSuccess, transport, started)
		})
	}()
	online, _, challenge, err := n.sigc.ConnectChallenge(peerID)
	if err != nil {
		return nil, fmt.Errorf("swarm connect %d: %w", peerID, err)
	}
	if !online {
		return nil, fmt.Errorf("设备 %d 不在线", peerID)
	}
	nonce := secure.RandomBytes(16)
	// swarm 模式：proof = hex(HMAC(GroupKey, challenge || LE32(peerID) || nonce))
	// 服务器白名单非空时按此校验；开放模式下忽略
	mac := hmac.New(sha256.New, []byte(groupKey))
	mac.Write(challenge)
	var b4 [4]byte
	binary.LittleEndian.PutUint32(b4[:], peerID)
	mac.Write(b4[:])
	mac.Write(nonce)
	proof := mac.Sum(nil) // 32 字节原始 HMAC（wire 布局固定 32B）
	devNAT, cands, err := n.sigc.SwarmConnectReq(peerID, proof, nonce, challenge)
	if err != nil {
		return nil, fmt.Errorf("swarm connect %d: %w", peerID, err)
	}
	udpCands, tcpCands := splitCands(cands)

	// UDP 打洞
	var addr net.Addr
	var rep *natdisco.Report
	if !n.cfg.DisableUDPPunch {
		punchKey := secure.PunchKeyForChallenge(groupKey, challenge)
		puncher := natdisco.Start(n.ep, punchKey, udpCands, n.natType, devNAT, n.cfg.PunchTimeout)
		if !n.addPuncher(puncher) {
			puncher.Stop()
			return nil, fmt.Errorf("p2p: node closed")
		}
		defer n.removePuncher(puncher)
		addr, rep = puncher.Wait()
		puncher.Stop()
		udpSuccess = addr != nil && rep != nil && rep.Success
		udpTimeout = addr == nil
	}
	if addr == nil && rep != nil {
		n.logf("UDP 打洞失败（对端 %d）: %s", peerID, rep.String())
	}
	if addr != nil {
		sess, err := session.InitiateWithChallenge(n.hub, n.ep, addr, groupKey, challenge, n.sessParamsForGroup(groupKey))
		if err != nil {
			return nil, err
		}
		n.trackSession(sess, peerID)
		sessionSuccess = true
		transport = "udp"
		return sess, nil
	}

	// TCP 回退
	tcpTimeout := n.cfg.TCPPunchTimeout
	if tcpTimeout <= 0 {
		tcpTimeout = 10 * time.Second
	}
	conn, tcpRep := tcpunch.Dial(tcpCands, tcpTimeout, n.closed, n.logf)
	tcpAttempt = true
	if tcpRep != nil {
		tcpSuccess = tcpRep.Success
		tcpTimedOut = !tcpRep.Success
	}
	if conn == nil {
		return nil, fmt.Errorf("swarm connect %d: UDP+TCP 均失败", peerID)
	}
	sep := endpoint.NewStreamEndpoint(conn)
	sep.SetHSHandler(func(typ byte, body []byte, addr net.Addr) {
		n.hub.DispatchT(sep, typ, body, addr)
	})
	sess, err := session.InitiateWithChallenge(n.hub, sep, conn.RemoteAddr(), groupKey, challenge, n.sessParamsForGroup(groupKey))
	if err != nil {
		_ = sep.Close()
		return nil, err
	}
	go func() { <-sess.Done(); _ = sep.Close() }()
	n.trackSession(sess, peerID)
	sessionSuccess = true
	transport = "tcp"
	return sess, nil
}

// swarmPeerManager 管理 swarm 连接；坏 peer 拉黑状态在 Node 上跨任务共享。
type swarmPeerManager struct {
	mu        sync.Mutex
	node      *Node
	groupKey  string
	sessions  map[uint32]*session.Session // nodeID → session
	dialLocks map[uint32]*sync.Mutex      // per-peer 拨号互斥（并发 EnsureSession 单飞）

	tracker           *swarm.TrackerClient // 非空时向 tracker 公告本端服务上传量
	fileKey           string               // 当前下载任务的文件标识
	nodeID            uint32
	creditMu          sync.Mutex // 下载贡献上报节流
	creditPending     map[uint32]uint64
	creditSeq         uint64
	creditPrefix      string
	creditOutstanding map[string]creditBatch
}

// swarmBadEntry 一个 peer 的坏块记录（Node 级，跨下载任务共享）。
type swarmBadEntry struct {
	fails   int       // 累计坏块次数（成功供块即清零）
	lastBad time.Time // 最近一次坏块时间（TTL 解禁的基准）
}

const (
	maxBlacklistFails = 3                // 坏块满 3 次即拒绝再连
	swarmBlacklistTTL = 10 * time.Minute // 无新坏块 10 分钟自动解禁（对端可能已修复/重启）
)

type creditBatch struct {
	seederID  uint32
	bytes     uint64
	requestID string
}

func newSwarmPeerManager(n *Node, groupKey string) *swarmPeerManager {
	return &swarmPeerManager{
		node:              n,
		groupKey:          groupKey,
		sessions:          make(map[uint32]*session.Session),
		dialLocks:         make(map[uint32]*sync.Mutex),
		creditPending:     make(map[uint32]uint64),
		creditPrefix:      fmt.Sprintf("%d-%d", n.id.Load(), time.Now().UnixNano()),
		creditOutstanding: make(map[string]creditBatch),
	}
}

// peerDialLock 取得指定 peer 的拨号互斥（并发 EnsureSession 单飞：后来者等待并复用结果）。
func (m *swarmPeerManager) peerDialLock(nodeID uint32) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dialLocks[nodeID] == nil {
		m.dialLocks[nodeID] = &sync.Mutex{}
	}
	return m.dialLocks[nodeID]
}

// IsBlacklisted 检查 peer 是否被拉黑（Node 级共享：上一个任务拉黑的坏 peer
// 在本任务中同样被拒绝，直至 TTL 过期或其成功供块）。
func (m *swarmPeerManager) IsBlacklisted(nodeID uint32) bool {
	return m.node.swarmPeerBlacklisted(nodeID)
}

// Blacklist 记录一次坏块（仅供坏块回调使用：哈希不符=对端确实提供了坏数据）。
func (m *swarmPeerManager) Blacklist(nodeID uint32) {
	m.node.swarmReportBadPeer(nodeID)
}

// MarkGood 成功供块后重置坏块计数（瞬时错误不累积，弱网/暂时离线不误杀）。
func (m *swarmPeerManager) MarkGood(nodeID uint32) {
	m.node.swarmReportGoodPeer(nodeID)
}

// EnsureSession 确保与指定 peer 的 swarm 会话已建立（并发调用单飞）。
func (m *swarmPeerManager) EnsureSession(peerID uint32) (*session.Session, error) {
	if m.IsBlacklisted(peerID) {
		return nil, fmt.Errorf("peer %d blacklisted", peerID)
	}
	pl := m.peerDialLock(peerID)
	pl.Lock()
	defer pl.Unlock()

	// 拿到拨号锁后重查缓存（可能已被并发调用建立）
	m.mu.Lock()
	if s, ok := m.sessions[peerID]; ok && s != nil {
		select {
		case <-s.Done():
			delete(m.sessions, peerID)
		default:
			m.mu.Unlock()
			return s, nil
		}
	}
	m.mu.Unlock()

	sess, err := m.node.ConnectSwarm(peerID, m.groupKey)
	if err != nil {
		// 拨号失败多为瞬时状况（对端离线/打洞超时），不拉黑：
		// 此前任何失败都计入拉黑且成功不重置，3 次即永久拒绝
		return nil, err
	}
	m.mu.Lock()
	m.sessions[peerID] = sess
	m.mu.Unlock()

	// 注册块供应器
	sess.SetSwarmProvider(func(fileKey string, chunkIndex int, group string) ([]byte, error) {
		return m.node.serveSwarmChunkAuth(fileKey, chunkIndex, group)
	})

	// 会话关闭时清理映射（仅当映射仍指向本会话，防止迟到的关闭事件误删新会话）
	sess.OnClosed(func(err error) {
		m.mu.Lock()
		if m.sessions[peerID] == sess {
			delete(m.sessions, peerID)
		}
		m.mu.Unlock()
	})

	return sess, nil
}

func (m *swarmPeerManager) addCredit(seederID uint32, bytes uint64) (creditBatch, bool) {
	if bytes == 0 {
		return creditBatch{}, false
	}
	m.creditMu.Lock()
	defer m.creditMu.Unlock()
	if ^uint64(0)-m.creditPending[seederID] < bytes {
		m.creditPending[seederID] = ^uint64(0)
	} else {
		m.creditPending[seederID] += bytes
	}
	if m.creditPending[seederID] < 64*1024 {
		return creditBatch{}, false
	}
	m.creditSeq++
	batch := creditBatch{seederID: seederID, bytes: m.creditPending[seederID], requestID: fmt.Sprintf("%s-%d-%d", m.creditPrefix, seederID, m.creditSeq)}
	m.creditPending[seederID] = 0
	m.creditOutstanding[batch.requestID] = batch
	return batch, true
}

func (m *swarmPeerManager) ackCredit(requestID string) {
	m.creditMu.Lock()
	delete(m.creditOutstanding, requestID)
	m.creditMu.Unlock()
}

func (m *swarmPeerManager) takeCredits() []creditBatch {
	m.creditMu.Lock()
	defer m.creditMu.Unlock()
	out := make([]creditBatch, 0, len(m.creditOutstanding)+len(m.creditPending))
	for _, b := range m.creditOutstanding {
		out = append(out, b)
	}
	for id, bytes := range m.creditPending {
		if bytes > 0 {
			m.creditSeq++
			requestID := fmt.Sprintf("%s-%d-%d", m.creditPrefix, id, m.creditSeq)
			batch := creditBatch{seederID: id, bytes: bytes, requestID: requestID}
			out = append(out, batch)
			m.creditOutstanding[requestID] = batch
		}
	}
	m.creditPending = make(map[uint32]uint64)
	return out
}

// CloseAll 关闭全部 swarm 会话。
func (m *swarmPeerManager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		s.Close()
	}
	m.sessions = make(map[uint32]*session.Session)
}

// SetSwarmGroupKeys 设置 swarm 群组密钥（整表替换，自动去重）。
// 设置后立即向 tracker 申报群组归属，管理台设备表“群组”列即时可见。
func (n *Node) SetSwarmGroupKeys(keys []string) {
	n.swarmMu.Lock()
	n.swarmKeys = nil
	for _, k := range keys {
		if k == "" {
			continue
		}
		dup := false
		for _, x := range n.swarmKeys {
			if x == k {
				dup = true
				break
			}
		}
		if !dup {
			n.swarmKeys = append(n.swarmKeys, k)
		}
	}
	n.swarmMu.Unlock()
	for _, k := range keys {
		n.announcePresence(k)
	}
}

// swarmReportBadPeer 记录一个节点的坏块事件（哈希校验不符）。
// 状态挂在 Node 上跨下载任务共享：恶意/损坏的做种方在后续任务中继续被回避，
// 直至 10 分钟无新坏块自动解禁（对端可能已重启或修复）。
func (n *Node) swarmReportBadPeer(id uint32) {
	n.swarmBadMu.Lock()
	e := n.swarmBad[id]
	e.fails++
	e.lastBad = time.Now()
	n.swarmBad[id] = e
	n.swarmBadMu.Unlock()
}

// swarmPeerBlacklisted 检查节点是否处于拉黑状态（满 maxBlacklistFails 次
// 且未过期）。
func (n *Node) swarmPeerBlacklisted(id uint32) bool {
	n.swarmBadMu.Lock()
	defer n.swarmBadMu.Unlock()
	e, ok := n.swarmBad[id]
	return ok && e.fails >= maxBlacklistFails && time.Since(e.lastBad) < swarmBlacklistTTL
}

// swarmReportGoodPeer 成功供块后清除该节点的坏块记录。
func (n *Node) swarmReportGoodPeer(id uint32) {
	n.swarmBadMu.Lock()
	delete(n.swarmBad, id)
	n.swarmBadMu.Unlock()
}
