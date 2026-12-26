package server

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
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

	"p2p/pkg/buildinfo"
	"p2p/pkg/wire"
)

// 前端产物由 web/ 下的 Vite 工程构建而来，构建结果提交进仓库。
//
// 为什么要提交产物：`go build` 必须能在没有 Node 的环境完成（CI 矩阵、
// 交叉编译、离线打包）。产物与源码的一致性由 CI 检查（scripts/build-ui.sh
// 后 `git diff --exit-code`），因此不会悄悄失同步。
//
//go:embed web/dist
var webFS embed.FS

// mountWebRoutes 注册管理台全部路由（鉴权包装集中可见，供 startWeb 与
// 鉴权覆盖测试共用——新增端点时此处与测试清单同步）。
func (s *Server) mountWebRoutes(mux *http.ServeMux) {
	// 健康检查（无鉴权，供 LB / k8s probe / 外部监控；不泄漏业务数据）
	mux.HandleFunc("/healthz", s.healthzHandler)
	mux.HandleFunc("/api/login", s.publicLimit(s.apiLogin))
	mux.HandleFunc("/api/logout", s.auth(postOnly(s.apiLogout)))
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
	// 群组管理员端点（独立凭据体系：X-Group-Token，与超级管理员互不越权）
	s.mountGroupAdminRoutes(mux)
	// 系统管理员群组管理（全群组视角，作用域 system）
	s.mountAdminGroupRoutes(mux)
	// WebSocket 实时通道（轮询仍是主路径，WS 仅为加速）
	s.mountWSEndpoints(mux)
}

// mountUI 挂载前端静态资源与 SPA 回退。
//
// 抽成独立函数是为了可测：SPA 深链接回退是"刷新页面会不会 404"的唯一保障，
// 内联在 startWeb 里只能靠起真实端口才测得到。
//
// 路由优先级由 http.ServeMux 保证：更长的精确模式优先于 "/"，
// 因此 /api/* 与 /healthz 不会被回退逻辑吞掉。
func mountUI(mux *http.ServeMux) {
	distSub, _ := fs.Sub(webFS, "web/dist")
	assetsSub, _ := fs.Sub(webFS, "web/dist/assets")
	mux.Handle("/assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(assetsSub))))
	fileServer := http.FileServer(http.FS(distSub))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// API 与健康检查不参与 SPA 回退（它们由别的模式处理；
		// 走到这里说明路径未注册，应当 404 而不是返回 index.html）
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/healthz" {
			http.NotFound(w, r)
			return
		}
		// 存在的静态文件直出（favicon、assets 之外的杂项），否则回退到 index.html
		if p := strings.TrimPrefix(r.URL.Path, "/"); p != "" {
			if f, err := distSub.Open(p); err == nil {
				_ = f.Close()
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		data, err := webFS.ReadFile("web/dist/index.html")
		if err != nil {
			http.Error(w, "前端未构建：请运行 scripts/build-ui.sh", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// index.html 不缓存：它引用带哈希的资源名，缓存旧版会导致
		// 前端与后端 API 不匹配（改了后端却还在跑老前端）。
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(data)
	})
}

// startWeb 启动管理台 HTTP 服务。
func (s *Server) startWeb() error {
	mux := http.NewServeMux()
	mountUI(mux)
	s.mountWebRoutes(mux)

	// TLS 在创建 server 前校验：配置有误时不应该已经占住端口
	tlsCfg, err := loadTLSConfig(s.conf().TLSCert, s.conf().TLSKey)
	if err != nil {
		return err
	}

	// 超时加固：登录/群组查询等公开端点可被慢速连接（slowloris）长期占用
	s.webSrv = &http.Server{
		TLSConfig: tlsCfg,
		Addr:      fmt.Sprintf(":%d", s.conf().WebPort),
		// 请求级耗时观测（慢请求与 5xx 才记录，不改变响应行为）
		Handler:           s.instrument(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if s.webSrv.TLSConfig == nil {
		if s.conf().AdminPassword == HashPassword("admin123") {
			s.logf("Web 管理台: http://0.0.0.0:%d  （默认密码 admin123，请尽快在管理台修改）", s.conf().WebPort)
		} else {
			s.logf("Web 管理台: http://0.0.0.0:%d  （使用 config.json 中配置的管理密码）", s.conf().WebPort)
		}
	} else {
		s.logf("Web 管理台: https://0.0.0.0:%d  （TLS 已启用）", s.conf().WebPort)
	}
	ln, err := net.Listen("tcp", s.webSrv.Addr)
	if err != nil {
		return err
	}
	go func() { _ = serveHTTP(s.webSrv, ln, s.webSrv.TLSConfig) }()
	return nil
}

// startTrackerOnly 仅启动 swarm tracker HTTP 端点（WebDisabled 时使用）。
// 端口沿用 web_port；不挂管理台页面与任何管理接口。
// Listen 与引用登记同步完成（调用方不再 go 它）：赋值经 trackerMu 与
// cleanup 互斥，且"重启早于赋值"的泄漏窗口随同步化一并消除。
func (s *Server) startTrackerOnly() error {
	mux := http.NewServeMux()
	// 健康检查在高频 tracker 端口上同样可用（关闭管理台时更需要外部探活）
	mux.HandleFunc("/healthz", s.healthzHandler)
	mux.HandleFunc("/api/security", s.publicLimit(s.apiSecurity)) // 公开端点：客户端自动适配信令安全（无管理台时也要可用）
	// 存在性查询同样需要在 tracker-only 模式下可用：客户端加入群组前
	// 只依赖 tracker 端口，拿不到答案就只能靠服务端 403 兜底。
	mux.HandleFunc("/api/group/exists", s.publicLimit(s.apiGroupExists))
	s.mountSwarmEndpoints(mux)
	// tracker 同样支持 TLS：客户端下载时用的 trackerURL 是自己配的，
	// 若只有管理台加密而 tracker 明文，块来源信息仍会裸奔。
	tlsCfg, err := loadTLSConfig(s.conf().TLSCert, s.conf().TLSKey)
	if err != nil {
		return err
	}
	srv := &http.Server{
		TLSConfig: tlsCfg,
		Addr:      fmt.Sprintf(":%d", s.conf().WebPort),
		// tracker 端点同样需要耗时观测（高频轮询 + O(清单) 计算）
		Handler:           s.instrument(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	s.trackerMu.Lock()
	s.trackerSrv = srv // 记录引用：重启/关闭时释放
	s.trackerMu.Unlock()
	s.logf("swarm tracker: %s://0.0.0.0:%d（tracker-only 模式）", scheme(tlsCfg), s.conf().WebPort)
	go func() {
		if err := serveHTTP(srv, ln, tlsCfg); err != nil && err != http.ErrServerClosed {
			s.logf("警告：tracker 启动失败: %v", err)
		}
	}()
	return nil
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

// auth 简单 token 校验中间件。
// publicLimit 公开端点按 IP 限速（/api/group、/api/security 等无需登录的接口）：
// 这些端点有 O(设备数/清单数) 计算，无限速时可被脚本批量拉取拖慢信令。
func (s *Server) publicLimit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 用 s.clientIP 而非 RemoteAddr：反代部署下 RemoteAddr 是反代地址，
		// 用它当限流键会让全部客户端共用一个 60/min 的桶
		// （第 61 个请求的人被拒，即使他自己一个请求都没发）。
		host := s.clientIP(r)
		if host != "" && s.webRL != nil && !s.webRL.allow("http|"+host, 60, time.Minute) {
			http.Error(w, `{"error":"too many requests"}`, http.StatusTooManyRequests)
			return
		}
		next(w, r)
	}
}

// trackerLimit swarm tracker 端点按 IP 限流。
//
// 与管理面 publicLimit 分表（独立键前缀 tracker|），理由与 webRL/rl 分离一致：
// 单面泛洪不应跨面拒绝服务。
//
// 阈值按端点区分：
//   - 读端点（peers/manifest）：高频合理（每个下载任务都会查），300/min
//   - 写端点（register/announce/presence/credit）：做种方按块节流上报，
//     60/min 足够；此前完全无限流，可被脚本刷爆内存与 CPU
//
// tracker 在开放模式（未配置群组白名单）下无任何鉴权，限流是唯一的第一道防线。
func (s *Server) trackerLimit(write bool, next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := s.clientIP(r)
		limit := 300
		kind := "read"
		if write {
			limit, kind = 60, "write"
		}
		// webRL 在极简构造的测试 Server 上可能为 nil：此时跳过限流而不是 panic
		// （限流是加固，不能成为可用性前提）。
		if host != "" && s.webRL != nil && !s.webRL.allow("tracker|"+kind+"|"+host, limit, time.Minute) {
			http.Error(w, `{"error":"too many requests"}`, http.StatusTooManyRequests)
			return
		}
		s.swarmAuth(next)(w, r)
	}
}

// apiLogout 吊销当前系统管理员会话。
//
// 前端"退出"必须调用它：只清 localStorage 会让 token 在服务端继续有效
// 直到 24h 过期，共享电脑上退出后历史记录里的 token 仍可操作。
// 与 /api/group/logout 对称。
func (s *Server) apiLogout(w http.ResponseWriter, r *http.Request) {
	token := sessionTokenFrom(r)
	if token != "" {
		_ = s.sessions().Revoke(token)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// sessionTokenFrom 从请求中取出会话 token（三个入口顺序与 sessionOK 一致）。
func sessionTokenFrom(r *http.Request) string {
	if v := r.Header.Get("X-Auth-Token"); v != "" {
		return v
	}
	if v := r.Header.Get("X-Group-Token"); v != "" {
		return v
	}
	return r.URL.Query().Get("token")
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.sessionOK(r, ScopeSystem) {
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
	writeJSONStatus(w, http.StatusOK, v)
}

// writeJSONStatus 带状态码的 JSON 响应。
// 单列一个函数是因为版本门槛用 426、群组鉴权用 401/403，
// 这些都不是 200，而复用 writeJSON 会让状态码永远是 200。
func writeJSONStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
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

// fail 记一次失败；本次失败恰好触发锁定时返回 true（调用方据此记审计事件）。
func (g *loginGuard) fail(ip string) bool {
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
		return true
	}
	return false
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

func (s *Server) apiLogin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if s.loginGuard.locked(ip) {
		// 锁定态不逐请求记事件：单 IP 洪泛此前可无限刷事件环、
		// 挤掉真实事件（限流由外层 publicLimit 兜底，此处只做静默拒绝）
		http.Error(w, `{"error":"失败次数过多，已临时锁定"}`, http.StatusTooManyRequests)
		return
	}
	var req loginReq
	// 公开端点请求体限长（超长密码字段整体读入会构成低强度内存 DoS 面，
	// 与 swarm 端点的 1MB 限制对齐）
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || HashPassword(req.Password) != s.conf().AdminPassword {
		if justLocked := s.loginGuard.fail(ip); justLocked {
			// 仅在锁定生效瞬间记事件：锁定期间洪泛不再逐请求刷事件环
			s.addEvent(Event{
				Kind: "system", Text: fmt.Sprintf("管理台登录锁定生效: %s", ip),
				Status: "rejected", Result: "locked", ActorAddr: ip, Error: "too many login failures",
			})
		}
		http.Error(w, `{"error":"密码错误"}`, http.StatusUnauthorized)
		return
	}
	s.loginGuard.success(ip)
	sess, err := s.sessions().Issue(ScopeSystem, ip, SystemSessionTTL)
	if err != nil {
		http.Error(w, `{"error":"会话签发失败"}`, http.StatusInternalServerError)
		return
	}
	s.addEvent(Event{
		Kind: "manage", Text: "系统管理员登录", Status: "completed",
		Result: "admin_login", ActorAddr: ip,
	})
	writeJSON(w, map[string]any{
		"token": sess.Token, "scope": sess.Scope,
		"expires_at": sess.ExpiresAt.Unix(),
	})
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
		"version":           buildinfo.Version,
		"proto":             wire.ProtocolVersion,
		"min_proto":         s.conf().MinAPIVer,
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
	// last_seen 为便于人读的本地格式化字符串（保留以兼容既有调用方）；
	// last_seen_ts 是同一时刻的绝对 Unix 秒，机器可读、可比较、可排序。
	LastSeen   string `json:"last_seen"`
	LastSeenTS int64  `json:"last_seen_ts"`
	Created    string `json:"created"`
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
			// KEY 全量展示：管理台需要复制 KEY 去连接其他设备（连接验证仍走 KeyHash）
			Key:        d.rec.Key,
			LastSeen:   d.lastSeen.Format("2006-01-02 15:04:05"),
			LastSeenTS: d.lastSeen.Unix(),
			Created:    d.rec.Created.Format("2006-01-02 15:04"),
		})
		ids = append(ids, d.rec.ID)
	}
	s.mu.Unlock()
	days := s.conf().EffectiveResetDays()
	for i := range out {
		out[i].Uploaded = uploadedTotal(ids[i], days)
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
		if d.addr != nil {
			if s.addrIdx[addrKey(d.addr)] == req.ID { // 同步清理地址索引，否则旧地址重连仍被归因到封禁设备
				delete(s.addrIdx, addrKey(d.addr))
			}
			d.addr = nil
		}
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
		// proto / min_proto 供客户端做**反向**版本校验（Config.MinServerProto）：
		// 新客户端连上只讲旧协议的服务器时，应明确报错而不是行为诡异。
		// 本端点因此永不参与版本门槛（否则老客户端连"问版本"的门都进不去）。
		"proto":     wire.ProtocolVersion,
		"min_proto": s.conf().MinAPIVer,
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
	// 先读全量再探测字段存在性：`EnforceGroupExistExplicit` 是 `json:"-"`，
	// 解码到结构体永远是 false。若直接保存，就会把"用户明确勾选过
	// enforce_group_exist"降级成"用户没说过"，下一次 `checkAdmissionSafety`
	// 在空库时就会自动关掉它并写盘——正是 docs/08 禁止的"静默覆盖明确选择"。
	//
	// 语义：本请求体里带了该字段 ⇒ 视为显式配置；没带 ⇒ 沿用请求前的
	// 状态（不能新请求没提到就推翻历史决定）。
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	var fc FileConfig
	if err := json.Unmarshal(raw, &fc); err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	s.mu.Lock()
	if _, ok := probe["enforce_group_exist"]; ok {
		fc.EnforceGroupExistExplicit = true
	} else {
		// 请求体没提这个字段：既不能当成显式配置，也不能把它当成 false。
		// 解码到结构体时缺席字段是零值 false，直接存下去就等于关闭了准入——
		// 一个安全相关的开关不能因为"字段缺失"而改变。保持现值。
		fc.EnforceGroupExistExplicit = s.conf().EnforceGroupExistExplicit
		fc.EnforceGroupExist = s.conf().EnforceGroupExist
	}
	if fc.AdminPassword == "" {
		fc.AdminPassword = s.conf().AdminPassword // 留空 = 保持现有密码哈希
	} else {
		fc.AdminPassword = HashPassword(fc.AdminPassword) // 新明文 → 哈希
	}
	// 防重放时间窗保护：未提供或非法时保留现值（全新配置用默认 1440 分钟）——
	// 须在 normalize 之前（normalize 会把 ≤0 归为默认，覆盖"保留现值"语义）
	if fc.SigReplayMin <= 0 {
		if s.conf().SigReplayMin > 0 {
			fc.SigReplayMin = s.conf().SigReplayMin
		} else {
			fc.SigReplayMin = 1440
		}
	}
	// 开启安全开关但未填密钥：自动生成（客户端自动获取，无需配置）
	fc.ensureAPISecret()
	// 其余纯数值 clamp（上传清零周期/采样/清理/事件条数等）与加载路径共用
	fc.normalize()
	// 端口/设备数/最低版本保护：非法端口会让重启后 net.ListenUDP 失败，
	if fc.MaxDevices < 0 {
		fc.MaxDevices = 0
	}
	s.mu.Unlock()

	// 保存前的配置快照：用于算出"本次改了哪些字段、哪些立刻生效"。
	// 必须在 fcPtr.Store 之前取——之后读到的就已经是新值了。
	prev := s.conf()

	// 先写盘后生效：写盘失败（磁盘满/权限）时保持旧配置，避免"内存已换、
	// 重启后静默回滚"的不一致。磁盘 I/O 不在 s.mu 内——那会阻塞全部 UDP 信令。
	// 保存互斥：并发保存各自基于旧配置归一化，无互斥时"写盘+生效"可能交错
	// 成内存与磁盘来自不同请求。归一化仍在 s.mu 内，串行化只覆盖本段。
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	saveErr := SaveConfigFile(s.cfg.ConfigPath, &fc)
	if saveErr != nil {
		http.Error(w, `{"error":"save failed"}`, 500)
		return
	}
	s.mu.Lock()
	s.fcPtr.Store(&fc) // 原子替换：UDP 收包循环无锁读配置
	s.mu.Unlock()
	s.events.SetMax(fc.EventMax) // 立即按新上限裁剪/放行事件环形缓冲
	// 上传清零周期以保存时刻为新锚点：从设置生效时开始统计
	ResetUploadCycleAnchor()

	// 报告哪些字段已生效、哪些要重启。
	//
	// 此前统一提示"需要重启"，但 conf() 每次读都取最新原子指针——大部分字段
	// 保存即生效。改 min_api_version 的人以为没生效就去重启；反过来以为
	// 重启前不改行为，实际客户端已开始被拒。两种都是主动误导。
	rep := applyReport(prev, &fc)
	if len(rep.NeedRestart) == 0 {
		s.addEvent(Event{Kind: "manage", Text: "配置已更新并全部生效",
			Status: "completed", Result: "config_updated"})
	} else {
		s.addEvent(Event{Kind: "manage",
			Text:   "配置已更新（" + strings.Join(rep.NeedRestart, "、") + " 需重启后生效）",
			Status: "completed", Result: "config_updated"})
	}
	writeJSON(w, map[string]any{"ok": true, "apply": rep})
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
