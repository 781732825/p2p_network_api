// Package server 是信令服务器的完整实现（单进程单程序）：
// 设备发号（ID + KEY 哈希登记）、登录在线、KEY 验证、打洞协调、NAT 检测辅助端口。
// 不参与任何 P2P 会话数据。
package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"p2p/pkg/groupstore"
	"p2p/pkg/secure"
	"p2p/pkg/signaling"
	"p2p/pkg/wire"
)

const (
	offlineAfter = 65 * time.Second
	chalTTL      = 3 * time.Minute
)

// DeviceRecord 持久化部分。
type DeviceRecord struct {
	ID      uint32    `json:"id"`
	Salt    string    `json:"salt"`    // base64
	KeyHash string    `json:"keyhash"` // base64（argon2id，用于验证）
	Pub     string    `json:"pub"`     // base64 ed25519 公钥
	Name    string    `json:"name"`
	Key     string    `json:"key,omitempty"` // 明文 KEY（管理台展示/复制用；连接验证仍走 KeyHash）
	OS      string    `json:"os,omitempty"`
	Arch    string    `json:"arch,omitempty"`
	Version string    `json:"version,omitempty"`
	Created time.Time `json:"created"`
}

// device 运行态（不持久化）。
type device struct {
	rec      DeviceRecord
	addr     *net.UDPAddr
	tcpAddr  *net.TCPAddr // 客户端 TCP 观测映射（TCP 打洞候选）
	lastSeen time.Time
	nat      uint8
	banned   bool // 管理台封禁：拒绝登录/心跳
	cands    []wire.Cand
}

type challenge struct {
	mu          sync.Mutex
	reporterID  uint32
	targetID    uint32
	expire      time.Time
	processing  bool
	authorized  bool
	requestHash [32]byte
	response    []byte
	done        chan struct{}
}

func claimChallenge(ch *challenge, requestHash [32]byte) (response []byte, processing bool, owned bool, ok bool) {
	if ch == nil {
		return nil, false, false, false
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.authorized {
		if ch.requestHash != requestHash {
			return nil, false, false, false
		}
		return append([]byte(nil), ch.response...), false, false, true
	}
	if ch.processing {
		if ch.requestHash != requestHash {
			return nil, true, false, false
		}
		return nil, true, false, true
	}
	ch.processing = true
	ch.requestHash = requestHash
	ch.response = nil
	return nil, false, true, true
}

func abortChallenge(ch *challenge) {
	if ch == nil {
		return
	}
	ch.mu.Lock()
	if ch.processing && !ch.authorized {
		ch.processing = false
		ch.requestHash = [32]byte{}
		ch.response = nil
	}
	ch.mu.Unlock()
}

func completeChallenge(ch *challenge, response []byte) {
	if ch == nil {
		return
	}
	ch.mu.Lock()
	ch.response = append([]byte(nil), response...)
	ch.authorized = true
	ch.processing = false
	if ch.done != nil {
		close(ch.done)
		ch.done = nil
	}
	ch.mu.Unlock()
}

// connectAuth binds a successfully authorized signaling connection to the
// reporter that may later submit its client-side transport/session result.
type connectAuth struct {
	reporterID uint32
	targetID   uint32
	targetAddr string
	group      string
	isSwarm    bool
	expire     time.Time
	reported   bool
	requestID  string
}

// Server 信令服务器。
type Server struct {
	main  *net.UDPConn
	alt   *net.UDPConn // 主端口+1，NAT 检测辅助
	altIP *net.UDPConn // 第二 IP，可选
	ip2   net.IP

	logf    func(string, ...any)
	mu      sync.Mutex
	devices map[uint32]*device
	pubIdx  map[string]uint32 // 公钥(base64) → 设备 ID（注册幂等查询 O(1)，此前每 60s 探活全表 O(n) 扫描）
	addrIdx map[string]uint32 // "IP:Port" → 设备 ID（connect 热路径按地址查设备 O(1)）
	// 在途连接挑战：键 = 挑战 nonce（支持同一设备被多个连接方并发连接）
	chalsByKey map[string]*challenge
	idCount    map[int]int // 各长度已分配 ID 数（4~8 位）
	rl         *rateLimiter
	webRL      *rateLimiter // Web 公开端点独立限流：与 UDP 信令分表，防单面泛洪跨面拒绝服务
	// 打洞通知的确认等待表：键 = 挑战 nonce 的十六进制串
	punchAcks map[string]chan struct{}
	// 打洞 ACK 等待表的创建时间：cleanupMemory 只清过期项，
	// 否则整体替换 map 会让在途 sendPunchReq 持有的 ch 永远收不到 ACK。
	punchAckAt map[string]time.Time
	rng        *rand.Rand
	closed     chan struct{}
	// 信令防重放：nonce → 首见时间（超窗口清理）
	replayMu    sync.Mutex
	replaySeen  map[string]time.Time
	replaySwept time.Time // 上次全表清理时刻（限频，避免高吞吐下每包全表扫）
	// 已授权连接结果报告：challenge → reporter/target 关联。
	connectAuthMu sync.Mutex
	connectAuth   map[string]*connectAuth

	fcPtr         atomic.Pointer[FileConfig] // 配置原子读：UDP 循环无锁读，保存时整指针替换
	cfg           Config                     // 命令行配置
	events        *eventLog
	webSrv        *http.Server
	trackerSrv    *http.Server // tracker-only 模式的 HTTP 服务（重启/关闭需一并释放）
	trackerMu     sync.Mutex   // trackerSrv 赋值（启动）与读取（cleanup）互斥
	tcpLn         net.Listener // TCP 观测端口（重启/关闭需一并释放）
	closeOnce     sync.Once    // Close 幂等（双重启/关闭并发不得双重 close）
	loginGuard    *loginGuard
	captcha       *captchaStore // 公开创建群组端点的人机校验（惰性初始化）
	captchaMu     sync.Mutex
	metrics       *metricsLog
	swarmRegistry *swarmRegistry
	connTotal     atomic.Uint64
	runID         string
	startedAt     time.Time
	lifetime      *lifetimeStats
	restart       atomic.Bool

	// 后台协程计数：Close 时要等在途处理退出，而不是“关完就返回”。
	// 只登记**常驻循环**（gc/metrics/cleanup/tcpObserve/serveAux/WS hub），
	// 不登记每包一次性的 handler：那些是短命的，等它们反而拖长关闭时间。
	bgWG    sync.WaitGroup
	closing atomic.Bool // 阻止关闭开始后再启动新循环（避免 Add/Wait 竞争）

	// 缓存的内存统计（由 sample() 更新，避免每次 API 请求触发 runtime.GC）
	memMu     sync.Mutex
	cachedMem cachedMemStats
	saveMu    sync.Mutex // 配置保存互斥：写盘+生效段串行化，防并发保存交错

	// 群组管理存储（SQLite）：群组实体 + 群组管理员凭据/会话。
	// 为 nil 表示不可用（数据库打不开），此时群组管理端点返回 503，
	// 但信令/tracker 必须照常工作。
	groupStoreMu sync.RWMutex
	groupDB      *groupstore.Store

	// 管理会话（系统管理员 + 群组管理员）。带作用域，持久化到同一 SQLite。
	sessMu    sync.RWMutex
	sessInit  bool
	sessions_ *sessionStore

	// WebSocket 实时通道（惰性初始化）。票据一次性、用后即焚。
	wsMu           sync.Mutex
	wsTicketStore  *wsTicketStore
	wsAdminHubInst *wsHub
	wsGroupHubInst *wsHub
}

type cachedMemStats struct {
	HeapAllocMB float64
	HeapInuseMB float64
	SysMB       float64
	Goroutines  int
	Updated     time.Time
}

// conf 当前配置快照（原子读）。
func (s *Server) conf() *FileConfig { return s.fcPtr.Load() }

// requestRestart 请求服务器重启（重新加载 config.json）。
func (s *Server) requestRestart() { s.restart.Store(true); s.Close() }

// Config 服务器配置（命令行入口）。
// ConfigPath 指向 config.json：不存在则自动创建默认配置；文件值与命令行值合并时命令行优先。
type Config struct {
	Port        int            // 主 UDP 端口（副端口 = Port+1；0 = 使用 config.json 或随机）
	IP2         string         // 可选第二 IP（用于全锥/受限锥区分）
	ConfigPath  string         // config.json 路径
	WebDisabled bool           // 测试用：禁用 Web 管理台
	Ready       func(port int) // 就绪回调（报告实际主端口）
	Instance    func(*Server)  // 实例回调（每次创建/重启后报告实例引用，可用于优雅停止）
	Logf        func(string, ...any)
}

// Run 启动并阻塞运行（内建 config.json 加载/创建、Web 管理台、重启监督）。
func Run(cfg Config) error {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.ConfigPath == "" {
		cfg.ConfigPath = "config.json"
	}
	lifetime := newLifetimeStats()
	for {
		// config.json：不存在则创建默认
		fc, created, err := LoadConfigFile(cfg.ConfigPath)
		if err != nil {
			return fmt.Errorf("config: %w", err)
		}
		if created {
			cfg.Logf("已生成默认配置文件 %s（Web 管理台默认密码 admin123，请尽快修改）", cfg.ConfigPath)
		}
		// 命令行显式值优先
		if cfg.Port > 0 {
			fc.Port = cfg.Port
		}
		if cfg.IP2 != "" {
			fc.IP2 = cfg.IP2
		}

		s := &Server{
			logf:        cfg.Logf,
			cfg:         cfg,
			devices:     make(map[uint32]*device),
			pubIdx:      make(map[string]uint32),
			addrIdx:     make(map[string]uint32),
			chalsByKey:  make(map[string]*challenge),
			idCount:     make(map[int]int),
			rl:          newRateLimiter(),
			webRL:       newRateLimiter(),
			punchAcks:   make(map[string]chan struct{}),
			punchAckAt:  make(map[string]time.Time),
			rng:         rand.New(rand.NewSource(time.Now().UnixNano())),
			closed:      make(chan struct{}),
			replaySeen:  make(map[string]time.Time),
			connectAuth: make(map[string]*connectAuth),
			events:      newLifetimeEventLog(fc.EventMax, lifetime.runID, &lifetime.eventSeq),
			loginGuard:  newLoginGuard(),

			metrics:       newMetricsLog(fc.MetricsMax),
			swarmRegistry: newSwarmRegistryWithCaps(fc.SwarmMaxFiles, fc.SwarmMaxChunks),
			startedAt:     lifetime.startedAt,
			runID:         lifetime.runID,

			lifetime: lifetime,
		}
		s.fcPtr.Store(fc)
		if cfg.Instance != nil {
			cfg.Instance(s)
		}
		if created {
			s.addEvent(Event{
				Kind: "system", Text: "首次运行，已创建默认配置",
				Status: "ready", Result: "config_created",
			})
		}

		restart, err := s.serve(fc)
		s.closeGroupStore()
		if err != nil {
			return err
		}
		if !restart {
			return nil
		}
		// 重启后旧管理会话一并失效：新实例是新 runID/新事件流，
		// 保留旧登录态会与管理台重启语义冲突（跨实例的幽灵会话）
		if ss := s.sessionsIfReady(); ss != nil {
			_ = ss.RevokeAll()
		}
		s.logf("正在按新配置重启 ...")
	}
}

// openGroupStore 惰性打开群组数据库（首次使用群组功能时才创建文件）。
//
// 为什么惰性而不是启动即打开：
//   - 不使用群组功能的部署不该凭空多出一个数据库文件与文件句柄；
//   - 服务器未正常 Close 时（如测试里 Run 在 goroutine 中），句柄会一直
//     占着文件，Windows 下导致目录无法清理。
//
// 路径优先级：配置 group_db > config.json 同目录 groups.db。
// 打开失败只告警不阻断：群组管理不可用是可接受的降级，信令必须照常工作。
func (s *Server) openGroupStore() *groupstore.Store {
	s.groupStoreMu.Lock()
	defer s.groupStoreMu.Unlock()
	if s.groupDB != nil {
		return s.groupDB
	}
	fc := s.conf()
	path := strings.TrimSpace(fc.GroupDB)
	if path == "" {
		dir := filepath.Dir(s.cfg.ConfigPath)
		if dir == "" || dir == "." {
			path = "groups.db"
		} else {
			path = filepath.Join(dir, "groups.db")
		}
	}
	st, err := groupstore.Open(path)
	if err != nil {
		s.logf("警告：群组数据库 %s 打开失败（降级为内存模式，群组管理数据不持久）: %v", path, err)
	}
	if st != nil && st.Memory() {
		s.logf("警告：群组存储运行在内存模式（%s），服务器重启后群组与管理员凭据全部丢失", path)
	}
	s.groupDB = st
	return st
}

// closeGroupStore 关闭群组数据库句柄。
//
// **只关句柄，不删文件**：库文件是长期运营数据（群组、双密码哈希、管理会话），
// 删掉它等于把全部群组与登录态清空。早期版本兼做"删除文件以便测试清理
// t.TempDir()"，结果是任何一次正常停止（SIGTERM、管理台重启、Run 返回）
// 都会永久丢失群组——把测试清理需求写进生产路径是不可接受的取舍。
//
// 测试侧要清理临时目录，自己 `os.RemoveAll(t.TempDir())`；t.TempDir 本身
// 就在 t.Cleanup 里删除，只需保证本函数在 Cleanup 里先跑（已按此顺序注册）。
func (s *Server) closeGroupStore() {
	s.groupStoreMu.Lock()
	st := s.groupDB
	s.groupDB = nil
	s.groupStoreMu.Unlock()
	if st != nil {
		_ = st.Close()
	}
}

// serve 绑定端口并运行，返回 restart=true 表示需要按新配置重启。
func (s *Server) serve(fc *FileConfig) (restart bool, err error) {

	// 上传清零周期锚点：本次运行从“当日 0 点”起算（累计上传本身在内存，重启即清零）
	ResetUploadCycleAnchor()
	// 手工编辑 config.json 开启安全开关但未填密钥：自动补生成并落盘
	if fc.ensureAPISecret() {
		s.fcPtr.Store(fc)
		if err := SaveConfigFile(s.cfg.ConfigPath, fc); err != nil {
			s.logf("警告：安全密钥自动生成后写盘失败: %v", err)
		} else {
			s.logf("信令安全已开启，已自动生成 API 密钥（客户端自动获取，无需配置）")
		}
	}

	// 双栈监听（IPv6 + IPv4 映射）；无 IPv6 栈时回退 udp4
	main, err := net.ListenUDP("udp", &net.UDPAddr{Port: fc.Port})
	if err != nil {
		main, err = net.ListenUDP("udp4", &net.UDPAddr{Port: fc.Port})
		if err != nil {
			return false, fmt.Errorf("listen :%d: %w", fc.Port, err)
		}
		s.logf("提示：本机无 IPv6 栈，仅监听 IPv4")
	}
	s.main = main
	if err := main.SetReadBuffer(4 << 20); err != nil {
		s.logf("警告: 设置 UDP 读缓冲失败: %v", err)
	}
	if err := main.SetWriteBuffer(1 << 20); err != nil {
		s.logf("警告: 设置 UDP 写缓冲失败: %v", err)
	}
	port := main.LocalAddr().(*net.UDPAddr).Port
	s.logf("信令服务器监听 UDP :%d（双栈 IPv4+IPv6，副端口 :%d 用于 NAT 检测）", port, port+1)

	// 存量群组迁移与准入安全网：必须在 Ready 之前完成，
	// 否则客户端可能在迁移写库前就来敲门。
	if n := s.migrateLegacyGroups(); n > 0 {
		s.addEvent(Event{
			Kind: "manage", Text: fmt.Sprintf("迁移 %d 个存量群组（来自 swarm_group_keys）", n),
			Status: "completed", Result: "groups_migrated", ActorAddr: "server",
		})
	}
	s.checkAdmissionSafety()

	s.addEvent(Event{
		Kind: "system", Text: fmt.Sprintf("服务器启动，端口 %d", port),
		Status: "ready", Result: "started", ActorAddr: "server",
	})
	if s.cfg.Ready != nil {
		s.cfg.Ready(port)
	}
	// 副端口/第二 IP 均用实际绑定端口（此前用 fc.Port：配置 port=0 随机端口时
	// 会去绑 0+1/0，NAT 检测与第二 IP 探测整体失效）
	if alt, err := net.ListenUDP("udp", &net.UDPAddr{Port: port + 1}); err == nil {
		s.alt = alt
	} else {
		s.logf("警告：副端口 :%d 绑定失败（%v），NAT 检测将不完整", port+1, err)
	}
	if fc.IP2 != "" {
		if ip := net.ParseIP(fc.IP2); ip != nil {
			if c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: port}); err == nil {
				s.altIP = c
				s.ip2 = ip.To4()
				s.logf("第二IP检测端口 %s:%d 已启用（可区分全锥/受限锥）", fc.IP2, port)
			} else {
				s.logf("警告：第二IP %s 绑定失败（%v）", fc.IP2, err)
			}
		} else {
			s.logf("警告：第二IP %s 不是合法 IPv4", fc.IP2)
		}
	}
	s.goBG(s.gcLoop)
	// Lifetime sampling is independent of the legacy metrics endpoint.
	s.goBG(s.metricsLoop)
	s.goBG(s.cleanupLoop)

	// Web 管理台
	if fc.WebEnabled && !s.cfg.WebDisabled {
		if err := s.startWeb(); err != nil {
			s.logf("警告：Web 管理台启动失败: %v", err)
		}
	} else {
		// 管理台未启动（配置 web_enabled:false 或 -web-disabled）时，
		// 仍提供 swarm tracker 端点——否则 P2P 下载无 tracker 可用。
		// 此前仅 -web-disabled 分支会启动 tracker，配置 web_enabled:false
		// 会静默禁用整个 P2P 下载功能。
		if err := s.startTrackerOnly(); err != nil {
			s.logf("警告：tracker 端口绑定失败: %v", err)
		}
	}
	// TCP 观测端口（TCP 回退候选）
	if fc.TCPObserve {
		if tcpLn, err := net.Listen("tcp", fmt.Sprintf(":%d", port)); err == nil {
			s.tcpLn = tcpLn
			s.goBG(func() { s.tcpObserveLoop(tcpLn) })
		} else {
			s.logf("警告：TCP 观测端口 :%d 绑定失败（%v）", port, err)
		}
	}

	if s.alt != nil {
		s.goBG(func() { s.serveAuxUDP(s.alt) })
	}
	if s.altIP != nil {
		s.goBG(func() { s.serveAuxUDP(s.altIP) })
	}

	buf := make([]byte, 65535)
	errBackoff := 0 // 持续读错误退避：socket 异常被外部关闭但 closed 未关时防 100% 忙旋
	for {
		n, addr, err := s.main.ReadFromUDP(buf)
		if err != nil {
			if s.restart.Load() {
				s.cleanup()
				return true, nil
			}
			select {
			case <-s.closed:
				return false, nil
			default:
			}
			errBackoff++
			if errBackoff > 100 { // 持续失败 100 次：10ms 退避，避免空转烧 CPU
				time.Sleep(10 * time.Millisecond)
			}
			continue
		}
		errBackoff = 0
		s.handle(buf[:n], addr, s.main)
	}
}

func (s *Server) serveAuxUDP(conn *net.UDPConn) {
	buf := make([]byte, 65535)
	errBackoff := 0
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-s.closed:
				return
			default:
			}
			errBackoff++
			if errBackoff > 100 {
				time.Sleep(10 * time.Millisecond)
			}
			continue
		}
		errBackoff = 0
		s.handle(buf[:n], addr, conn)
	}
}

// stale=true 表示时间戳超出窗口（而非 nonce 重放）：调用方应下发安全参数
// （含服务器时间），客户端自动校时后重试；nonce 重放则静默丢弃。
func (s *Server) replayOK(ts int64, nonce []byte) (ok, stale bool) {
	win := time.Duration(s.conf().SigReplayMin) * time.Minute
	if win <= 0 {
		win = 1440 * time.Minute
	}
	now := time.Now()
	if ts <= 0 || now.Sub(time.Unix(ts, 0)) > win || time.Unix(ts, 0).Sub(now) > win {
		return false, true // 时间戳超出窗口
	}
	key := string(nonce)
	s.replayMu.Lock()
	defer s.replayMu.Unlock()
	if _, dup := s.replaySeen[key]; dup {
		return false, false
	}
	// 惰性清理过期 nonce，限频：>4096 时每秒至多全表扫一次
	//（此前每包全表扫，高吞吐下是数万条 × 每包的纯浪费）。
	if len(s.replaySeen) > 4096 && now.Sub(s.replaySwept) >= time.Second {
		s.replaySwept = now
		cutoff := now.Add(-win)
		for k, t0 := range s.replaySeen {
			if t0.Before(cutoff) {
				delete(s.replaySeen, k)
			}
		}
	}
	// 硬上限：清理后仍满则拒收新 nonce（该包按重放处理）且【不插入】。
	// 必须先判满再插入——此前先插入后判限，超限后惰性清理永不可达：
	// map 每包 +1 无界增长，同时所有新包被当重放丢弃，一次泛洪即可
	// 永久打瘫信令。HMAC+限速仍兜底。
	if len(s.replaySeen) >= maxReplaySeen {
		return false, false
	}
	s.replaySeen[key] = now
	return true, false
}

// maxReplaySeen 防重放 nonce 表硬上限（超限拒收，防内存耗尽）。
const maxReplaySeen = 65536

// 连接挑战 / 授权表的硬上限（超限拒发新挑战，fail-closed）。
//
// 为什么需要：两者都有 3 分钟 TTL 与 30 秒 GC，看似"自然回收"，但 TTL 是**时间**上限
// 而非**容量**上限——多源 IP 泛洪（每 IP 120/min）可在清理周期内堆出任意多条，
// 每条约 200B，十万条就是 20MB，且 GC 前堆得越多、单次 GC 越久（持 s.mu）。
// 与 replaySeen / uploadStats / rateLimiter 保持同一策略：有界 + 满则拒绝。
//
// 取值依据：正常同时在建的连接是"活跃设备数"量级（max_devices 默认 1000），
// 65536 给了 60 倍余量，同时把最坏内存钉在 ~13MB。
const (
	maxChallenges   = 65536
	maxConnectAuths = 65536
)

// metricsLoop 按配置的采样间隔采集在线/注册/连接指标与 P2P 统计样本。
// 间隔与开关动态生效（无需重启）：关闭指标采样或采样间隔修改即时生效。
func (s *Server) metricsLoop() {
	s.sample()
	for {
		interval := time.Duration(s.conf().MetricsInterval) * time.Minute
		if interval <= 0 {
			interval = time.Minute
		}
		t := time.NewTimer(interval)
		select {
		case <-t.C:
			s.sample()
		case <-s.closed:
			t.Stop()
			return
		}
	}
}

func (s *Server) sample() {
	if s.lifetime == nil {
		return
	}
	now := time.Now()
	// 内存统计缓存与指标采样开关解耦：管理台 overview 依赖此缓存，若随采样关闭
	// 而停止更新，内存/协程数会冻结在关闭前的旧值（或零值）。
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	s.memMu.Lock()
	s.cachedMem = cachedMemStats{
		HeapAllocMB: float64(ms.HeapAlloc) / 1024 / 1024,
		HeapInuseMB: float64(ms.HeapInuse) / 1024 / 1024,
		SysMB:       float64(ms.Sys) / 1024 / 1024,
		Goroutines:  runtime.NumGoroutine(),
		Updated:     now,
	}
	s.memMu.Unlock()
	if !s.conf().MetricsEnabled {
		// 指标采样关闭时既不记录 legacy 指标也不记录 P2P 统计样本。
		return
	}
	s.metrics.SetMax(s.conf().MetricsMax)
	s.lifetime.SetMax(s.conf().MetricsMax)
	up, down := s.swarmRegistry.totals()
	s.mu.Lock()
	online, registered := 0, len(s.devices)
	for _, d := range s.devices {
		if d.addr != nil && time.Since(d.lastSeen) <= offlineAfter {
			online++
		}
	}
	s.mu.Unlock()
	if s.metrics != nil {
		s.metrics.add(MetricSample{
			Time:       now.Format(time.RFC3339),
			Online:     online,
			Registered: registered,
			ConnTotal:  s.connTotal.Load(),
			SwarmUp:    up,
			SwarmDown:  down,
			MemMB:      float64(ms.HeapInuse) / 1024 / 1024,
			Goroutines: runtime.NumGoroutine(),
		})
	}
	s.lifetime.addSample(s.lifetime.currentSample(now))
}

// tcpObserveLoop 接收客户端 TCP 观测拨入：4 字节设备 ID，记录其公网 TCP 映射。
func (s *Server) tcpObserveLoop(ln net.Listener) {
	errBackoff := 0 // 持续 Accept 错误退避（fd 耗尽等）：不退避则 100% CPU 忙旋
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-s.closed:
				return
			default:
			}
			errBackoff++
			if errBackoff > 100 {
				time.Sleep(10 * time.Millisecond)
			}
			continue
		}
		errBackoff = 0
		go func(c net.Conn) {
			defer func() { _ = c.Close() }()
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			var buf [4]byte
			if err := readFull(c, buf[:]); err != nil {
				return
			}
			id := binary.LittleEndian.Uint32(buf[:])
			ta, _ := c.RemoteAddr().(*net.TCPAddr)
			if ta == nil {
				return
			}
			s.mu.Lock()
			if d := s.devices[id]; d != nil {
				// 仅接受与该设备当前 UDP 观测地址同 IP 的上报：观测端口无认证，
				// 否则任何人发 4 字节 ID 即可污染任意设备的 TCP 公网候选
				if d.addr != nil && d.addr.IP.Equal(ta.IP) {
					d.tcpAddr = ta
				}
			}
			s.mu.Unlock()
		}(conn)
	}
}

// sameUDPAddr 比较 UDP 地址的 IP 与端口（不比较字符串呈现形态）：
// IPv6 存在多种等价呈现（[::ffff:1.2.3.4] 与 1.2.3.4 等），字符串比较会
// 误判不一致，PUNCH_ACK 被静默丢弃、打洞空跑至超时。
func sameUDPAddr(a *net.UDPAddr, b string) bool {
	if a == nil || b == "" {
		return false
	}
	host, portStr, err := net.SplitHostPort(b)
	if err != nil {
		return false
	}
	// 链路本地 IPv6 带 zone（fe80::1%eth0）：ParseIP 不接受，剥掉后比较
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	bip := net.ParseIP(host)
	if bip == nil {
		return false
	}
	bport, err := strconv.Atoi(portStr)
	if err != nil {
		return false
	}
	return a.Port == bport && a.IP.Equal(bip)
}

func readFull(c net.Conn, buf []byte) error {
	n := 0
	for n < len(buf) {
		k, err := c.Read(buf[n:])
		n += k
		if err != nil {
			return err
		}
	}
	return nil
}

// cleanup 内部清理（重启前调用）。
//
// 所有字段都做 nil 检查：本方法在“只构造了部分字段的实例”上也会被调用
// （测试的最小 Server、以及 serve 在绑定端口前失败就 Close 的路径）。
// 之前 s.main 直接解引用，后者会 panic 在关闭路径上——最不该崩的地方。
func (s *Server) cleanup() {
	if s.main != nil {
		_ = s.main.Close()
	}
	if s.alt != nil {
		_ = s.alt.Close()
	}
	if s.altIP != nil {
		_ = s.altIP.Close()
	}
	if s.webSrv != nil {
		_ = s.webSrv.Close()
	}
	s.trackerMu.Lock()
	ts := s.trackerSrv
	s.trackerSrv = nil
	s.trackerMu.Unlock()
	if ts != nil {
		_ = ts.Close() // 此前泄漏：重启后旧 tracker 一直占用 web 端口
	}
	if s.tcpLn != nil {
		_ = s.tcpLn.Close() // 此前泄漏：旧 TCP 观测 listener 常驻
	}
}

// Close 停止服务器（关闭全部监听与管理台）。
// goBG 启动一个需要被 Close 等待的常驻循环。
//
// 已经进入关闭流程时直接不启动：否则 WaitGroup 可能在 Wait 已返回后
// 收到 Add，产生"关闭完成但协程还在跑"的漏网。
func (s *Server) goBG(fn func()) {
	if s.closing.Load() {
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		fn()
	}()
}

func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.closing.Store(true)
		close(s.closed)
		// 先断开 WS（它们阻塞在 ReadMessage 上，不主动关会被遗留到进程退出）
		s.closeWSHubs()
		// 物理关停所有监听：UDP/TCP 的读循环靠这句退出（它们阻塞在
		// ReadFromUDP/Accept 上，仅靠 closed 通道叫不醒）。
		s.cleanup()
		// 等常驻循环真正退出，而不是"关完就返回"。
		//
		// 为什么需要：Close 返回后调用方可能立刻释放端口/删临时目录/退出进程。
		// 不等的话，gcLoop 可能还在往已关闭的 groupDB 写（关库后查询报
		// ErrClosed），或者 tcpObserveLoop 还在 Accept 已关闭的 listener 上。
		// 超时兜底：某个循环若卡在慢 I/O 上，不能把整个关闭流程无限拖住。
		s.waitBackground(closeWaitTimeout)
		s.closeGroupStore()
	})
}

// closeWaitTimeout 等后台循环退出的上限。
//
// 取 3s：远小于任何合理的进程退出预算（systemd 默认 90s、容器的 10s），
// 又足够让一次在途的 SQLite 写入落盘。超时只是兜底，正常路径是立即返回。
const closeWaitTimeout = 3 * time.Second

// waitBackground 等后台循环退出，最多等 d。
func (s *Server) waitBackground(d time.Duration) {
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		s.logf("警告：关闭超时（%s），仍有后台循环未退出", d)
	}
}

// ---------- 存取 ----------

// hexEnc/hexDec 字节的 hex 编解码（此前误名 b64e/b64d，实为 hex 而非 base64）。
func hexEnc(b []byte) string { return hexEncodeBytes(b) }

func hexEncodeBytes(b []byte) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = hexDigits[v>>4]
		out[i*2+1] = hexDigits[v&0xf]
	}
	return string(out)
}

func hexDec(s string) []byte {
	out := make([]byte, len(s)/2)
	for i := 0; i+1 < len(s); i += 2 {
		hi := hexIndex(s[i])
		lo := hexIndex(s[i+1])
		out[i/2] = byte(hi<<4 | lo)
	}
	return out
}

func hexIndex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return 0
}

// idDigits 十进制位数。
func idDigits(id uint32) int {
	n := 1
	for id >= 10 {
		id /= 10
		n++
	}
	return n
}

// allocID 分配设备 ID：4~8 位数字，当前长度段占用超 80% 时自动升级到下一长度。
// 低段优先 ⇒ 设备少时 ID 短（4 位），规模增长后自然变长。
// protoAllowed 判定对端协议版本是否达到门槛。min == 0 表示不校验。
func protoAllowed(peer, min uint32) bool { return peer >= min }

// protoRejectMsg 版本拒绝的统一文案。
//
// 必须带两个数字：用户/运维第一眼要能回答"我差多少"。
// 此前 min_ver_msg 是纯静态字符串（默认"版本号过低，请升级到最新版本。"），
// 不含任何数字——被拒的人既不知道要求是什么，也不知道自己是什么版本，
// 只能去翻服务端配置。
//
// prefix（服务器配置 min_ver_msg）非空时**作为前缀**拼在数字句之前：
// 这样历史配置不失效（运营可以写"请升级到 v1.2 以上："），
// 而数字句始终存在，格式始终一致。
func protoRejectMsg(peer, min uint32, prefix string) string {
	return fmt.Sprintf("%s版本过低，最低接入通信协议的版本是:%d，当前通信协议版本是:%d",
		prefix, min, peer)
}

// deriveID 从公钥确定性派生设备 ID：h = SHA256(pub || n)，映射进当前位段；
// 段占用 ≥80% 升位；派生撞车（n 递增）重试。同公钥重启前后得到同一 ID。
// 注意：调用方（onRegister）已持有 s.mu，本函数不加锁。
func (s *Server) deriveID(pub []byte) uint32 {
	for L := 4; L <= 8; L++ {
		lo := uint32(1)
		for i := 1; i < L; i++ {
			lo *= 10
		}
		hi := lo*10 - 1
		capacity := int(hi - lo + 1)
		if s.idCount[L]*5 >= capacity*4 && L < 8 {
			continue
		}
		for n := 0; n < 65536; n++ {
			h := sha256.Sum256(append(append([]byte(nil), pub...), byte(n), byte(n>>8)))
			id := lo + binary.BigEndian.Uint32(h[:4])%(hi-lo+1)
			if d, taken := s.devices[id]; !taken {
				s.idCount[L]++
				return id
			} else if d.rec.Pub == hexEnc(pub) {
				return id
			}
		}
	}
	return s.allocID() // 极端兜底
}

func (s *Server) allocID() uint32 {
	for L := 4; L <= 8; L++ {
		lo := uint32(1)
		for i := 1; i < L; i++ {
			lo *= 10
		}
		hi := lo*10 - 1
		capacity := int(hi - lo + 1)
		if s.idCount[L]*5 >= capacity*4 { // 占用 ≥80%，跳到下一段
			continue
		}
		for t := 0; t < 64; t++ {
			id := lo + s.rng.Uint32()%(hi-lo+1)
			if _, taken := s.devices[id]; !taken {
				s.idCount[L]++
				return id
			}
		}
	}
	// 全段占满兜底：9 位（与旧版 ID 兼容）
	for {
		id := s.rng.Uint32()%900000000 + 100000000
		if _, taken := s.devices[id]; !taken {
			return id
		}
	}
}

// ---------- 收包处理 ----------

func (s *Server) handle(b []byte, addr *net.UDPAddr, from *net.UDPConn) {
	// handler panic 兜底：UDP 读循环没有 net/http 的 per-request recover，
	// 任一 handler panic 会直接终止整个服务器进程（wire 解码虽有边界
	// 检查，这里保留最后一道防线）。
	defer func() {
		if r := recover(); r != nil {
			s.logf("严重: 信令处理 panic（已拦截，进程存活）: %v @ %s", r, addr)
			s.addEvent(Event{Kind: "system",
				Text:   fmt.Sprintf("信令处理 panic（已拦截）: %v", r),
				Result: "panic_recovered", ActorAddr: addr.String()})
		}
	}()
	typ, err := wire.ParseHeader(b)
	if err != nil || typ != wire.TypeSignaling {
		return
	}
	sf, err := wire.UnmarshalSignStrict(b[wire.HeaderSz:])
	if err != nil {
		return
	}
	// 按 (来源IP, 消息类别) 限流在前：未认证的垃圾/伪造包不得触发 SEC 应答、
	// 验签与状态写入——否则构成 UDP 反射放大（SEC 应答 ~100B vs 请求 12B）
	// 且完全绕过限流。
	if !s.allowRate(sf.Type, addr) {
		return // 超限静默丢弃
	}
	// 信令安全（可分别开关）：防篡改=HMAC 信封校验；防重放=时间窗+nonce 去重（依赖信封）。
	// 任一开关开启时客户端必须携带信封，否则下发安全参数（SEC:密钥|窗口|服务器时间），
	// 合法客户端自动设置并重试（对用户无感）。注意：密钥可被主动探测获取，
	// 防篡改强度限于“防盲改”；防重放仍完全有效。
	if s.conf().SecurityOn() {
		clean, ts, nonce, oerr := wire.OpenSign(sf.Payload, s.conf().APISecret)
		if oerr != nil {
			s.logf("信令安全: %s 未携带合法信封，已下发安全参数", addr)
			s.respond(from, sf, sf.Type+1, s.secErrPayload(), addr)
			return
		}
		if s.conf().SigReplay {
			if ok, stale := s.replayOK(ts, nonce); !ok {
				if stale {
					// 时间戳超出窗口（多为客户端时钟偏差）：下发安全参数含服务器时间，
					// 客户端自动校时并重试；nonce 重放则静默丢弃
					s.respond(from, sf, sf.Type+1, s.secErrPayload(), addr)
				}
				return
			}
		}
		sf.Payload = clean
	}
	switch sf.Type {
	case wire.SigRegisterReq:
		s.onRegister(sf, addr, from)
	case wire.SigLoginReq:
		s.onLogin(sf, addr, from)
	case wire.SigHeartbeatReq:
		s.onHeartbeat(sf, addr, from)
	case wire.SigNatTestReq:
		s.onNatTest(sf, addr, from)
	case wire.SigConnectChalReq:
		s.onConnectChal(sf, addr, from)
	case wire.SigConnectReq:
		s.onConnectReq(sf, addr, from)
	case wire.SigPunchAck:
		// 应答端确认：以挑战 nonce 关联，严格要求固定 16 字节。
		r := wire.NewRd(sf.Payload)
		nonce := r.Raw(16)
		if r.Err() != nil || len(nonce) != 16 || r.Remaining() != 0 {
			return
		}
		key := string(nonce)
		s.connectAuthMu.Lock()
		auth := s.connectAuth[key]
		// 过期授权不再接受确认（与 ConnectReport 路径的 expire 检查一致）
		if auth != nil && time.Now().After(auth.expire) {
			auth = nil
		}
		s.connectAuthMu.Unlock()
		if auth == nil || !sameUDPAddr(addr, auth.targetAddr) {
			return
		}
		s.notifyPunchAck(key)
		// PUNCH_ACK 是打洞过程内部确认，不产生前端事件噪声。

	case wire.SigConnectReportReq:
		s.onConnectReport(sf, addr, from)
	default:
	}

}

func (s *Server) respond(from *net.UDPConn, req *wire.SignFrame, typ uint16, payload []byte, addr *net.UDPAddr) {
	rsp := wire.SignFrame{ReqID: req.ReqID, Type: typ, Payload: payload}
	pkt := make([]byte, 0, wire.HeaderSz+wire.SignFrameHdr+len(payload))
	pkt = pkt[:wire.HeaderSz]
	wire.PutHeader(pkt, wire.TypeSignaling)
	pkt = append(pkt, wire.MarshalSign(&rsp, nil)...)
	if _, err := from.WriteToUDP(pkt, addr); err != nil {
		s.logf("信令响应发送失败: type=%d addr=%s err=%v", typ, addr, err)
	}
}

func errPayload(msg string) []byte { return wire.NewBuf(4).Str(msg).Bytes() }

// secErrPayload 安全参数下发应答："SEC:密钥|时间窗(分)|服务器Unix秒"。
// 客户端收到后自动设置密钥、校正时钟偏移并立即重试（全程无感）。
func (s *Server) secErrPayload() []byte {
	return errPayload(fmt.Sprintf("SEC:%s|%d|%d", s.conf().APISecret, s.conf().SigReplayMin, time.Now().Unix()))
}

// allowRate 各类信令的每 IP 限流阈值（固定窗口 60s）。
func (s *Server) allowRate(typ uint16, addr *net.UDPAddr) bool {
	if addr == nil || addr.IP == nil {
		return false
	}
	// IPv4-mapped IPv6 归一化：双栈监听下同一客户端可能以两种形态出现
	ip := addr.IP.To4()
	if ip == nil {
		ip = addr.IP
	}
	key := ip.String()
	var limit int
	switch typ {
	case wire.SigRegisterReq:
		limit = 60 // 注册写盘需保护（同一 NAT 后多节点共享 IP 计数）
	case wire.SigLoginReq:
		limit = 120
	case wire.SigConnectChalReq, wire.SigConnectReq, wire.SigConnectReportReq:
		limit = 120 // 防在线爆破 KEY/连接报告
	case wire.SigNatTestReq, wire.SigPunchAck:
		limit = 300

	default:
		limit = 300 // 未知/伪造类别：默认限值，防绕过限流（如 SEC 应答放大）
	}
	return s.rl.allow(key+"|"+fmt.Sprint(typ), limit, time.Minute)
}

// ---------- 注册 ----------

// maxRegisterField 注册包单个文本字段（设备名/KEY/os/arch/version）的长度上限。
const maxRegisterField = 128

func (s *Server) onRegister(sf *wire.SignFrame, addr *net.UDPAddr, from *net.UDPConn) {
	r := wire.NewRd(sf.Payload)
	pub := r.Raw(32)
	salt := r.Raw(16)
	keyHash := r.Raw(32)
	name := r.Str()
	keyPlain := r.Str() // 明文 KEY：管理台展示/复制连接用（协议字段，签名覆盖）
	// API 版本：客户端注册时上报协议版本，低于 MinAPIVer 拒绝
	apiVer := uint32(0)
	if r.Err() == nil && r.Remaining() >= 4 {
		apiVer = r.U32()
	}
	osName, arch, version := "", "", ""
	if r.Err() == nil && r.Remaining() > 0 {
		osName = r.Str()
		arch = r.Str()
		version = r.Str()
	}
	// 尾部 Ed25519 注册签名（secure.RegisterSig）：强制校验，防冒用公钥覆盖 KeyHash
	regSig := []byte(nil)
	if r.Err() == nil && r.Remaining() > 0 {
		regSig = r.Raw(64)
	}
	if r.Err() != nil || r.Remaining() != 0 || len(pub) != 32 || len(salt) != 16 || len(keyHash) != 32 {
		s.respond(from, sf, wire.SigRegisterRsp, errPayload("bad register payload"), addr)
		return
	}
	// 注册包文本字段长度上限：签名覆盖这些字段（不可截断，只能拒绝）。
	// 无上限时单包可携带 ~64KB 文本原样入库，被用来撑大 devices/事件环内存。
	if len(name) > maxRegisterField || len(keyPlain) > maxRegisterField ||
		len(osName) > maxRegisterField || len(arch) > maxRegisterField || len(version) > maxRegisterField {
		s.respond(from, sf, wire.SigRegisterRsp, errPayload("register field too long"), addr)
		return
	}
	// 版本门槛：低于 min_api_version 直接拒绝注册。
	// 客户端把 errPayload 里的文案原样透传给最终用户，因此文案必须自带数字。
	if min := s.conf().MinAPIVer; !protoAllowed(apiVer, min) {
		s.logf("注册拒绝: 协议版本过低（客户端 %d < 最低 %d）", apiVer, min)
		s.respond(from, sf, wire.SigRegisterRsp,
			errPayload(protoRejectMsg(apiVer, min, s.conf().MinVerMsg)), addr)
		return
	}
	if len(regSig) != 64 || !secure.VerifyRegisterSig(pub, salt, keyHash, name, keyPlain, regSig) {
		s.respond(from, sf, wire.SigRegisterRsp, errPayload("bad register signature"), addr)
		return
	}
	s.mu.Lock()
	pubKey := hexEnc(pub)
	existingID, known := s.pubIdx[pubKey]
	existing := (*device)(nil)
	if known {
		existing = s.devices[existingID]
		if existing == nil { // 索引悬垂（设备被删除）：清理
			delete(s.pubIdx, pubKey)
			known = false
		}
	}
	if !known && s.conf().MaxDevices > 0 && len(s.devices) >= s.conf().MaxDevices {
		s.mu.Unlock()
		s.logf("注册拒绝: 设备数已达上限 %d", s.conf().MaxDevices)
		s.respond(from, sf, wire.SigRegisterRsp, errPayload("server full"), addr)
		return
	}
	// 同公钥重复注册：复用原 ID（签名已强制校验，私钥持有权已证明）
	var id uint32
	if existing != nil {
		// 幂等重注册（同公钥）：只刷新记录，不发“注册”事件——
		// 客户端每 60s 探活重注册，逐次发事件会刷屏
		id = existing.rec.ID
		existing.rec.Salt = hexEnc(salt)
		existing.rec.KeyHash = hexEnc(keyHash)
		existing.rec.Name = name
		existing.rec.OS = osName
		existing.rec.Arch = arch
		existing.rec.Version = version
		if keyPlain != "" {
			existing.rec.Key = keyPlain // 换 KEY（RotateKey）后同步刷新展示用明文
		}
	} else {
		// 新公钥：ID 从公钥哈希确定性派生（而非随机）——服务器重启内存清空后，
		// 同一设备（同公钥）重新注册仍能取回同一 ID，身份跨重启稳定
		id = s.deriveID(pub)
		s.devices[id] = &device{rec: DeviceRecord{
			ID: id, Salt: hexEnc(salt), KeyHash: hexEnc(keyHash), Pub: hexEnc(pub),
			Name: name, Key: keyPlain, OS: osName, Arch: arch, Version: version, Created: time.Now(),
		}}
		s.pubIdx[pubKey] = id
	}
	s.mu.Unlock()
	s.logf("注册: ID=%d 名称=%q 来自 %s", id, name, addr)
	if existing == nil {
		s.addEvent(Event{
			Kind: "register", Text: fmt.Sprintf("注册: ID=%d 名称=%q 来自 %s", id, name, addr),
			Status: "accepted", Result: "registered", ActorID: id, ActorName: name, ActorAddr: addr.String(),
			OS: osName, Arch: arch, Version: version,
		})
	}
	s.respond(from, sf, wire.SigRegisterRsp, wire.NewBuf(8).Str("").U32(id).Bytes(), addr)
}

// ---------- 登录 ----------

func (s *Server) onLogin(sf *wire.SignFrame, addr *net.UDPAddr, from *net.UDPConn) {
	r := wire.NewRd(sf.Payload)
	id := r.U32()
	ts := r.U64()
	sig := append([]byte(nil), r.Raw(64)...)
	nat := r.U8()
	cands, candErr := decodeCandsStrict(r)
	if candErr != nil || r.Err() != nil || r.Remaining() != 0 {
		s.respond(from, sf, wire.SigLoginRsp, errPayload("bad login payload"), addr)
		return
	}
	s.mu.Lock()
	d := s.devices[id]
	if d == nil {
		s.mu.Unlock()
		s.respond(from, sf, wire.SigLoginRsp, errPayload("unknown id"), addr)
		return
	}
	pub := hexDec(d.rec.Pub)
	s.mu.Unlock()
	if !secure.VerifyLoginSig(pub, id, ts, sig) {
		s.respond(from, sf, wire.SigLoginRsp, errPayload("bad signature"), addr)
		return
	}
	if diff := time.Now().Unix() - int64(ts); diff > 120 || diff < -120 {
		// 登录签名时间戳偏差（客户端时钟不准）。安全模式开启时以 SEC:- 下发服务器时间
		//（"-" 表示密钥不变），客户端自动校时并重试；普通模式维持原错误文案以兼容旧客户端。
		if s.conf().SecurityOn() {
			s.respond(from, sf, wire.SigLoginRsp, errPayload("SEC:-|0|"+fmt.Sprint(time.Now().Unix())), addr)
		} else {
			s.respond(from, sf, wire.SigLoginRsp, errPayload("bad timestamp"), addr)
		}
		return
	}
	s.mu.Lock()
	if d.banned {
		// 已封禁：拒绝上线（否则 kick 后立即重新登录即绕过封禁）
		s.mu.Unlock()
		s.respond(from, sf, wire.SigLoginRsp, errPayload("banned"), addr)
		return
	}
	wasOnline := d.addr != nil && time.Since(d.lastSeen) <= offlineAfter
	if d.addr == nil || !d.addr.IP.Equal(addr.IP) || d.addr.Port != addr.Port {
		d.tcpAddr = nil
	}
	s.setAddrIdx(d, id, addr) // 地址迁移时维护 O(1) 索引
	d.addr = addr
	d.lastSeen = time.Now()
	d.nat = nat
	d.cands = cands
	name := d.rec.Name // 持锁拷贝：锁外事件构造不得直接读共享字段（与重注册并发写构成 race）
	s.mu.Unlock()
	s.logf("上线: ID=%d 来自 %s NAT=%s", id, addr, wire.NATName(nat))
	if !wasOnline { // 已在线期间的心跳式重登录不再刷“上线”事件
		s.addEvent(Event{
			Kind: "login", Text: fmt.Sprintf("上线: ID=%d 来自 %s", id, addr),
			Status: "online", Result: "accepted", ActorID: id, ActorName: name, ActorAddr: addr.String(),
		})

	}
	w := wire.NewBuf(32).Str("")
	w.Addr(addr)
	if s.ip2 != nil {
		w.U8(1).Raw(s.ip2)
	} else {
		w.U8(0).Raw(net.IPv4zero.To4())
	}
	s.respond(from, sf, wire.SigLoginRsp, w.Bytes(), addr)
}

// ---------- 心跳 ----------

func (s *Server) onHeartbeat(sf *wire.SignFrame, addr *net.UDPAddr, from *net.UDPConn) {
	r := wire.NewRd(sf.Payload)
	id := r.U32()
	ts := r.U64()
	nat := r.U8()
	sig := append([]byte(nil), r.Raw(64)...)
	var cands []wire.Cand
	if r.Remaining() > 0 {
		var err error
		cands, err = decodeCandsStrict(r)
		if err != nil {
			return
		}
	}
	if r.Err() != nil || r.Remaining() != 0 {
		return
	}
	// 锁内只取公钥，验签在锁外（ed25519 验签 ~50-100µs，全局锁内串行会拖慢全部信令）
	s.mu.Lock()
	d := s.devices[id]
	var pub []byte
	banned := false
	if d != nil {
		pub = hexDec(d.rec.Pub)
		banned = d.banned
	}
	s.mu.Unlock()
	if d == nil {
		s.respond(from, sf, wire.SigHeartbeatRsp, errPayload("unknown id"), addr)
		return
	}
	if banned {
		s.respond(from, sf, wire.SigHeartbeatRsp, errPayload("banned"), addr)
		return
	}
	if !secure.VerifyBeatSig(pub, id, ts, sig) {
		s.respond(from, sf, wire.SigHeartbeatRsp, errPayload("bad signature"), addr)
		return
	}
	if diff := time.Now().Unix() - int64(ts); diff > 120 || diff < -120 {
		s.respond(from, sf, wire.SigHeartbeatRsp, errPayload("bad timestamp"), addr)
		return
	}
	// 签名有效：无条件刷新（服务器重启后 addr 为空、客户端换网络端口均可迁移）。
	// 设备可能已被删除——重查后再写，避免写悬垂对象。
	s.mu.Lock()
	if cur := s.devices[id]; cur != nil {
		s.setAddrIdx(cur, id, addr) // 地址迁移时维护 O(1) 索引
		cur.addr = addr
		cur.lastSeen = time.Now()
		cur.nat = nat
		if len(cands) > 0 {
			cur.cands = cands
		}
		if cur.tcpAddr != nil && (!cur.tcpAddr.IP.Equal(addr.IP) || cur.tcpAddr.Port != addr.Port) {
			cur.tcpAddr = nil
		}
	}
	s.mu.Unlock()
	s.respond(from, sf, wire.SigHeartbeatRsp, errPayload(""), addr)
}

// ---------- NAT 检测辅助 ----------

func observedPayload(sub byte, addr *net.UDPAddr, errMsg string) []byte {
	w := wire.NewBuf(40).U8(sub)
	w.Addr(addr)
	w.Str(errMsg)
	return w.Bytes()
}

func (s *Server) onNatTest(sf *wire.SignFrame, addr *net.UDPAddr, from *net.UDPConn) {
	r := wire.NewRd(sf.Payload)
	sub := r.U8()
	switch sub {
	case wire.NatSubNormal, wire.NatSubAltPortProbe:
		s.respond(from, sf, wire.SigNatTestRsp, observedPayload(sub, addr, ""), addr)
	case wire.NatSubAltPort:
		if s.alt == nil {
			s.respond(from, sf, wire.SigNatTestRsp, observedPayload(sub, addr, "server has no alt port"), addr)
			return
		}
		s.respond(s.alt, sf, wire.SigNatTestRsp, observedPayload(sub, addr, ""), addr)
	case wire.NatSubAltIP:
		if s.altIP == nil {
			s.respond(from, sf, wire.SigNatTestRsp, observedPayload(sub, addr, "server has no second ip"), addr)
			return
		}
		s.respond(s.altIP, sf, wire.SigNatTestRsp, observedPayload(sub, addr, ""), addr)
	default:
		s.respond(from, sf, wire.SigNatTestRsp, observedPayload(sub, addr, "bad sub"), addr)
	}
}

// ---------- 连接协调 ----------

func (s *Server) onConnectChal(sf *wire.SignFrame, addr *net.UDPAddr, from *net.UDPConn) {
	r := wire.NewRd(sf.Payload)
	targetID := r.U32()
	if r.Err() != nil || r.Remaining() != 0 {
		s.respond(from, sf, wire.SigConnectChalRsp, errPayload("bad challenge payload"), addr)
		return
	}
	s.mu.Lock()
	d := s.devices[targetID]
	if d == nil || d.addr == nil || time.Since(d.lastSeen) > offlineAfter {
		s.mu.Unlock()
		msg := "target not found"
		if d != nil {
			msg = "target offline"
		}
		s.respond(from, sf, wire.SigConnectChalRsp,
			wire.NewBuf(8).U8(0).Raw(make([]byte, 32)).Str(msg).Bytes(), addr)
		return
	}
	nonce := secure.RandomBytes(16)
	reporterID := uint32(0)
	if reporter := s.lookupByAddrLocked(addr); reporter != nil {
		reporterID = reporter.rec.ID
	}
	// 容量上限：先判满再插入（顺序不可颠倒——先插入后判限会让清理永不可达）。
	// 满时返回明确错误而不是静默丢弃，否则客户端只会看到"连接超时"。
	if len(s.chalsByKey) >= maxChallenges {
		s.mu.Unlock()
		s.respond(from, sf, wire.SigConnectChalRsp,
			wire.NewBuf(8).U8(0).Raw(make([]byte, 32)).Str("server busy: too many pending challenges").Bytes(), addr)
		return
	}
	ch := &challenge{reporterID: reporterID, targetID: targetID, expire: time.Now().Add(chalTTL)}

	s.chalsByKey[string(nonce)] = ch
	salt := hexDec(d.rec.Salt)
	s.mu.Unlock()
	w := wire.NewBuf(40).U8(1).Raw(salt).Raw(nonce).Str("")
	s.respond(from, sf, wire.SigConnectChalRsp, w.Bytes(), addr)
}

func (s *Server) onConnectReq(sf *wire.SignFrame, addr *net.UDPAddr, from *net.UDPConn) {
	r := wire.NewRd(sf.Payload)
	targetID := r.U32()
	proof := append([]byte(nil), r.Raw(32)...)
	nonce := append([]byte(nil), r.Raw(16)...)
	challenge := append([]byte(nil), r.Raw(16)...)
	isSwarm := false
	if r.Err() == nil && r.Remaining() > 0 {
		flag := r.U8()
		if flag > 1 || r.Remaining() != 0 {
			s.respond(from, sf, wire.SigConnectRsp, errPayload("bad connect mode"), addr)
			return
		}
		isSwarm = flag == 1
	}
	if r.Err() != nil {
		s.respond(from, sf, wire.SigConnectRsp, errPayload("bad connect payload"), addr)
		return
	}
	raw := append([]byte(nil), sf.Payload...)
	hash := sha256.Sum256(raw)
	s.mu.Lock()
	d := s.devices[targetID]
	ch := s.chalsByKey[string(challenge)]
	if d == nil || ch == nil || ch.targetID != targetID || time.Now().After(ch.expire) {
		if ch != nil {
			delete(s.chalsByKey, string(challenge))
		}
		s.mu.Unlock()
		s.respond(from, sf, wire.SigConnectRsp, errPayload("invalid or expired challenge"), addr)
		return
	}
	keyHash := hexDec(d.rec.KeyHash)
	devAddr := d.addr
	devTCP := d.tcpAddr
	devNAT := d.nat
	devCands := append([]wire.Cand(nil), d.cands...)
	devOnline := d.addr != nil && time.Since(d.lastSeen) <= offlineAfter
	targetName := d.rec.Name // 持锁拷贝：锁外事件构造不得直接读共享字段（与重注册并发写构成 race）
	var ctrlCands []wire.Cand
	ctrlNAT := uint8(wire.NATUnknown)
	ctrlID := uint32(0)
	ctrlName := ""
	if ctrlDev := s.lookupByAddrLocked(addr); ctrlDev != nil {
		ctrlID = ctrlDev.rec.ID
		ctrlName = ctrlDev.rec.Name
		ctrlCands = append(ctrlCands, ctrlDev.cands...)
		ctrlNAT = ctrlDev.nat
		if ctrlDev.tcpAddr != nil {
			ctrlCands = append(ctrlCands, wire.Cand{Addr: udpOfTCP(ctrlDev.tcpAddr), Proto: wire.ProtoTCP})
		}
	}
	s.mu.Unlock()

	if !devOnline {
		s.respond(from, sf, wire.SigConnectRsp, errPayload("target offline"), addr)
		return
	}
	// 认证：swarm 模式验 GroupKey HMAC，普通模式验设备 KEY proof
	if isSwarm {
		// proof = hex( HMAC-SHA256(GroupKey, challenge || LE32(targetID) || nonce) )
		// 白名单为空 = 开放模式：群组鉴权由客户端之间完成（打洞探测与会话握手
		// 均以群组密钥派生认证，无密钥无法打洞/握手），tracker 侧同样开放
		if len(s.conf().SwarmGroupKeys) > 0 {
			swarmOK := false
			var buf4 [4]byte
			binary.LittleEndian.PutUint32(buf4[:], targetID)
			for _, gk := range s.conf().SwarmGroupKeys {
				gmac := hmac.New(sha256.New, []byte(gk))
				gmac.Write(challenge)
				gmac.Write(buf4[:])
				gmac.Write(nonce)
				if hmac.Equal(gmac.Sum(nil), proof) {
					swarmOK = true
					break
				}
			}
			if !swarmOK {
				s.logf("swarm 认证失败: target=%d 来自 %s", targetID, addr)
				abortChallenge(ch)
				s.respond(from, sf, wire.SigConnectRsp, errPayload("group auth failed"), addr)
				return
			}
		}
		s.logf("swarm 连接验证通过: controller=%s -> target=%d", addr, targetID)
	} else {
		// 证明 = HMAC(argon2(KEY,salt), challenge || targetID || nonce)
		mac := hmac.New(sha256.New, keyHash)
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], targetID)
		mac.Write(challenge)
		mac.Write(buf[:])
		mac.Write(nonce)
		if !hmac.Equal(mac.Sum(nil), proof) {
			s.logf("KEY 验证失败: target=%d 来自 %s", targetID, addr)
			s.addEvent(Event{
				Kind: "keyfail", Text: fmt.Sprintf("KEY 验证失败: 目标 %d 来自 %s", targetID, addr),
				Status: "rejected", Result: "failure", ActorID: ctrlID, ActorName: ctrlName, ActorAddr: addr.String(),
				TargetID: targetID, TargetAddr: devAddr.String(), Error: "key verification failed",
			})
			abortChallenge(ch)
			s.respond(from, sf, wire.SigConnectRsp, errPayload("key verification failed"), addr)
			return
		}
		s.logf("KEY 验证通过: controller=%s -> target=%d", addr, targetID)
	}

	response, processing, owned, ok := claimChallenge(ch, hash)
	if !ok {
		s.respond(from, sf, wire.SigConnectRsp, errPayload("connect request conflicts with challenge"), addr)
		return
	}
	if response != nil {
		s.respond(from, sf, wire.SigConnectRsp, response, addr)
		return
	}
	if processing && !owned {
		s.respond(from, sf, wire.SigConnectRsp, errPayload("connect request in progress"), addr)
		return
	}

	s.connTotal.Add(1)
	reporterID := ch.reporterID
	if reporterID == 0 {
		reporterID = ctrlID
	}
	// 容量上限（与 chalsByKey 同一策略）：满时拒绝授权，不插入。
	// 这条路径每次 CONNECT_REQ 都会写一条，且 3 分钟内不回收——不限容即内存放大器。
	s.connectAuthMu.Lock()
	if _, exists := s.connectAuth[string(challenge)]; !exists && len(s.connectAuth) >= maxConnectAuths {
		s.connectAuthMu.Unlock()
		s.respond(from, sf, wire.SigConnectRsp, errPayload("server busy: too many pending authorizations"), addr)
		return
	}
	s.connectAuth[string(challenge)] = &connectAuth{
		reporterID: reporterID, targetID: targetID, targetAddr: devAddr.String(),
		group: func() string {
			if isSwarm {
				return "swarm"
			}
			return ""
		}(), isSwarm: isSwarm,
		expire: time.Now().Add(chalTTL),
	}
	s.connectAuthMu.Unlock()
	s.addEvent(Event{
		Kind: "connect", Text: fmt.Sprintf("连接建立: %s -> 设备 %d", addr, targetID),
		Status: "authorized", Result: "signaling_authorized", ActorID: reporterID, ActorName: ctrlName,
		TargetID: targetID, TargetName: targetName, ActorAddr: addr.String(), TargetAddr: devAddr.String(), Group: func() string {
			if isSwarm {
				return "swarm"
			}
			return ""
		}(),
	})

	// 发起方候选 = 登录候选 + 服务器观测的 UDP/TCP 公网映射；应答方同理
	ctrlCands = append(ctrlCands, wire.Cand{Addr: *addr, Proto: wire.ProtoUDP})
	devCands = append(devCands,
		wire.Cand{Addr: *devAddr, Proto: wire.ProtoUDP},
		wire.Cand{Addr: udpOfTCP(devTCP), Proto: wire.ProtoTCP})
	// 通知应答端（带重传，直到收到确认；以挑战 nonce 作为本次连接的关联键）
	go s.sendPunchReq(ctrlID, targetID, devAddr, addr, ctrlNAT, ctrlCands, challenge, isSwarm)
	// 给发起方回对端信息
	w := wire.NewBuf(64).Str("").U8(devNAT)
	encodeCands(w, devCands)
	connectResponse := append([]byte(nil), w.Bytes()...)
	completeChallenge(ch, connectResponse)
	// 保持 challenge 在 TTL 内供同请求重试复用；GC 负责回收。
	s.respond(from, sf, wire.SigConnectRsp, connectResponse, addr)
}

func (s *Server) onConnectReport(sf *wire.SignFrame, addr *net.UDPAddr, from *net.UDPConn) {
	r := wire.NewRd(sf.Payload)
	challenge := append([]byte(nil), r.Raw(16)...)
	reporterID := r.U32()
	targetID := r.U32()
	isSwarm := r.U8() != 0
	udpAttempt := r.U8() != 0
	udpSuccess := r.U8() != 0
	udpTimeout := r.U8() != 0
	tcpAttempt := r.U8() != 0
	tcpSuccess := r.U8() != 0
	tcpTimeout := r.U8() != 0
	sessionSuccess := r.U8() != 0
	transport := r.Str()
	durationMs := r.U64()
	ts := r.U64()
	requestID := r.Str()
	sig := append([]byte(nil), r.Raw(64)...)
	if r.Err() != nil || r.Remaining() != 0 || len(challenge) != 16 || reporterID == 0 || targetID == 0 ||
		requestID == "" || len(requestID) > 128 || len(sig) != 64 || durationMs > 24*60*60*1000 {
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("bad connect report"), addr)
		return
	}
	if transport != "" && transport != "udp" && transport != "tcp" {
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("bad transport"), addr)
		return
	}
	if isSwarm {
		if transport == "udp" && (!udpAttempt || !udpSuccess) || transport == "tcp" && (!tcpAttempt || !tcpSuccess) {
			s.respond(from, sf, wire.SigConnectReportRsp, errPayload("inconsistent transport result"), addr)
			return
		}
	} else if transport != "" && !sessionSuccess {
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("transport requires session success"), addr)
		return
	}
	if udpTimeout && (!udpAttempt || udpSuccess) || tcpTimeout && (!tcpAttempt || tcpSuccess) {
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("inconsistent timeout result"), addr)
		return
	}
	window := time.Duration(s.conf().SigReplayMin) * time.Minute
	if window <= 0 {
		window = 10 * time.Minute
	}
	now := time.Now()
	if ts == 0 || now.Sub(time.Unix(int64(ts), 0)) > window || time.Unix(int64(ts), 0).Sub(now) > window {
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("stale connect report"), addr)
		return
	}

	s.connectAuthMu.Lock()
	auth := s.connectAuth[string(challenge)]
	if auth == nil || time.Now().After(auth.expire) || auth.reporterID != reporterID ||
		auth.targetID != targetID || auth.isSwarm != isSwarm {
		s.connectAuthMu.Unlock()
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("unauthorized connect report"), addr)
		return
	}
	if auth.reported {
		if auth.requestID == requestID {
			s.connectAuthMu.Unlock()
			s.respond(from, sf, wire.SigConnectReportRsp, errPayload(""), addr)
			return
		}
		s.connectAuthMu.Unlock()
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("connect report already recorded"), addr)
		return
	}
	if auth.requestID != "" && auth.requestID != requestID {
		s.connectAuthMu.Unlock()
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("connect report already recorded"), addr)
		return
	}
	auth.requestID = requestID
	s.connectAuthMu.Unlock()

	var pub []byte
	var actorName string
	var targetName string
	var targetAddr string
	s.mu.Lock()
	reporter := s.devices[reporterID]
	target := s.devices[targetID]
	if reporter != nil && !reporter.banned {
		pub = hexDec(reporter.rec.Pub)
		actorName = reporter.rec.Name
	}
	if target != nil {
		targetName = target.rec.Name
		if target.addr != nil {
			targetAddr = target.addr.String()
		}
	}
	s.mu.Unlock()
	if len(pub) != 32 || !secure.VerifyConnectReportSig(pub, challenge, reporterID, targetID, isSwarm,
		udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess,
		transport, durationMs, ts, requestID, sig) {
		s.connectAuthMu.Lock()
		if auth.requestID == requestID {
			auth.requestID = ""
		}
		s.connectAuthMu.Unlock()
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("invalid connect report signature"), addr)
		return
	}

	s.connectAuthMu.Lock()
	if auth.reported || time.Now().After(auth.expire) {
		if auth.reported && auth.requestID == requestID {
			s.connectAuthMu.Unlock()
			s.respond(from, sf, wire.SigConnectReportRsp, errPayload(""), addr)
			return
		}
		s.connectAuthMu.Unlock()
		s.respond(from, sf, wire.SigConnectReportRsp, errPayload("connect report already recorded"), addr)
		return
	}
	auth.reported = true
	auth.requestID = requestID
	s.connectAuthMu.Unlock()

	if s.lifetime != nil {

		s.lifetime.recordConnect(udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess, transport)
	}
	result := "failure"
	status := "failed"
	if sessionSuccess {
		result = "success"
		status = "completed"
	}
	s.addEvent(Event{
		Kind: "connect", Text: fmt.Sprintf("连接结果: %d -> 设备 %d (%s)", reporterID, targetID, result),
		Status: status, Result: result, Transport: transport, ActorID: reporterID, ActorName: actorName,
		ActorAddr: addr.String(), TargetID: targetID, TargetName: targetName, TargetAddr: targetAddr,
		Error: func() string {
			if result == "failure" {
				return "session failed"
			}
			return ""
		}(), LatencyMS: int64(durationMs),
	})
	s.respond(from, sf, wire.SigConnectReportRsp, errPayload(""), addr)
}

// udpOfTCP TCP 地址转 UDPAddr（仅寻址用途；nil 安全）。

func udpOfTCP(t *net.TCPAddr) net.UDPAddr {
	if t == nil {
		return net.UDPAddr{}
	}
	return net.UDPAddr{IP: t.IP, Port: t.Port}
}

// lookupByAddrLocked 按地址查找设备（调用方须持有 s.mu）。
// addrIdx 提供 O(1) 查询（connect 热路径此前每包全表 O(n) 扫描）。
func (s *Server) lookupByAddrLocked(addr *net.UDPAddr) *device {
	if id, ok := s.addrIdx[addrKey(addr)]; ok {
		if d := s.devices[id]; d != nil {
			return d
		}
	}
	return nil
}

// addrKey 地址的 map 键（IP 文本 + 端口）。
func addrKey(addr *net.UDPAddr) string { return addr.IP.String() + ":" + itoa(addr.Port) }

func itoa(n int) string { return strconv.Itoa(n) }

// setAddrIdx 维护地址→设备索引（调用方须持有 s.mu）：设备迁移地址时清理旧键。
func (s *Server) setAddrIdx(d *device, id uint32, newAddr *net.UDPAddr) {
	if d.addr != nil {
		if old := addrKey(d.addr); old != addrKey(newAddr) && s.addrIdx[old] == id {
			delete(s.addrIdx, old)
		}
	}
	s.addrIdx[addrKey(newAddr)] = id
}

// sendPunchReq 通知**被叫方**有已授权的连接进来。
//
// 载荷里的 ID 是**发起方**（ctrlID），不是被叫方：接收方要据此知道
// "谁在连我"。此前这里传的是 targetID（被叫方自己），
// 于是被叫方把对端记录成自己——会话的对端 ID 全错，
// 表现为 Sessions() 返回错误的 PeerID、DisconnectPeer 永远匹配不到。
func (s *Server) sendPunchReq(ctrlID, targetID uint32, devAddr, ctrlAddr *net.UDPAddr, ctrlNAT uint8, ctrlCands []wire.Cand, chalNonce []byte, isSwarm bool) {
	w := wire.NewBuf(96).U32(ctrlID)
	w.Addr(ctrlAddr)
	w.U8(ctrlNAT).Raw(chalNonce).U8(func() byte {
		if isSwarm {
			return 1
		}
		return 0
	}())
	encodeCands(w, ctrlCands)
	payload := w.Bytes()
	ch := s.waitPunchAck(string(chalNonce))
	defer s.dropPunchAck(string(chalNonce))
	for i := 0; i < 5; i++ {
		select {
		case <-ch:
			return
		default:
		}
		sf := wire.SignFrame{ReqID: 0, Type: wire.SigPunchReq, Payload: payload}
		pkt := make([]byte, 0, wire.HeaderSz+wire.SignFrameHdr+len(payload))
		pkt = pkt[:wire.HeaderSz]
		wire.PutHeader(pkt, wire.TypeSignaling)
		pkt = append(pkt, wire.MarshalSign(&sf, nil)...)
		_, err := s.main.WriteToUDP(pkt, devAddr)
		if i == 0 { // 打洞协调过程内部重传只记录一次，避免事件刷屏
			s.addEvent(Event{
				Kind: "connect", Text: fmt.Sprintf("打洞协调: 目标 %d", targetID),
				Status: "sent", Result: "punch_requested", TargetID: targetID,
				ActorAddr: ctrlAddr.String(), TargetAddr: devAddr.String(),
			})
		}
		if err != nil {
			s.logf("PUNCH_REQ 发送失败: target=%d addr=%s err=%v", targetID, devAddr, err)
		}

		select {
		case <-ch:
			return
		case <-time.After(400 * time.Millisecond):
		}
	}
	s.logf("警告: 设备 %d 未确认 PUNCH_REQ（可能离线）", targetID)
	s.addEvent(Event{
		Kind: "connect", Text: fmt.Sprintf("PUNCH_REQ 超时: 目标 %d", targetID),
		Status: "timeout", Result: "punch_ack_timeout", TargetID: targetID,
		ActorAddr: ctrlAddr.String(), TargetAddr: devAddr.String(), Error: "punch ack timeout",
	})

}

func (s *Server) waitPunchAck(key string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.punchAcks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		s.punchAcks[key] = ch
		s.punchAckAt[key] = time.Now()
	}
	return ch
}

func (s *Server) dropPunchAck(key string) {
	s.mu.Lock()
	delete(s.punchAcks, key)
	delete(s.punchAckAt, key)
	s.mu.Unlock()
}

func (s *Server) notifyPunchAck(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.punchAcks[key]; ok {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// ---------- 后台清理 ----------

func (s *Server) gcLoop() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.mu.Lock()
			now := time.Now()
			for k, ch := range s.chalsByKey {
				if now.After(ch.expire) {
					delete(s.chalsByKey, k)
				}
			}
			s.mu.Unlock()
			s.connectAuthMu.Lock()
			for k, auth := range s.connectAuth {
				if now.After(auth.expire) {
					delete(s.connectAuth, k)
				}
			}
			s.connectAuthMu.Unlock()
			s.rl.cleanup(10 * time.Minute)
			s.lifetime.cleanupSwarmSeen()
			s.loginGuard.cleanup()
			if s.swarmRegistry != nil {
				s.swarmRegistry.sweepCreditSeen(now)
			}
			// WS 推送复用 gcLoop 的 30s 节拍：管理台是人工观察场景，
			// 30s 足够；高频推送对电池与流量都不友好。
			s.broadcastSnapshots()
		case <-s.closed:
			return
		}
	}
}

// cleanupLoop 按配置的定时清理间隔释放服务器内存中的可回收数据。
func (s *Server) cleanupLoop() {
	for {
		interval := time.Duration(s.conf().MemoryCleanupHours) * time.Hour
		if interval <= 0 {
			interval = 24 * time.Hour
		}
		t := time.NewTimer(interval)
		select {
		case <-t.C:
			if s.conf().MemoryCleanupEnabled {
				s.cleanupMemory()
			}
		case <-s.closed:
			t.Stop()
			return
		}
	}
}

// cleanupMemory 立即释放服务器上不需要的数据，减轻内存占用。
// 在途状态（挑战/连接授权）只清过期的，全量清空会打断正在进行的合法连接。
func (s *Server) cleanupMemory() {
	now := time.Now()
	win := time.Duration(s.conf().SigReplayMin) * time.Minute
	// 重放 nonce 表按值清理：全量清空会让重放窗口内已见过的合法信封全部失效，
	// 被捕获的 register/login/connect 包可短暂重放成功
	if win <= 0 {
		win = 1440 * time.Minute
	}
	cutoff := now.Add(-win)
	s.replayMu.Lock()
	for k, t0 := range s.replaySeen {
		if t0.Before(cutoff) {
			delete(s.replaySeen, k)
		}
	}
	s.replayMu.Unlock()
	// 清理打洞 ACK 等待表：只清超过单轮 PUNCH_REQ 重传窗口（5×400ms）的项，
	// 全量替换会让在途 sendPunchReq 持有的 ch 永远收不到 ACK。
	s.mu.Lock()
	cancelCutoff := now.Add(-3 * time.Second)
	for k, at := range s.punchAckAt {
		if at.Before(cancelCutoff) {
			delete(s.punchAcks, k)
			delete(s.punchAckAt, k)
		}
	}
	// 只清已过期的挑战：全量清空会让在途连接的 ConnectReq 被"invalid or expired challenge"拒绝
	for k, ch := range s.chalsByKey {
		if now.After(ch.expire) {
			delete(s.chalsByKey, k)
		}
	}
	s.mu.Unlock()
	// 连接授权记录：同样只清过期（在途上报仍需校验 challenge 归属）
	s.connectAuthMu.Lock()
	for k, auth := range s.connectAuth {
		if now.After(auth.expire) {
			delete(s.connectAuth, k)
		}
	}
	s.connectAuthMu.Unlock()
	// 清理登录失败记录
	s.loginGuard.cleanup()
	// 清理速率限制器
	s.rl.cleanup(0)
	// swarm 登记只清过期 peer 与过期 credit 记账——清单/位图/presence 不能清：
	// 客户端仅在"服务器重启失联"（relogin 返回 true）时才重新申报，登录正常的
	// 定时清理若把 tracker 数据抹掉，P2P 下载会退化/失败且无自愈路径。
	s.swarmRegistry.sweepPeers(now)
	s.swarmRegistry.sweepCreditSeen(now)
	// 主动触发 GC 回收
	runtime.GC()
	s.addEvent(Event{Kind: "system", Text: "内存清理完成", Status: "completed", Result: "memory_cleaned"})
	s.logf("内存清理完成")
}

// ---------- 编解码（与 signaling 包对齐） ----------

func encodeCands(w *wire.Buf, cands []wire.Cand) {
	var valid []wire.Cand
	for _, c := range cands {
		if c.Addr.IP != nil {
			valid = append(valid, c)
		}
	}
	w.U8(uint8(len(valid)))
	for _, c := range valid {
		typ := uint8(signaling.CandLAN)
		if !wire.IsLanIP(c.Addr.IP) {
			typ = signaling.CandPublic
		}
		w.U8(typ)
		w.Raw(wire.AppendCand(nil, &c))
	}
}

func decodeCandsStrict(r *wire.Rd) ([]wire.Cand, error) {
	n := int(r.U8())
	if r.Err() != nil {
		return nil, r.Err()
	}
	out := make([]wire.Cand, 0, n)
	for i := 0; i < n; i++ {
		class := r.U8()
		if class != signaling.CandLAN && class != signaling.CandPublic {
			return nil, fmt.Errorf("invalid candidate class")
		}
		c := r.CandStrict()
		if r.Err() != nil || c == nil {
			if r.Err() != nil {
				return nil, r.Err()
			}
			return nil, fmt.Errorf("invalid candidate")
		}
		out = append(out, *c)
	}
	return out, nil
}
