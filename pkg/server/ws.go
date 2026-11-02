package server

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// WebSocket 实时通道。
//
// 设计要点：
//
//  1. **不得替代轮询**。WS 只是加速通道：反代/防火墙/浏览器策略都可能
//     阻断升级，前端必须在连不上时回退到 HTTP 轮询。因此本文件不改变
//     任何既有 HTTP 端点的语义。
//
//  2. **票据鉴权**。浏览器 WebSocket API 无法设置自定义请求头，把长期
//     token 放进 URL query 会进日志/Referer/历史记录。折中方案：
//     POST /api/ws-ticket 用正常凭据换取**一次性、60 秒有效**的票据，
//     握手时只用票据。票据用后即焚，泄漏窗口极小。
//
//  3. **慢客户端不能拖累采样**。推送是"广播给所有连接"，若某个连接
//     读得慢导致写阻塞，会连累整个推送循环。因此每连接有独立写队列，
//     满了就**直接断开该连接**（而不是阻塞或无限缓冲）。

const (
	// wsTicketTTL 票据有效期：足够完成一次握手，又不至于长期可重放。
	wsTicketTTL = 60 * time.Second
	// wsWriteQueue 每连接待发帧上限。满即断开：管理台是"最新状态更
	// 重要"的场景，积压旧快照没有价值。
	wsWriteQueue = 8
	// wsPingInterval 心跳间隔。必须小于任何中间设备的空闲超时
	// （nginx 默认 60s，云 LB 常见 60s/350s）。
	wsPingInterval = 25 * time.Second
	// wsWriteWait 单帧写超时：卡住的连接不能无限占用写协程。
	wsWriteWait = 10 * time.Second
	// wsPongWait 等待对端 pong 的上限。取 ping 间隔的 3 倍，
	// 允许偶发丢包而不误杀。
	wsPongWait = 3 * wsPingInterval
	// wsMaxConns 全局连接上限（每个通道独立计数）。
	wsMaxConns = 200
	// wsMaxConnsPerIP 单 IP 上限：防止一个脚本占满全部配额。
	wsMaxConnsPerIP = 10
)

// wsTicket 一次性握手票据。
type wsTicket struct {
	scope   string // "admin" 或 "group:<name>"
	channel string // "admin" 或 "group"
	created time.Time
}

// wsTicketStore 票据存储（内存，用后即焚）。
type wsTicketStore struct {
	mu     sync.Mutex
	ticket map[string]wsTicket
}

func newWSTicketStore() *wsTicketStore {
	return &wsTicketStore{ticket: make(map[string]wsTicket)}
}

func (t *wsTicketStore) issue(scope, channel string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	tk := base64.RawURLEncoding.EncodeToString(raw)
	t.mu.Lock()
	defer t.mu.Unlock()
	// 顺带清理过期票据，避免 map 无限增长
	now := time.Now()
	for k, v := range t.ticket {
		if now.Sub(v.created) > wsTicketTTL {
			delete(t.ticket, k)
		}
	}
	t.ticket[tk] = wsTicket{scope: scope, channel: channel, created: now}
	return tk, nil
}

// consume 取出并删除票据（一次性）。过期/不存在返回 false。
func (t *wsTicketStore) consume(tk, channel string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.ticket[tk]
	if !ok {
		return "", false
	}
	delete(t.ticket, tk) // 无论后续校验是否通过都不再可用
	if v.channel != channel || time.Since(v.created) > wsTicketTTL {
		return "", false
	}
	return v.scope, true
}

// wsHub 管理一组连接并广播。
type wsHub struct {
	mu    sync.Mutex
	conns map[*wsConn]struct{}
	perIP map[string]int
}

func newWSHub() *wsHub {
	return &wsHub{conns: make(map[*wsConn]struct{}), perIP: make(map[string]int)}
}

func (h *wsHub) add(c *wsConn, ip string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.conns) >= wsMaxConns {
		return false
	}
	if h.perIP[ip] >= wsMaxConnsPerIP {
		return false
	}
	h.conns[c] = struct{}{}
	h.perIP[ip]++
	return true
}

func (h *wsHub) remove(c *wsConn, ip string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.conns[c]; !ok {
		return
	}
	delete(h.conns, c)
	if h.perIP[ip] > 0 {
		h.perIP[ip]--
		if h.perIP[ip] == 0 {
			delete(h.perIP, ip)
		}
	}
}

// broadcast 向全部连接投递一帧（非阻塞）。返回丢弃的连接数。
func (h *wsHub) broadcast(msg []byte) int {
	h.mu.Lock()
	targets := make([]*wsConn, 0, len(h.conns))
	for c := range h.conns {
		targets = append(targets, c)
	}
	h.mu.Unlock()

	dropped := 0
	for _, c := range targets {
		if !c.enqueue(msg) {
			dropped++
		}
	}
	return dropped
}

func (h *wsHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
}

// wsConn 单个连接：独立写协程 + 有界队列。
type wsConn struct {
	ws      *websocket.Conn
	queue   chan []byte
	done    chan struct{}
	once    sync.Once
	scope   string
	channel string
}

func newWSConn(ws *websocket.Conn, scope, channel string) *wsConn {
	return &wsConn{
		ws: ws, queue: make(chan []byte, wsWriteQueue),
		done: make(chan struct{}), scope: scope, channel: channel,
	}
}

// enqueue 非阻塞投递。队列满返回 false（调用方据此断开该连接）。
func (c *wsConn) enqueue(msg []byte) bool {
	select {
	case <-c.done:
		return true // 已关闭：不是"慢客户端"，不计入丢弃
	default:
	}
	select {
	case c.queue <- msg:
		return true
	default:
		return false
	}
}

func (c *wsConn) close() {
	c.once.Do(func() { close(c.done) })
}

// writeLoop 独立写协程：负责写数据帧与心跳。
func (c *wsConn) writeLoop(hub *wsHub, ip string) {
	ticker := time.NewTicker(wsPingInterval)
	defer func() {
		ticker.Stop()
		c.close()
		hub.remove(c, ip)
		_ = c.ws.Close()
	}()

	for {
		select {
		case <-c.done:
			return
		case msg := <-c.queue:
			_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// readLoop 读协程：只用于维持连接与处理 pong。
// 收到任何消息都丢弃——本通道是单向推送，不接受客户端指令。
func (c *wsConn) readLoop(hub *wsHub, ip string) {
	defer func() {
		c.close()
		hub.remove(c, ip)
		_ = c.ws.Close()
	}()
	_ = c.ws.SetReadDeadline(time.Now().Add(wsPongWait))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(wsPongWait))
	})
	for {
		if _, _, err := c.ws.ReadMessage(); err != nil {
			return
		}
	}
}

// ---------- HTTP 端点 ----------

// mountWSEndpoints 注册票据签发与两个通道端点。
func (s *Server) mountWSEndpoints(mux *http.ServeMux) {
	// 票据端点需要有效凭据，但签发本身是纯内存操作：不设限流时，
	// 一个持有合法 token 的脚本可以无限签发把票据 map 撑大。
	// 复用 publicLimit（按 IP 令牌桶），额度远高于正常使用频率
	// （正常客户端只在建连/重连时各签一张）。
	mux.HandleFunc("/api/ws-ticket", s.publicLimit(s.apiWSTicket))
	mux.HandleFunc("/ws/admin", s.wsHandler("admin", ScopeSystem))
	mux.HandleFunc("/ws/group", s.wsHandler("group", ""))
}

// wsTickets 惰性初始化票据存储（与 Server 同生命周期）。
func (s *Server) wsTickets() *wsTicketStore {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if s.wsTicketStore == nil {
		s.wsTicketStore = newWSTicketStore()
	}
	return s.wsTicketStore
}

func (s *Server) wsAdminHub() *wsHub {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if s.wsAdminHubInst == nil {
		s.wsAdminHubInst = newWSHub()
	}
	return s.wsAdminHubInst
}

func (s *Server) wsGroupHub() *wsHub {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if s.wsGroupHubInst == nil {
		s.wsGroupHubInst = newWSHub()
	}
	return s.wsGroupHubInst
}

// apiWSTicket 用现有凭据换取一次性 WebSocket 票据。
//
// 复用两套鉴权：系统 token → admin 通道；群组 token → group 通道。
// 票据的作用域**继承**自凭据，不放大权限。
func (s *Server) apiWSTicket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	token := r.Header.Get("X-Auth-Token")
	if token == "" {
		token = r.Header.Get("X-Group-Token")
	}
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	sess, err := s.sessions().Lookup(token)
	if err != nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}

	channel := "admin"
	if name, isGroup := scopeIsGroup(sess.Scope); isGroup {
		channel = "group"
		_ = name
	}
	tk, err := s.wsTickets().issue(sess.Scope, channel)
	if err != nil {
		http.Error(w, `{"error":"票据签发失败"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"ticket":     tk,
		"channel":    channel,
		"expires_in": int(wsTicketTTL.Seconds()),
	})
}

// upgrader WebSocket 升级器。
//
// CheckOrigin：显式校验来源。跨站 WebSocket 劫持是真实攻击面
// （浏览器不实施同源策略，攻击者页面可直接连内网管理台），因此
// 这里要求 Origin 的主机与请求 Host 一致；无 Origin 的非浏览器
// 客户端（CLI/脚本）放行——它们无法被 CSRF 利用。
var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 4096,
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		// Origin 形如 scheme://host[:port]，只比较 host 部分
		i := strings.Index(origin, "://")
		if i < 0 {
			return false
		}
		return strings.EqualFold(origin[i+3:], r.Host)
	},
}

// wsHandler 建立连接并登记到对应频道。
//
// requiredScope 为空表示"任意群组作用域"，并在连接里记录群组名以便过滤推送。
func (s *Server) wsHandler(channel, requiredScope string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tk := r.URL.Query().Get("ticket")
		if tk == "" {
			http.Error(w, `{"error":"ticket required"}`, http.StatusUnauthorized)
			return
		}
		scope, ok := s.wsTickets().consume(tk, channel)
		if !ok {
			http.Error(w, `{"error":"票据无效或已过期"}`, http.StatusUnauthorized)
			return
		}
		if requiredScope != "" && scope != requiredScope {
			http.Error(w, `{"error":"scope mismatch"}`, http.StatusForbidden)
			return
		}
		if channel == "group" {
			if _, isGroup := scopeIsGroup(scope); !isGroup {
				http.Error(w, `{"error":"need group credential"}`, http.StatusForbidden)
				return
			}
		}

		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return // Upgrade 已写入错误响应
		}
		hub := s.wsAdminHub()
		if channel == "group" {
			hub = s.wsGroupHub()
		}
		ip := s.clientIP(r)
		c := newWSConn(ws, scope, channel)
		if !hub.add(c, ip) {
			_ = ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			_ = ws.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "连接数已达上限"))
			_ = ws.Close()
			return
		}
		go c.writeLoop(hub, ip)
		// 首帧立即推送当前快照，避免前端等到下一个采样周期才有数据
		if msg := s.wsSnapshot(channel, scope); msg != nil {
			c.enqueue(msg)
		}
		go c.readLoop(hub, ip) // 阻塞至连接结束
	}
}

// wsSnapshot 生成一次推送快照（JSON）。
//
// 复用现有 HTTP 端点的数据来源，保证 WS 与轮询看到的是同一份事实。
// 群组通道只包含该群组的数据。
func (s *Server) wsSnapshot(channel, scope string) []byte {
	type payload struct {
		Type string `json:"type"`
		Data any    `json:"data"`
	}
	var data any
	if channel == "admin" {
		data = map[string]any{
			"overview": s.snapshotOverview(),
			"devices":  s.snapshotDevicesBrief(),
		}
	} else {
		name, _ := scopeIsGroup(scope)
		nodes := s.groupNodesOf(name)
		st := s.groupFilesOf(name)
		var online int
		for _, n := range nodes {
			if n.Online {
				online++
			}
		}
		var up, down uint64
		if s.swarmRegistry != nil {
			up, down, _ = s.swarmRegistry.groupCreditSnapshot(name)
		}
		// 群组元数据（名称/备注/创建信息/时间）也同样推送。
		//
		// 它们是静态的，每 30s 重发几十字节看似浪费，但这换来了一个很值的不变式：
		// **快照可以完整替代 `/api/group/overview` 的响应**。否则前端得写
		// "部分字段用快照、部分用轮询"的合并逻辑，而那正是漏字段、显示 0 的温床。
		// 库不可用时给零值，字段仍然存在（缺失字段比空字段更难查）。
		var note, createdBy string
		var createdAt int64
		if gs := s.groupStore(); gs != nil {
			if g, err := gs.Get(name); err == nil && g != nil {
				note, createdBy, createdAt = g.AdminNote, g.CreatedBy, g.CreatedAt.Unix()
			}
		}
		// 字段必须与 /api/group/overview **同名同类型**。
		//
		// 早期版本把 `nodes` / `files` 发成列表，而 HTTP 概览里它们是
		// **数量**：前端一旦把快照接到概览卡上，“共享文件 N”会变成一串
		// 对象、计算型字段全变 NaN。列表改到 `node_list` / `file_list`。
		data = map[string]any{
			"group": name, "note": note,
			"created_at": createdAt, "created_by": createdBy,
			// 计数（与 HTTP 概览一致）
			"nodes": len(nodes), "files": len(st.Files), "online": online,
			"files_bytes": st.TotalBytes, "files_chunks": st.TotalChunks,
			"p2p_upload": up, "p2p_download": down,
			"storage": st.TotalBytes, // 与 files_bytes 同义，兼容字段
			// 明细（HTTP 侧对应 /api/group/nodes 与 /api/group/files）
			"node_list": nodes, "file_list": st.Files,
		}
	}
	b, err := json.Marshal(payload{Type: "snapshot", Data: data})
	if err != nil {
		return nil
	}
	return b
}

// snapshotOverview 概览数据（与 /api/overview 同源）。
func (s *Server) snapshotOverview() map[string]any {
	s.mu.Lock()
	total := len(s.devices)
	online := 0
	for _, d := range s.devices {
		if d.addr != nil && time.Since(d.lastSeen) <= offlineAfter {
			online++
		}
	}
	s.mu.Unlock()
	swarmFiles := 0
	if s.swarmRegistry != nil {
		swarmFiles = len(s.swarmRegistry.listAll())
	}
	return map[string]any{
		"total": total, "online": online,
		"swarm_files": swarmFiles,
		"uptime":      int64(time.Since(s.startedAt).Seconds()),
	}
}

// snapshotDevicesBrief 设备简报（id/name/online/groups），
// 不含 KEY 与地址：WS 推送频繁，最小化暴露面。
func (s *Server) snapshotDevicesBrief() []map[string]any {
	groups := map[uint32][]string{}
	if s.swarmRegistry != nil {
		groups = s.swarmRegistry.nodeGroups()
	}
	s.mu.Lock()
	out := make([]map[string]any, 0, len(s.devices))
	for id, d := range s.devices {
		online := d.addr != nil && time.Since(d.lastSeen) <= offlineAfter
		out = append(out, map[string]any{
			"id": id, "name": d.rec.Name, "online": online,
			"banned": d.banned, "groups": groups[id],
			"last_seen": d.lastSeen.Unix(),
		})
	}
	s.mu.Unlock()
	return out
}

// broadcastSnapshots 向两个频道推送最新快照。
// 由既有采样循环周期调用；无连接时立即返回（零开销）。
func (s *Server) broadcastSnapshots() {
	if s.wsAdminHubInst != nil {
		if n := s.wsAdminHub().count(); n > 0 {
			if msg := s.wsSnapshot("admin", ScopeSystem); msg != nil {
				if dropped := s.wsAdminHub().broadcast(msg); dropped > 0 {
					s.logf("WS admin 频道丢弃 %d 个慢连接", dropped)
				}
			}
		}
	}
	if s.wsGroupHubInst != nil {
		h := s.wsGroupHub()
		if h.count() == 0 {
			return
		}
		// 群组频道按作用域分组推送：不同群组的管理员只能看自己的数据
		h.mu.Lock()
		byScope := map[string][]*wsConn{}
		for c := range h.conns {
			byScope[c.scope] = append(byScope[c.scope], c)
		}
		h.mu.Unlock()
		for scope, conns := range byScope {
			msg := s.wsSnapshot("group", scope)
			if msg == nil {
				continue
			}
			for _, c := range conns {
				if !c.enqueue(msg) {
					c.close()
				}
			}
		}
	}
}

// closeWSHubs 关闭全部 WebSocket 连接（服务器停止时调用）。
func (s *Server) closeWSHubs() {
	s.wsMu.Lock()
	hubs := []*wsHub{}
	if s.wsAdminHubInst != nil {
		hubs = append(hubs, s.wsAdminHubInst)
	}
	if s.wsGroupHubInst != nil {
		hubs = append(hubs, s.wsGroupHubInst)
	}
	s.wsMu.Unlock()
	for _, h := range hubs {
		h.mu.Lock()
		conns := make([]*wsConn, 0, len(h.conns))
		for c := range h.conns {
			conns = append(conns, c)
		}
		h.mu.Unlock()
		for _, c := range conns {
			c.close()
			_ = c.ws.Close()
		}
	}
}
