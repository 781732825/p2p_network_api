package server

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

//go:embed web/index.html
//go:embed web/assets
var webFS embed.FS

// startWeb 启动管理台 HTTP 服务。
func (s *Server) startWeb() error {
	mux := http.NewServeMux()
	assetsSub, _ := fs.Sub(webFS, "web/assets")
	mux.Handle("/assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(assetsSub))))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		data, _ := webFS.ReadFile("web/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(data)
	})
	mux.HandleFunc("/api/login", s.apiLogin)
	mux.HandleFunc("/api/overview", s.auth(s.apiOverview))
	mux.HandleFunc("/api/devices", s.auth(s.apiDevices))
	mux.HandleFunc("/api/device/delete", s.auth(postOnly(s.apiDeviceDelete)))
	mux.HandleFunc("/api/device/kick", s.auth(postOnly(s.apiDeviceKick)))
	mux.HandleFunc("/api/device/unban", s.auth(postOnly(s.apiDeviceUnban)))
	mux.HandleFunc("/api/events", s.auth(s.apiEvents))
	mux.HandleFunc("/api/metrics", s.auth(s.apiMetrics))
	mux.HandleFunc("/api/p2p-stats", s.auth(s.apiP2PStats))
	s.mountSwarmEndpoints(mux)
	mux.HandleFunc("/api/swarm/files", s.auth(s.apiSwarmFiles))
	mux.HandleFunc("/api/group", s.publicLimit(s.apiGroup))
	mux.HandleFunc("/api/security", s.publicLimit(s.apiSecurity))
	mux.HandleFunc("/api/swarm/delete", s.auth(postOnly(s.apiSwarmDelete)))
	mux.HandleFunc("/api/swarm/clear", s.auth(postOnly(s.apiSwarmClear)))
	mux.HandleFunc("/api/config", s.auth(s.apiConfig))
	mux.HandleFunc("/api/config/save", s.auth(postOnly(s.apiConfigSave)))
	mux.HandleFunc("/api/cleanup", s.auth(s.apiCleanup))
	mux.HandleFunc("/api/restart", s.auth(postOnly(s.apiRestart)))

	// 超时加固：登录/群组查询等公开端点可被慢速连接（slowloris）长期占用
	s.webSrv = &http.Server{
		Addr:              fmt.Sprintf(":%d", s.conf().WebPort),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ln, err := net.Listen("tcp", s.webSrv.Addr)
	if err != nil {
		return err
	}
	if s.conf().AdminPassword == HashPassword("admin123") {
		s.logf("Web 管理台: http://0.0.0.0:%d  （默认密码 admin123，请尽快在管理台修改）", s.conf().WebPort)
	} else {
		s.logf("Web 管理台: http://0.0.0.0:%d  （使用 config.json 中配置的管理密码）", s.conf().WebPort)
	}
	go s.webSrv.Serve(ln)
	return nil
}

// startTrackerOnly 仅启动 swarm tracker HTTP 端点（WebDisabled 时使用）。
// 端口沿用 web_port；不挂管理台页面与任何管理接口。
func (s *Server) startTrackerOnly() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/security", s.publicLimit(s.apiSecurity)) // 公开端点：客户端自动适配信令安全（无管理台时也要可用）
	s.mountSwarmEndpoints(mux)
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", s.conf().WebPort),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	// 先 Listen 成功再记录引用：ListenAndServe 内部才 Listen，若重启发生在
	// goroutine 调度前，cleanup 读到 nil → 旧 listener 泄漏、新实例 bind 失败
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		s.logf("警告：tracker 端口绑定失败: %v", err)
		return
	}
	s.trackerSrv = srv // 记录引用：重启/关闭时释放（此前泄漏，旧实例一直占用 web 端口）
	s.logf("swarm tracker: http://0.0.0.0:%d（tracker-only 模式）", s.conf().WebPort)
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		s.logf("警告：tracker 启动失败: %v", err)
	}
}

func atoiDefault(s string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n == 0 {
		return def
	}
	return n
}

func memAllocMB() float64 {
	// 此函数仅在无缓存时兜底调用；正常情况下由 sample() 更新缓存，apiOverview 读缓存。
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(ms.HeapInuse) / 1024 / 1024
}

func workdir() string {
	wd, err := os.Getwd()
	if err != nil {
		return "-"
	}
	return wd
}

var (
	tokensMu sync.Mutex
	tokens   = map[string]time.Time{}
)

func newToken() string {
	t := fmt.Sprintf("%x", time.Now().UnixNano()) + randHex(16)
	tokensMu.Lock()
	tokens[t] = time.Now().Add(24 * time.Hour)
	// 顺手清理过期 token（此前 map 只进不出，长期运行缓慢泄漏）
	if len(tokens) > 512 {
		now := time.Now()
		for k, exp := range tokens {
			if exp.Before(now) && k != t {
				delete(tokens, k)
			}
		}
	}
	tokensMu.Unlock()
	return t
}

func tokenValid(t string) bool {
	tokensMu.Lock()
	defer tokensMu.Unlock()
	exp, ok := tokens[t]
	return ok && time.Now().Before(exp)
}

func randHex(n int) string {
	const hexDigits = "0123456789abcdef"
	b := secure.RandomBytes(n)
	out := make([]byte, n)
	for i, v := range b {
		out[i] = hexDigits[v&0xf]
	}
	return string(out)
}

// auth 简单 token 校验中间件。
// publicLimit 公开端点按 IP 限速（/api/group、/api/security 等无需登录的接口）：
// 这些端点有 O(设备数/清单数) 计算，无限速时可被脚本批量拉取拖慢信令。
func (s *Server) publicLimit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if host != "" && !s.rl.allow("http|"+host, 60, time.Minute) {
			http.Error(w, `{"error":"too many requests"}`, http.StatusTooManyRequests)
			return
		}
		next(w, r)
	}
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !tokenValid(r.Header.Get("X-Auth-Token")) {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		// 统一请求体上限：已认证端点的 JSON 解码仍需封顶（超大单值 JSON 会
		// 整块进内存，apiConfigSave 是仅剩的内存放大点）
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		}
		next(w, r)
	}
}

// postOnly 变更类端点统一要求 POST：X-Auth-Token 头可防跨站读取，
// 但浏览器对 GET 的预取/链接直达仍可能触发——GET 型删除/重启必须挡住。
func postOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

type loginReq struct {
	Password string `json:"password"`
}

// 登录防爆破：同一 IP 连续失败 lockThreshold 次锁定 lockWindow。
type loginGuard struct {
	mu    sync.Mutex
	fails map[string]*loginFail
}

type loginFail struct {
	count    int
	until    time.Time
	lastFail time.Time
}

func newLoginGuard() *loginGuard {
	return &loginGuard{fails: make(map[string]*loginFail)}
}

const (
	lockThreshold = 5
	lockWindow    = 10 * time.Minute
)

func (g *loginGuard) locked(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, ok := g.fails[ip]
	return ok && time.Now().Before(f.until)
}

func (g *loginGuard) fail(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, ok := g.fails[ip]
	if !ok {
		f = &loginFail{}
		g.fails[ip] = f
	}
	f.lastFail = time.Now()
	f.count++
	if f.count >= lockThreshold {
		f.until = time.Now().Add(lockWindow)
		f.count = 0
	}
}

func (g *loginGuard) success(ip string) {
	g.mu.Lock()
	delete(g.fails, ip)
	g.mu.Unlock()
}

// cleanup 定期清除未再尝试且锁定期已过的失败记录，防止长期运行无界增长。
func (g *loginGuard) cleanup() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for ip, f := range g.fails {
		if now.Sub(f.lastFail) > 10*time.Minute {
			delete(g.fails, ip)
		}
	}
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) apiLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if s.loginGuard.locked(ip) {
		s.addEvent(Event{
			Kind: "system", Text: fmt.Sprintf("管理台登录锁定中: %s", ip),
			Status: "rejected", Result: "locked", ActorAddr: ip, Error: "too many login failures",
		})
		http.Error(w, `{"error":"失败次数过多，已临时锁定"}`, http.StatusTooManyRequests)
		return
	}
	var req loginReq
	// 公开端点请求体限长（超长密码字段整体读入会构成低强度内存 DoS 面，
	// 与 swarm 端点的 1MB 限制对齐）
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || HashPassword(req.Password) != s.conf().AdminPassword {
		s.loginGuard.fail(ip)
		http.Error(w, `{"error":"密码错误"}`, http.StatusUnauthorized)
		return
	}
	s.loginGuard.success(ip)
	writeJSON(w, map[string]string{"token": newToken()})
}

func (s *Server) apiOverview(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	total := len(s.devices)
	online := 0
	for _, d := range s.devices {
		if d.addr != nil && time.Since(d.lastSeen) <= offlineAfter {
			online++
		}
	}
	s.mu.Unlock()
	fc := s.conf()
	startedAt := s.startedAt
	if s.lifetime != nil && !s.lifetime.startedAt.IsZero() {
		startedAt = s.lifetime.startedAt
	}
	uptime := int64(0)
	if !startedAt.IsZero() {
		uptime = int64(time.Since(startedAt).Seconds())
	}
	days := fc.EffectiveResetDays()
	// 使用采样缓存的内存统计（避免每次请求触发 runtime.GC）
	s.memMu.Lock()
	cm := s.cachedMem
	s.memMu.Unlock()
	memMB := cm.HeapInuseMB
	if memMB == 0 {
		memMB = memAllocMB() // 缓存未初始化时兜底
	}
	goroutines := cm.Goroutines
	if goroutines == 0 {
		goroutines = runtime.NumGoroutine()
	}
	writeJSON(w, map[string]any{
		"go_version":        runtime.Version(),
		"mem_mb":            memMB,
		"heap_mb":           cm.HeapAllocMB,
		"sys_mb":            cm.SysMB,
		"goroutines":        goroutines,
		"workdir":           workdir(),
		"port":              fc.Port,
		"web_port":          fc.WebPort,
		"ip2":               fc.IP2,
		"total":             total,
		"online":            online,
		"tcp_observe":       fc.TCPObserve,
		"started":           startedAt,
		"started_at":        startedAt,
		"uptime":            uptime,
		"uptime_sec":        int(uptime),
		"upload_reset_days": days,
		"upload_next_reset": nextResetText(days),
	})
}

type deviceView struct {
	ID       uint32   `json:"id"`
	Name     string   `json:"name"`
	NAT      string   `json:"nat"`
	Online   bool     `json:"online"`
	Banned   bool     `json:"banned"`
	Addr     string   `json:"addr"`
	TCPPub   string   `json:"tcp_pub"`
	OS       string   `json:"os,omitempty"`
	Arch     string   `json:"arch,omitempty"`
	Version  string   `json:"version,omitempty"`
	Key      string   `json:"key"`
	Groups   []string `json:"groups"`
	Uploaded uint64   `json:"uploaded"`
	LastSeen string   `json:"last_seen"`
	Created  string   `json:"created"`
}

// maskKey 设备 KEY 脱敏：保留前 2 位 + 掩码（空值原样返回）。
func maskKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 2 {
		return "**"
	}
	return key[:2] + strings.Repeat("*", 6)
}

func (s *Server) apiDevices(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	out := make([]deviceView, 0, len(s.devices))
	// uploadedTotal 可能触发周期清零重活（rollUploadCycle），不得在 s.mu 内逐设备
	// 调用——那会阻塞全部 UDP 信令。先收集 ID，解锁后再补 Uploaded。
	ids := make([]uint32, 0, len(s.devices))
	for _, d := range s.devices {
		online := d.addr != nil && time.Since(d.lastSeen) <= offlineAfter
		addr, tcpPub := "", ""
		if d.addr != nil {
			addr = d.addr.String()
		}
		if d.tcpAddr != nil {
			tcpPub = d.tcpAddr.String()
		}
		out = append(out, deviceView{
			ID: d.rec.ID, Name: d.rec.Name, NAT: wire.NATName(d.nat),
			Online: online, Banned: d.banned, Addr: addr, TCPPub: tcpPub,
			OS: d.rec.OS, Arch: d.rec.Arch, Version: d.rec.Version,
			// KEY 脱敏：只保留前 2 位（KEY 是打洞/握手认证的唯一秘密，任何持
			// token 的登录者都能看到全量 KEY 意味着可批量拖走全部旧设备凭据）。
			// 新客户端已不上送 KEY，存量记录同样不回显。
			Key:      maskKey(d.rec.Key),
			LastSeen: d.lastSeen.Format("2006-01-02 15:04:05"),
			Created:  d.rec.Created.Format("2006-01-02 15:04"),
		})
		ids = append(ids, d.rec.ID)
	}
	s.mu.Unlock()
	days := s.conf().EffectiveResetDays()
	for i := range out {
		out[i].Uploaded = s.swarmRegistry.uploadedTotal(ids[i], days)
	}
	groups := s.swarmRegistry.nodeGroups()
	for i := range out {
		out[i].Groups = groups[out[i].ID]
		if out[i].Groups == nil {
			out[i].Groups = []string{}
		}
	}
	writeJSON(w, out)
}

type idReq struct {
	ID uint32 `json:"id"`
}

func (s *Server) apiDeviceDelete(w http.ResponseWriter, r *http.Request) {
	var req idReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	s.mu.Lock()
	d, ok := s.devices[req.ID]
	if ok {
		delete(s.devices, req.ID)
		if s.pubIdx[d.rec.Pub] == req.ID { // 同步清理公钥索引（防悬垂）
			delete(s.pubIdx, d.rec.Pub)
		}
		if d.addr != nil && s.addrIdx[addrKey(d.addr)] == req.ID { // 同步清理地址索引
			delete(s.addrIdx, addrKey(d.addr))
		}
		// ID 段计数同步递减：否则长期增删后 idCount 单调虚高，
		// 4 位段容量未满就跳 5 位段，ID 提前变长
		if n := idDigits(req.ID); n > 0 {
			if s.idCount[n] > 0 {
				s.idCount[n]--
			}
		}
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"error":"not found"}`, 404)
		return
	}
	clearDeviceUpload(req.ID)
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("删除设备 %d（%s）", req.ID, d.rec.Name),
		Status: "completed", Result: "device_deleted", ActorID: req.ID, ActorName: d.rec.Name,
	})

	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiDeviceKick(w http.ResponseWriter, r *http.Request) {
	var req idReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	s.mu.Lock()
	d, ok := s.devices[req.ID]
	if ok {
		d.banned = true
		d.addr = nil
		d.lastSeen = time.Time{}
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"error":"not found"}`, 404)
		return
	}
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("封禁设备 %d", req.ID),
		Status: "completed", Result: "device_banned", ActorID: req.ID,
	})
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiDeviceUnban(w http.ResponseWriter, r *http.Request) {
	var req idReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	s.mu.Lock()
	d, ok := s.devices[req.ID]
	if ok {
		d.banned = false
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"error":"not found"}`, 404)
		return
	}
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("解封设备 %d", req.ID),
		Status: "completed", Result: "device_unbanned", ActorID: req.ID,
	})
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiEvents(w http.ResponseWriter, r *http.Request) {
	if s.events == nil {
		writeJSON(w, []Event{})
		return
	}
	// max=0 表示不限制，返回全部事件；否则返回 max 条。
	// 经 eventLog 内部方法读取 max，避免与 SetMax 的数据竞争。
	writeJSON(w, s.events.latest(s.events.currentMax()))
}

func (s *Server) apiMetrics(w http.ResponseWriter, r *http.Request) {
	samples := []MetricSample{}
	if s.metrics != nil {
		samples = s.metrics.all()
	}
	writeJSON(w, map[string]any{
		"enabled":    s.conf() != nil && s.conf().MetricsEnabled,
		"samples":    samples,
		"conn_total": s.connTotal.Load(),
	})
}

func (s *Server) apiP2PStats(w http.ResponseWriter, r *http.Request) {
	if s.lifetime == nil {
		writeJSON(w, map[string]any{"started_at": s.startedAt, "uptime_sec": int64(time.Since(s.startedAt).Seconds()), "generated_at": time.Now(), "samples": []P2PRuntimeSample{}})
		return
	}
	all := s.swarmRegistry.listAll()
	up, down := uint64(0), uint64(0)
	peers := 0
	for _, sf := range all {
		peers += len(sf.Peers)
		for _, p := range sf.Peers {
			up += p.Uploaded
			down += p.Downloaded
		}
	}
	writeJSON(w, s.lifetime.view(time.Now(), len(all), peers, s.conf().MetricsEnabled, up, down))
}

func (s *Server) apiSwarmFiles(w http.ResponseWriter, r *http.Request) {
	type fileOut struct {
		FileKey     string            `json:"file_key"`
		Group       string            `json:"group"`
		Manifest    swarmManifestJSON `json:"manifest"`
		Peers       []swarmPeerEntry  `json:"peers"`
		TotalChunks int               `json:"total_chunks"`
		TotalUp     uint64            `json:"total_uploaded"`
		TotalDown   uint64            `json:"total_downloaded"`
	}
	all := s.swarmRegistry.listAll()
	out := make([]fileOut, 0, len(all))
	for i := range all {
		sf := &all[i]
		peers := make([]swarmPeerEntry, 0, len(sf.Peers))
		var totalUp, totalDown uint64
		for _, p := range sf.Peers {
			peers = append(peers, *p)
			totalUp += p.Uploaded
			totalDown += p.Downloaded
		}
		sort.Slice(peers, func(i, j int) bool { return peers[i].NodeID < peers[j].NodeID })
		out = append(out, fileOut{
			FileKey: sf.Manifest.FileKey, Group: sf.Group, Manifest: sf.Manifest, Peers: peers,
			TotalChunks: len(sf.Manifest.ChunkHashes), TotalUp: totalUp, TotalDown: totalDown,
		})
	}
	writeJSON(w, out)
}

// apiSecurity 公开安全配置查询：客户端据此全自动适配信令信封——密钥直接下发，
// 无需手工设置 API 密钥；server_now 供客户端校正时钟偏移（签名时间戳超窗会导致拒绝）。
// enabled = 防篡改或防重放任一开启（客户端需携带信封）；replay 为防重放独立开关。
// 与信令错误应答（SEC:密钥|窗口|时间）同一暴露面：防篡改强度限于“防盲改”，防重放仍完全有效。
func (s *Server) apiSecurity(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"enabled":    s.conf().SecurityOn(),
		"secure":     s.conf().SigSecure,
		"replay":     s.conf().SigReplay,
		"window_min": s.conf().SigReplayMin,
		"secret":     s.conf().APISecret,
		"server_now": time.Now().Unix(),
	})
}

// apiGroup 公开群组查询（?qz=群组名&page=1&size=100）：
// 返回该群组的在线成员（分页，含名称/ID/在线状态，不含 KEY）与共享文件清单，
// 以及群组汇总（成员/在线/文件/累计收发）。最小暴露面：不含地址、不含其他群组、不含全局统计。
func (s *Server) apiGroup(w http.ResponseWriter, r *http.Request) {
	g := r.URL.Query().Get("qz")
	if g == "" {
		http.Error(w, `{"error":"qz required"}`, 400)
		return
	}
	// 群组名是有界短文本：限制长度与字符集，超长值直接拒绝而非参与全表扫描
	if len(g) > 128 {
		http.Error(w, `{"error":"qz too long"}`, 400)
		return
	}
	page, size := atoiDefault(r.URL.Query().Get("page"), 1), atoiDefault(r.URL.Query().Get("size"), 100)
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 100
	}
	type member struct {
		ID       uint32 `json:"id"`
		Name     string `json:"name"`
		Online   bool   `json:"online"`
		Uploaded uint64 `json:"uploaded"` // 当前群组的 P2P 上传累计
	}
	type gfile struct {
		Name     string `json:"name"`
		SHA256   string `json:"sha256"`
		Size     int64  `json:"size"`
		Chunks   int    `json:"chunks"`
		Peers    int    `json:"peers"`
		Uploaded uint64 `json:"uploaded"`
	}
	var members []member
	seen := make(map[uint32]bool)
	groupPeers := make(map[uint32]struct{})
	var onlineCount int
	groupP2PUp, groupP2PDown, bySeeder := s.swarmRegistry.groupCreditSnapshot(g)
	files := make([]gfile, 0, 8)
	var p2pChunks, httpChunks uint64
	for _, sf := range s.swarmRegistry.listAll() {
		if sf.Group != g {
			continue
		}
		f := gfile{Name: sf.Manifest.Name, SHA256: sf.Manifest.FileKey, Size: sf.Manifest.Size,
			Chunks: len(sf.Manifest.ChunkHashes), Peers: len(sf.Peers)}
		if f.Name == "" && sf.Manifest.URL != "" {
			parts := strings.Split(sf.Manifest.URL, "/")
			f.Name = parts[len(parts)-1]
		}
		s.mu.Lock()
		for nid, p := range sf.Peers {
			if p.P2PChunks > 0 {
				p2pChunks += uint64(p.P2PChunks)
			}
			if p.HTTPChunks > 0 {
				httpChunks += uint64(p.HTTPChunks)
			}
			groupPeers[nid] = struct{}{}
			if !seen[nid] {
				seen[nid] = true
				online := false
				name := ""
				if d := s.devices[nid]; d != nil {
					online = d.addr != nil && time.Since(d.lastSeen) <= offlineAfter
					name = d.rec.Name
				}
				members = append(members, member{ID: nid, Name: name, Online: online, Uploaded: bySeeder[nid]})
				if online {
					onlineCount++
				}
			}
		}
		s.mu.Unlock()
		f.Uploaded = func() uint64 {
			var t uint64
			for _, p := range sf.Peers {
				t += p.Uploaded
			}
			return t
		}()
		files = append(files, f)
	}
	groupSamples := make([]P2PRuntimeSample, 0, 1)
	if len(files) > 0 {
		groupSamples = append(groupSamples, P2PRuntimeSample{
			Time:             time.Now(),
			P2PUploadBytes:   groupP2PUp,
			P2PDownloadBytes: groupP2PDown,
			P2PChunks:        p2pChunks,
			HTTPChunks:       httpChunks,
		})
	}
	// presence 成员（设置群组密钥即申报，无需先有共享文件）
	for _, nid := range s.swarmRegistry.presenceNodes(g) {
		if seen[nid] {
			continue
		}
		seen[nid] = true
		s.mu.Lock()
		d := s.devices[nid]
		online := d != nil && d.addr != nil && time.Since(d.lastSeen) <= offlineAfter
		name := ""
		if d != nil {
			name = d.rec.Name
		}
		s.mu.Unlock()
		members = append(members, member{ID: nid, Name: name, Online: online, Uploaded: bySeeder[nid]})
		if online {
			onlineCount++
		}
	}
	devTotal := len(members)
	if r.URL.Query().Get("sort") == "uploaded_desc" {
		sort.SliceStable(members, func(i, j int) bool {
			if members[i].Uploaded != members[j].Uploaded {
				return members[i].Uploaded > members[j].Uploaded
			}
			return members[i].ID < members[j].ID
		})
	}
	devPages := 1
	if devTotal > 0 {
		devPages = (devTotal + size - 1) / size
	}
	if page > devPages {
		page = devPages
	}
	start := (page - 1) * size
	end := start + size
	if start > devTotal {
		start = devTotal
	}
	if end > devTotal {
		end = devTotal
	}
	writeJSON(w, map[string]any{
		"group": g, "page": page, "size": size,
		"devices":             members[start:end],
		"devices_total":       devTotal,
		"devices_total_pages": devPages,
		"files":               files,
		"files_total":         len(files),
		"upload_reset_days":   s.conf().EffectiveResetDays(),
		"upload_next_reset":   nextResetText(s.conf().EffectiveResetDays()),
		"totals": map[string]any{
			"members": devTotal, "online": onlineCount, "files": len(files),
			"uploaded": groupP2PUp, "downloaded": groupP2PDown,
		},
		"p2p_stats": map[string]any{
			"p2p_upload_bytes":   groupP2PUp,
			"p2p_download_bytes": groupP2PDown,
			"p2p_chunks":         p2pChunks,
			"http_chunks":        httpChunks,
			"active_files":       len(files),
			"active_peers":       len(groupPeers),
			"samples":            groupSamples,
		},
	})
}

// nextResetText 下次累计上传清零时间的展示文本（未开启返回空）。
func nextResetText(days int) string {
	if t := NextUploadReset(days); !t.IsZero() {
		return t.Format("2006-01-02 15:04")
	}
	return ""
}

// apiSwarmDelete 删除一个 swarm 登记（管理操作：清理垃圾/被污染清单）。
func (s *Server) apiSwarmDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FileKey string `json:"file_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.FileKey == "" {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	if !s.swarmRegistry.remove(req.FileKey) {
		http.Error(w, `{"error":"not found"}`, 404)
		return
	}
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("删除 swarm 登记 %s", req.FileKey[:min(16, len(req.FileKey))]),
		Status: "completed", Result: "swarm_deleted", Group: "",
	})
	writeJSON(w, map[string]bool{"ok": true})
}

// apiSwarmClear 清空全部 swarm 登记。
func (s *Server) apiSwarmClear(w http.ResponseWriter, r *http.Request) {
	s.swarmRegistry.clear()
	s.addEvent(Event{Kind: "manage", Text: "清空全部 swarm 登记", Status: "completed", Result: "swarm_cleared"})
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiConfig(w http.ResponseWriter, r *http.Request) {
	fc := *s.conf()
	fc.AdminPassword = "" // 脱敏：留空表示保持不变
	writeJSON(w, fc)
}

func (s *Server) apiConfigSave(w http.ResponseWriter, r *http.Request) {
	var fc FileConfig
	if err := json.NewDecoder(r.Body).Decode(&fc); err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	s.mu.Lock()
	if fc.AdminPassword == "" {
		fc.AdminPassword = s.conf().AdminPassword // 留空 = 保持现有密码哈希
	} else {
		fc.AdminPassword = HashPassword(fc.AdminPassword) // 新明文 → 哈希
	}
	// 上传清零周期归一：days>0 = 周期清零，否则关闭（旧字段同步，供旧配置迁移）
	if fc.UploadResetDays < 0 {
		fc.UploadResetDays = 0
	}
	if fc.UploadResetDays > 3650 {
		fc.UploadResetDays = 3650
	}
	if fc.UploadResetDays > 0 {
		fc.UploadReset = "days"
	} else {
		fc.UploadReset = "none"
	}
	// 防重放时间窗保护：未提供或非法时保留现值（全新配置用默认 1440 分钟）
	if fc.SigReplayMin <= 0 {
		if s.conf().SigReplayMin > 0 {
			fc.SigReplayMin = s.conf().SigReplayMin
		} else {
			fc.SigReplayMin = 1440
		}
	}
	// 开启安全开关但未填密钥：自动生成（客户端自动获取，无需配置）
	fc.ensureAPISecret()
	// 采样间隔与保留条数保护
	if fc.MetricsInterval < 1 {
		fc.MetricsInterval = 1
	}
	if fc.MetricsInterval > 1440 {
		fc.MetricsInterval = 1440
	}
	if fc.MetricsMax < 10 {
		fc.MetricsMax = 10
	}
	if fc.MetricsMax > 100000 {
		fc.MetricsMax = 100000
	}
	// 定时清理间隔保护
	if fc.MemoryCleanupHours < 1 {
		fc.MemoryCleanupHours = 1
	}
	if fc.MemoryCleanupHours > 720 {
		fc.MemoryCleanupHours = 720
	}
	// 事件保留条数保护：负数一律归零（0=不限制是合法语义）；正数封顶防误配吞内存
	if fc.EventMax < 0 {
		fc.EventMax = 0
	}
	if fc.EventMax > 100000 {
		fc.EventMax = 100000
	}
	// 端口/设备数/最低版本保护：非法端口会让重启后 net.ListenUDP 失败，
	// 服务器永久起不来（只能手改 config.json）；误配 min_api_version 会静默拒收全部客户端
	if fc.Port < 0 || fc.Port > 65535 {
		fc.Port = s.conf().Port
	}
	if fc.WebPort < 1 || fc.WebPort > 65535 {
		fc.WebPort = s.conf().WebPort
	}
	if fc.MinAPIVer > 1000000 {
		fc.MinAPIVer = s.conf().MinAPIVer
	}
	if fc.MaxDevices < 0 {
		fc.MaxDevices = 0
	}
	s.mu.Unlock()

	// 先写盘后生效：写盘失败（磁盘满/权限）时保持旧配置，避免"内存已换、
	// 重启后静默回滚"的不一致。磁盘 I/O 不在 s.mu 内——那会阻塞全部 UDP 信令。
	// 保存互斥：并发保存各自基于旧配置归一化，无互斥时"写盘+生效"可能交错
	// 成内存与磁盘来自不同请求。归一化仍在 s.mu 内，串行化只覆盖本段。
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	err := SaveConfigFile(s.cfg.ConfigPath, &fc)
	if err != nil {
		http.Error(w, `{"error":"save failed"}`, 500)
		return
	}
	s.mu.Lock()
	s.fcPtr.Store(&fc) // 原子替换：UDP 收包循环无锁读配置
	s.mu.Unlock()
	s.events.SetMax(fc.EventMax) // 立即按新上限裁剪/放行事件环形缓冲
	// 上传清零周期以保存时刻为新锚点：从设置生效时开始统计
	ResetUploadCycleAnchor()
	s.addEvent(Event{Kind: "manage", Text: "配置已更新，等待重启生效", Status: "completed", Result: "config_updated"})
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiCleanup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	s.cleanupMemory()
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiRestart(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]bool{"ok": true})
	s.addEvent(Event{Kind: "system", Text: "管理台触发服务器重启", Status: "requested", Result: "restart_requested"})
	s.requestRestart()
}
