// Package api 是 P2P 框架的高层门面：单一 Node 模型。
// StartNode 自动注册/登录并完成 NAT 检测；Connect 输入对方 ID+KEY 即自动打洞建连。
package api

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"p2p/pkg/buildinfo"
	"p2p/pkg/endpoint"
	"p2p/pkg/lossy"
	"p2p/pkg/natdisco"
	"p2p/pkg/secure"
	"p2p/pkg/session"
	"p2p/pkg/signaling"
	"p2p/pkg/swarm"
	"p2p/pkg/tcpunch"
	"p2p/pkg/wire"
)

// Config 节点配置。
type Config struct {
	Server      string // 信令服务器 host:port
	Name        string // 设备名（注册用）
	DownloadDir string // 接收文件的保存目录
	MTU         int

	// 新注册时生成的 KEY 长度（4~8，默认 8）。已导入/已存在身份时无效。
	// 默认从 6 提升到 8：6 位 KEY 熵仅 ~29.7 bit，捕获打洞/握手包可离线爆破；
	// 8 位（~40 bit）显著提高成本且不影响协议兼容（派生算法不变）。
	KeyLength int

	// DeviceKey 设备唯一标识文本（MAC/机器码/序列号等任意稳定内容，可选）。
	// 非空时身份由它确定性派生：同一文本永远得到同一 ID/KEY（服务器重启、
	// 换机重装后重新注册即恢复原身份）。留空则每次启动随机生成一次性身份。
	// 安全提示：低熵文本（如纯 MAC）可被穷举，重要场景请用足够独特的组合。
	DeviceKey string

	// APISecret 信令 HMAC 密钥（可选）：服务器开启 sig_secure 时的初始密钥。
	// 通常无需设置——客户端启动时自动从 /api/security 获取服务器安全配置
	//（含最新密钥与时钟），密钥不符时由服务器错误应答自动下发并重试，
	// 全程对用户和开发者无感。仅当 HTTP 管理端口不可达时作为兜底。
	APISecret string

	// 弱网模拟（测试/实验用）
	LossOut float64       // 发送丢包率 0~1
	LossIn  float64       // 接收丢包率 0~1
	Delay   time.Duration // 附加随机延迟

	// 拥塞策略：false（默认）= 类 TCP 公平；true = 低延迟模式（不做收敛，内网/专线）
	LatencyMode bool

	// TCP 打洞回退：UDP 打洞失败时自动尝试 TCP 直连（默认开启）
	TCPPunchTimeout time.Duration // 默认 10s
	// 测试/专用网络用：跳过 UDP 打洞阶段，直接走 TCP（UDP 已知被封时可省去等待）
	DisableUDPPunch bool
	// MinServerProto 要求服务器/对端的最低协议版本（0 = 不校验，默认）。
	//
	// 与服务器的 min_api_version 对称：默认宽松，收紧是显式决策。
	// 覆盖两处反向校验：
	//   - HTTP：/api/security 返回的 proto 低于此值时 StartNode 报错
	//   - P2P 握手：HS1/HS2 里对端声明的 proto 低于此值时握手失败
	//
	// 为什么需要：新客户端连上只讲旧协议的服务器后，行为可能诡异
	// ——比如服务器不返回新字段、不认新端点。明确报错好过静默降级。
	MinServerProto uint32

	// swarm tracker HTTP 地址（默认从 Server 地址推导 host + :9100）
	TrackerURL string

	// 本地 UDP 端口（0 = 系统随机分配，默认）。
	// TCP 回退监听与本端口同号（打洞候选约定），受控环境（测试/固定端口部署）
	// 建议显式指定低位固定端口，避免随机临时端口（32768-60999）与同机其他
	// 进程的 TCP 监听撞号导致 TCP 回退 EADDRINUSE。
	LocalPort int

	// 断线自动重连（仅对 Connect 发起的会话生效）
	AutoReconnect     bool
	ReconnectAttempts int           // 默认 3
	ReconnectBackoff  time.Duration // 首次退避，逐次翻倍，默认 2s

	PunchTimeout time.Duration // 打洞总时限，默认 15s

	// MaxRecvFileSize 单次文件接收的大小上限（字节），0 = 不限（默认）。
	//
	// 面向不可信环境的宿主应显式设置：接收路径默认自动接收，对端声明的
	// 文件大小是外部输入，不设上限可被用来把接收方磁盘写满。
	// 接收前还会做磁盘可用空间预检（按断点扣除已下载部分）。
	MaxRecvFileSize int64

	// AllowPrivateHTTPFallback 允许 swarm 的 HTTP 兜底访问私有/环回地址（默认 false）。
	//
	// 背景：下载任务未提供 URL 时，会采用 tracker 清单里**其他节点申报**的
	// manifest.URL 作为兜底源。那是完全外部的输入，默认必须禁止它指向内网，
	// 否则下载方会被当作 SSRF 代理（打自己的管理口、内网服务、云元数据）。
	//
	// 内网部署（HTTP 源在 10.x/192.168.x）且信任该网络时打开它。
	AllowPrivateHTTPFallback bool

	Logf func(string, ...any)
}

// PunchError 打洞失败（附完整诊断报告，含 TCP 回退结果）。
type PunchError struct {
	Report    *natdisco.Report
	TCPReport *tcpunch.Report
}

func (e *PunchError) Error() string {
	msg := "p2p: 打洞失败（UDP 与 TCP 均未成功）\n" + e.Report.String()
	if e.TCPReport != nil {
		msg += "\n" + e.TCPReport.String()
	}
	return msg
}

// Node 一个 P2P 节点（既是被连端也是发起端）。
type Node struct {
	cfg  Config
	ep   *endpoint.Endpoint
	sigc *signaling.Client
	hub  *session.HSHub

	id   atomic.Uint32
	key  string
	priv []byte
	pub  []byte
	st   nodeState

	natType    uint8
	localPort  int
	swarmKeys  []string
	swarmMu    sync.Mutex
	swarmFiles map[string]*swarmShare
	// swarm 坏 peer 拉黑（跨下载任务共享）：哈希不符 = 对端确实提供了坏数据，
	// 与单个任务的瞬时网络失败不同，应在本节点后续任务中继续回避
	swarmBadMu sync.Mutex
	swarmBad   map[uint32]swarmBadEntry // nodeID → 坏块记录
	sessCount  atomic.Int32
	// 服务器协议版本（从 /api/security 读取，0 = 未声明/未获取）。
	// 供 ServerProto() 对外暴露：集成方可据此做自己的兼容决策，
	// 也让"我们连上的是哪个版本的服务器"在运行期可查。
	serverProto   uint32
	serverProtoMu sync.RWMutex
	// serverProtoErr 反向版本校验失败的原因（非 nil 时 StartNode 必须失败）。
	serverProtoErr error
	protoMismatch  bool
	// sessPeer 记录 session.Session → 对端设备 ID。
	//
	// 为什么需要：session.Session.ID() 是**随机会话 ID**（握手时生成，
	// 与设备身份无关），不能用它识别"这条会话属于哪个设备"。
	// 此前 DisconnectPeer 与 Sessions() 都把它当对端 ID 用，
	// 导致 DisconnectPeer 永远匹配不到（返回 0，会话不断），
	// Sessions() 返回的 PeerID 是随机数——调用方按它下发指令会打到空气里。
	sessPeer map[*session.Session]uint32
	limits   *swarm.Limits // 节点级限速：同进程多 Node 互不影响
	limitsMu sync.Mutex

	onSession func(*session.Session)

	mu        sync.Mutex
	punchers  map[*natdisco.Puncher]bool
	punchReqs map[string]struct{}
	sessMu    sync.Mutex
	sessSet   map[*session.Session]struct{}

	// TCP 回退共享监听：节点级懒创建、生命周期内常驻。此前每次 punch 各自
	// tcpunch.Listen 同一端口，第二个并发请求 EADDRINUSE 重试 ~2s 后放弃，
	// 该连接没有 TCP 回退可用；共享监听接受多条拨入，经握手 hub 路由。
	tcpPunchMu  sync.Mutex
	tcpPunchLn  net.Listener
	tcpPunchEps map[*endpoint.StreamEndpoint]struct{}
	// watchGen（wgMu 保护下的 watchGlobalGen/watchPeerGen）：主动断开时递增，
	// 使在途的 watchLink 自动重连作废——否则断开与重连尝试窗口重叠时，
	// 重连成功的新会话会把刚断开的连接悄悄拉回来
	wgMu           sync.Mutex
	watchGlobalGen uint64
	watchPeerGen   map[uint32]uint64
	closed         chan struct{}
	closeOnce      sync.Once  // Close 幂等：双线程并发 p2p_node_stop 不得双重 close
	stMu           sync.Mutex // n.st 的跨 goroutine 读写：relogin 写 ID vs ExportIdentity 读
	logf           func(string, ...any)

	dlMu    sync.Mutex
	dlTasks map[*swarm.DownloadTask]struct{} // 进行中的下载任务（Close 时统一取消）
}

// nodeState 持久化的节点身份。
type nodeState struct {
	ID   uint32 `json:"id"`
	Key  string `json:"key"`
	Salt string `json:"salt"`
	Pub  string `json:"pub"`
	Priv string `json:"priv"`
	Name string `json:"name"`
}

// StartNode 启动节点：加载或注册身份、登录上线、NAT 检测、开始接受连入。
func StartNode(cfg Config) (*Node, error) {
	if cfg.Server == "" {
		return nil, errors.New("p2p: server address required")
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.PunchTimeout <= 0 {
		cfg.PunchTimeout = 15 * time.Second
	}
	if cfg.MTU <= 0 {
		cfg.MTU = 1200
	}
	// HTTP 兜底的目标地址策略是**进程级**的：它约束所有下载任务，
	// 而 swarm 包无法看到 Node 配置。这里在节点创建时同步一次，
	// 保证 Config 是唯一事实来源（多节点场景下以最后创建者为准，
	// 这是可接受的：同一进程内的安全策略不应互相冲突）。
	swarm.SetAllowPrivateHTTP(cfg.AllowPrivateHTTPFallback)
	if cfg.AllowPrivateHTTPFallback {
		cfg.Logf("警告: 已允许 swarm HTTP 兜底访问私有/环回地址（manifest.URL 不再受 SSRF 策略保护）")
	}
	n := &Node{cfg: cfg, hub: session.NewHSHub(), punchers: make(map[*natdisco.Puncher]bool), punchReqs: make(map[string]struct{}), tcpPunchEps: make(map[*endpoint.StreamEndpoint]struct{}), sessSet: make(map[*session.Session]struct{}), sessPeer: make(map[*session.Session]uint32), swarmFiles: make(map[string]*swarmShare), swarmBad: make(map[uint32]swarmBadEntry), dlTasks: make(map[*swarm.DownloadTask]struct{}), closed: make(chan struct{}), logf: cfg.Logf}
	n.watchPeerGen = make(map[uint32]uint64)

	serverAddr, err := net.ResolveUDPAddr("udp", cfg.Server)
	if err != nil {
		return nil, fmt.Errorf("p2p: bad server addr: %w", err)
	}
	// 双栈监听（IPv6 + IPv4 映射同端口）；本机无 IPv6 栈时回退 udp4
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: cfg.LocalPort})
	if err != nil {
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{Port: cfg.LocalPort})
		if err != nil {
			return nil, err
		}
		n.logf("提示：本机无 IPv6 栈，仅 IPv4")
	}
	// 大缓冲：突发在途数据不因内核接收缓冲溢出而丢弃（Windows 默认较小）
	if err := conn.SetReadBuffer(4 << 20); err != nil {
		n.logf("警告: 设置 UDP 读缓冲失败: %v", err)
	}
	if err := conn.SetWriteBuffer(4 << 20); err != nil {
		n.logf("警告: 设置 UDP 写缓冲失败: %v", err)
	}
	var pc net.PacketConn = conn
	if cfg.LossOut > 0 || cfg.LossIn > 0 || cfg.Delay > 0 {
		pc = lossy.Wrap(conn, cfg.LossOut, cfg.LossIn, cfg.Delay)
	}
	n.limits = swarm.NewLimits(0, 0)
	n.ep = endpoint.New(pc)
	n.hub.Bind(n.ep)

	// 身份：默认每次启动生成新一次性身份；提供 DeviceKey 时由它确定性派生
	//（同文本 → 同 ID/KEY，服务器重启后重新注册即恢复原身份）
	var st nodeState
	keyLen := cfg.KeyLength
	if keyLen == 0 {
		keyLen = 8
	}
	if cfg.DeviceKey != "" {
		st = deriveDeviceIdentity(cfg.DeviceKey, keyLen)
		n.logf("使用设备标识派生身份（DeviceKey 长度 %d）", len(cfg.DeviceKey))
	} else {
		st.Key = secure.GenerateKey(keyLen)
		st.Salt = hex.EncodeToString(secure.RandomBytes(16))
		st.Pub, st.Priv = secureHexKeypair()
	}
	st.Name = cfg.Name
	if st.Name == "" {
		if hn, hnErr := os.Hostname(); hnErr == nil && strings.TrimSpace(hn) != "" {
			st.Name = strings.TrimSpace(hn)
		} else {
			st.Name = "node"
		}
	}
	n.st = st
	n.id.Store(st.ID)
	n.key = st.Key
	n.pub, _ = hexDecode(st.Pub)
	n.priv, _ = hexDecode(st.Priv)
	salt, _ := hexDecode(st.Salt)

	n.sigc = signaling.NewClient(n.ep, serverAddr)
	n.sigc.SetLogf(cfg.Logf)
	n.sigc.OnPunchReqWithNonce(n.handlePunchReqWithNonce)
	privKey := n.priv
	n.sigc.SetSigner(func(ts uint64) []byte {
		return secure.BeatSig(privKey, n.id.Load(), ts)
	})

	proofHash := secure.KeyProofHash(n.key, salt)
	// 手工注入的密钥仅作初始值/HTTP 不可达时的兜底：服务器开启 sig_secure 时，
	// 密钥与时钟以服务器下发为准（/api/security 自动获取，或信令 SEC 错误应答兜底），
	// 全程无需 p2p_设API密钥。
	if cfg.APISecret == "" {
		cfg.APISecret = getDefaultAPISecret()
	}
	n.sigc.SetAPISecret(cfg.APISecret)
	n.refreshSecurity()
	// 反向版本校验失败：在注册之前就失败，避免"连上了但处处不对劲"。
	// 放在此处而非注册后，是为了让错误尽早暴露且不留下半初始化状态。
	n.serverProtoMu.RLock()
	protoErr := n.serverProtoErr
	n.serverProtoMu.RUnlock()
	if protoErr != nil {
		_ = n.ep.Close()
		return nil, fmt.Errorf("p2p: 服务器版本不满足要求: %w", protoErr)
	}

	// 注册（同公钥重复注册幂等沿用原 ID；服务器重启后重新注册即恢复身份）
	id, err := n.sigc.RegisterWithMeta(n.pub, salt, proofHash, st.Name, st.Key, runtime.GOOS, runtime.GOARCH, buildinfo.Version,
		secure.RegisterSig(n.priv, n.pub, salt, proofHash, st.Name, st.Key))
	if err != nil {
		_ = n.ep.Close()
		return nil, fmt.Errorf("p2p: register: %w", err)
	}
	n.id.Store(id)
	st.ID = id
	n.logf("注册成功: ID=%d", id)

	n.st = st // 注册后 ID 才最终确定，此处统一落定
	n.sigc.SetReportIdentity(n.id.Load(), n.priv)

	// 登录上线（携带本机候选：UDP 局域网 + TCP 局域网）
	n.localPort = 0
	if la, ok := n.ep.LocalAddr().(*net.UDPAddr); ok {
		n.localPort = la.Port
	}
	cands := localCands(n.localPort)
	ts := uint64(n.sigc.NowUnix())
	sig := secure.LoginSig(n.priv, n.id.Load(), ts)
	public, _, err := n.sigc.Login(n.id.Load(), ts, sig, wire.NATUnknown, cands)
	if err != nil {
		_ = n.ep.Close()
		return nil, fmt.Errorf("p2p: login: %w", err)
	}
	n.logf("已上线，服务器观测公网地址: %s", public)
	n.sigc.SetCandidateProvider(func() []wire.Cand { return localCands(n.localPort) })
	n.sigc.StartHeartbeat(n.id.Load())

	// TCP 公网映射观测：从打洞端口拨服务器 TCP，服务器记录映射（TCP 回退候选）
	go n.tcpObserve(serverAddr)

	// NAT 类型检测
	n.natType = natdisco.DetectNAT(n.sigc, n.logf)
	n.sigc.SetNATClass(n.natType)
	n.logf("本机 NAT 类型: %s", wire.NATName(n.natType))

	// 重连监督：服务器重启（内存状态清空）或网络闪断后，周期性重新注册/登录
	// 恢复在线身份；身份恢复后自动重新申报全部共享文件（swarm 数据自愈）
	go n.reconnectLoop()

	return n, nil
}

// apiHTTP 管理/公开 HTTP 接口统一客户端（带超时：此前裸 http.Get 无超时，
// 服务器 Web 端口挂起会拖死 StartNode 与重连循环）。
// protoRoundTripper 给所有出站 HTTP 请求补 X-Protocol-Version 头。
//
// 为什么用 RoundTripper 而不是逐处 Header.Set：apiHTTP 与 swarm 的
// TrackerClient 分散在多个包里，逐处手写必然漏。集中注入后，
// 新增调用点自动带上版本。
type protoRoundTripper struct{ base http.RoundTripper }

func (t protoRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	// 已显式设置的不覆盖（测试可注入任意值）
	if r.Header.Get("X-Protocol-Version") == "" {
		r.Header.Set("X-Protocol-Version", strconv.FormatUint(uint64(wire.ProtocolVersion), 10))
	}
	return t.base.RoundTrip(r)
}

// apiHTTP 管理/公开 HTTP 接口统一客户端（带超时：此前裸 http.Get 无超时，
// 服务器无响应会把调用方永久挂住）。
var apiHTTP = &http.Client{
	Timeout:   10 * time.Second,
	Transport: protoRoundTripper{base: http.DefaultTransport},
}

// refreshSecurity 从服务器获取信令安全配置并自动应用（失败保持现状，
// 后续可由信令 SEC 错误应答兜底自适应）：
//   - sig_secure 开启：密钥以服务器下发为准（api_secret 轮换/变更后客户端无感跟随）；
//   - 关闭：清除信封（避免信封尾部被业务层当作载荷）；
//   - server_now：校正时钟偏移，登录/心跳签名与安全信封时间戳统一走服务器时钟。
func (n *Node) refreshSecurity() {
	resp, err := apiHTTP.Get(n.trackerURL() + "/api/security")
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	var sec struct {
		Enabled   bool   `json:"enabled"`
		WindowMin int    `json:"window_min"`
		Secret    string `json:"secret"`
		ServerNow int64  `json:"server_now"`
		Proto     uint32 `json:"proto"`
		MinProto  uint32 `json:"min_proto"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sec); err != nil {
		return
	}
	// 反向版本校验：服务器讲的协议版本低于本端要求时明确失败，
	// 而不是继续跑下去等某个新字段缺失导致的诡异行为。
	// 老服务器不返回 proto 字段 → 解出 0，视为"未声明"，一律通过
	// （否则升级客户端会让所有老部署立刻不可用）。
	if sec.Proto != 0 && n.cfg.MinServerProto != 0 && sec.Proto < n.cfg.MinServerProto {
		n.serverProtoMu.Lock()
		n.serverProtoErr = fmt.Errorf(
			"版本过低，最低接入通信协议的版本是:%d，当前通信协议版本是:%d",
			n.cfg.MinServerProto, sec.Proto)
		n.protoMismatch = true
		n.serverProtoMu.Unlock()
		return
	}
	n.serverProtoMu.Lock()
	n.serverProto = sec.Proto
	n.serverProtoMu.Unlock()
	if sec.Enabled {
		if sec.Secret != "" {
			n.sigc.SetAPISecret(sec.Secret)
		}
	} else {
		n.sigc.SetAPISecret("")
	}
	if sec.ServerNow > 0 {
		n.sigc.SetClockOffset(sec.ServerNow - time.Now().Unix())
	}
}

// reconnectLoop 周期性向服务器重新注册/登录（同公钥重复注册幂等沿用原 ID；
// 服务器重启过则获得新 ID），并在身份恢复后重新申报共享文件。
// 另每 10 分钟无条件重申报一次：tracker 对 30 分钟无公告的 swarm peer 清除出
// 提供者列表，而做种方仅在实际供块时才触发公告——无人下载的闲置做种方若不
// 主动续期，30 分钟后将从新下载方的候选列表中消失。
func (n *Node) reconnectLoop() {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	tick := 0
	for {
		select {
		case <-n.closed:
			return
		case <-t.C:
			tick++
			if n.relogin() || tick%10 == 0 {
				n.reannounceAll()
			}
		}
	}
}

// relogin 重新注册+登录。返回 true 表示身份有变化（服务器曾重启/失联），需要重新申报。
func (n *Node) relogin() bool {
	ts := uint64(n.sigc.NowUnix())
	cands := localCands(n.localPort)
	n.stMu.Lock()
	curKey := n.st.Key
	curSalt := n.st.Salt
	n.stMu.Unlock()
	// 先探活登录：服务器记得我们 → 静默成功，不刷任何事件
	if _, _, err := n.sigc.Login(n.id.Load(), ts, secure.LoginSig(n.priv, n.id.Load(), ts), n.natType, cands); err == nil {
		return false
	}
	// 登录失败：服务器可能重启过（设备表清空）→ 重新注册（同公钥幂等，deriveID 恢复原 ID）
	salt, _ := hex.DecodeString(curSalt)
	proofHash := secure.KeyProofHash(curKey, salt)
	newID, err := n.sigc.RegisterWithMeta(n.pub, salt, proofHash, n.st.Name, curKey, runtime.GOOS, runtime.GOARCH, buildinfo.Version,
		secure.RegisterSig(n.priv, n.pub, salt, proofHash, n.st.Name, curKey))
	if err != nil {
		return false
	}
	ts2 := uint64(n.sigc.NowUnix())
	if _, _, err := n.sigc.Login(newID, ts2, secure.LoginSig(n.priv, newID, ts2), n.natType, cands); err != nil {
		n.refreshSecurity() // 服务器安全配置可能已变化
		return false
	}
	if newID != n.id.Load() {
		n.logf("服务器状态已重置：身份由 %d 恢复为 %d（KEY 不变），共享文件将重新申报", n.id.Load(), newID)
		n.id.Store(newID)
		n.stMu.Lock()
		n.st.ID = newID
		n.stMu.Unlock()
		n.sigc.SetReportIdentity(newID, n.priv)
	}
	return true // 经历过失联 → 重新申报共享
}

// ID 返回本机数字 ID。
func (n *Node) ID() uint32 { return n.id.Load() }

// Key 返回本机 KEY（展示给可信用户）。RotateKey 运行时会更新它，读走 stMu 防竞态。
func (n *Node) Key() string {
	n.stMu.Lock()
	k := n.key
	n.stMu.Unlock()
	return k
}

// RotateKey 在线更换本机 KEY（不断开服务器连接、ID 与密钥对不变）。
// 原理：服务器按公钥幂等注册——同公钥重新注册会更新记录中的 KEY 哈希与 KEY，
// ID 保持不变。换 KEY 后：新 KEY 立即用于新连接验证；已建立的会话不受影响
// （会话加密与会话 ID 无关，不需要重建）；旧 KEY 立即失效（打洞验证按服务器
// 最新记录比对）。钥匙轮换不影响心跳签名（那是 ed25519 设备私钥，与 KEY 无关）。
// 返回新 KEY。
func (n *Node) RotateKey() (string, error) {
	n.stMu.Lock()
	st := n.st
	n.stMu.Unlock()
	salt, err := hex.DecodeString(st.Salt)
	if err != nil {
		return "", fmt.Errorf("p2p: rotate key: bad salt: %w", err)
	}
	newKey := secure.GenerateKey(len(st.Key))
	if len(newKey) == 0 {
		return "", errors.New("p2p: rotate key: generate failed")
	}
	proofHash := secure.KeyProofHash(newKey, salt)
	id, err := n.sigc.RegisterWithMeta(n.pub, salt, proofHash, st.Name, newKey, runtime.GOOS, runtime.GOARCH, buildinfo.Version,
		secure.RegisterSig(n.priv, n.pub, salt, proofHash, st.Name, newKey))
	if err != nil {
		return "", fmt.Errorf("p2p: rotate key: re-register: %w", err)
	}
	if id != n.id.Load() {
		return "", fmt.Errorf("p2p: rotate key: server returned unexpected id %d (want %d)", id, n.id.Load())
	}
	// 落定新 KEY：n.key 与 st.Key 同步更新（Key()/relogin/handlePunchReq 读均走 stMu）
	n.stMu.Lock()
	n.key = newKey
	n.st.Key = newKey
	n.stMu.Unlock()
	n.logf("KEY 已轮换（ID 不变），新 KEY: %s", newKey)
	return newKey, nil
}

// NATType 返回检测到的 NAT 类型（wire.NATxxx）。
func (n *Node) NATType() uint8 { return n.natType }

// OnSession 注册新会话回调：主动 Connect（含 TCP 回退）与被连入、自动重连
// 产生的新会话都会触发一次。回调在会话握手完成后、返回给调用方前同步执行，
// 应保持轻量（耗时操作自行开协程）。
// OnSession 注册新会话回调（可随时调用；节点运行后注册同样安全——
// 字段经 sessMu 保护，此前裸赋值与 punch/入站协程的读取构成数据竞争）。
func (n *Node) OnSession(fn func(*session.Session)) {
	n.sessMu.Lock()
	n.onSession = fn
	n.sessMu.Unlock()
}

// onSessionOnce 快照当前回调（未注册返回 nil）。调用方不得长期持有锁。
func (n *Node) onSessionOnce() func(*session.Session) {
	n.sessMu.Lock()
	fn := n.onSession
	n.sessMu.Unlock()
	return fn
}

// BroadcastMessage 向当前所有已建立会话的连接群发消息（传输级可靠）。
// 返回发送成功数；无活动会话返回 0。部分成功时返回 sent>0 且 err!=nil
// （err 是第一个失败会话的错误，调用方可按 sent>0 视为部分成功）。
// 有界并发投递：单个对端发送窗口满会阻塞其 SendMessage——串行群发会让
// 最慢的对端拖住全部投递，延迟为各对端耗时之和；并发后降为最慢单个。
func (n *Node) BroadcastMessage(data []byte) (int, error) {
	n.sessMu.Lock()
	sessions := make([]*session.Session, 0, len(n.sessSet))
	for s := range n.sessSet {
		// 群组会话（免设备 KEY 的 swarm 通道）不参与群发：广播是用户级能力，
		// 只能发给用设备 KEY 建连的对端（会话层也会拒收，这里是提前过滤）。
		if s.Group() != "" {
			continue
		}
		sessions = append(sessions, s)
	}
	n.sessMu.Unlock()
	if len(sessions) == 0 {
		return 0, nil
	}
	type result struct {
		ok  bool
		err error
	}
	results := make(chan result, len(sessions))
	live := 0
	sem := make(chan struct{}, 8) // 并发上限：多会话时避免瞬时打满本机套接字缓冲
	for _, s := range sessions {
		// 先滤掉已结束的会话：死会话的 SendMessage 必败且白白构造/加密帧
		select {
		case <-s.Done():
			continue
		default:
		}
		live++
		select {
		case sem <- struct{}{}:
			go func(s *session.Session) {
				defer func() { <-sem }()
				err := s.SendMessage(data)
				results <- result{err == nil, err}
			}(s)
		default:
			// 并发槽满时本条退化为同步发送（保证不无界开协程）
			err := s.SendMessage(data)
			results <- result{err == nil, err}
		}
	}
	var sent int
	var firstErr error
	for i := 0; i < live; i++ {
		r := <-results
		if r.ok {
			sent++
		} else if firstErr == nil {
			firstErr = r.err
		}
	}
	return sent, firstErr
}

// DisconnectPeer 主动断开与指定对端（数字 ID）的全部会话，返回实际关闭的会话数。
// 发起方向与被连方向的会话都在管理范围内；同时使该对端的在途自动重连作废。
func (n *Node) DisconnectPeer(peerID uint32) int {
	n.bumpWatchGen(peerID)
	n.sessMu.Lock()
	sessions := make([]*session.Session, 0, len(n.sessSet))
	for s := range n.sessSet {
		// 必须用 sessPeer（对端设备 ID）而不是 s.ID()：
		// s.ID() 是握手时生成的随机会话 ID，与设备身份无关。
		// 此前用它比较，导致本方法永远匹配不到任何会话、恒定返回 0
		// ——调用方以为"已断开"，实际连一条都没断。
		if n.sessPeer[s] == peerID {
			sessions = append(sessions, s)
		}
	}
	n.sessMu.Unlock()
	for _, s := range sessions {
		s.Close() // OnClosed 回调负责从 sessSet 移除并递减计数
	}
	return len(sessions)
}

// DisconnectAll 主动断开当前全部会话，返回关闭的会话数。
// 典型用途：应用退出前优雅下线、切换群组前清空连接。
// 与 Node.Close 不同：只关会话，节点继续运行，之后仍可 Connect/被连入；
// 全部在途自动重连一并作废。
func (n *Node) DisconnectAll() int {
	n.bumpWatchGen(0)
	n.sessMu.Lock()
	sessions := make([]*session.Session, 0, len(n.sessSet))
	for s := range n.sessSet {
		sessions = append(sessions, s)
	}
	n.sessMu.Unlock()
	for _, s := range sessions {
		s.Close()
	}
	return len(sessions)
}

// bumpWatchGen 递增重连代数：peerID>0 只递增该对端的记录，0 递增全局代数。
// watchLink 在重连成功后核对自己启动时的代数，不一致则立即关闭新会话。
func (n *Node) bumpWatchGen(peerID uint32) {
	n.wgMu.Lock()
	if peerID == 0 {
		n.watchGlobalGen++
	} else {
		n.watchPeerGen[peerID]++
	}
	n.wgMu.Unlock()
}

// watchCancelled 返回自 gen 记录以来该对端（或全局）是否发生过主动断开。
func (n *Node) watchCancelled(gen uint64, globalGen uint64, peerID uint32) bool {
	n.wgMu.Lock()
	defer n.wgMu.Unlock()
	if n.watchGlobalGen != globalGen {
		return true
	}
	if n.watchPeerGen[peerID] != gen {
		return true
	}
	// 节点已关闭：重连无意义
	select {
	case <-n.closed:
		return true
	default:
	}
	return false
}

var defaultAPISecret atomic.Value // string：DLL 等外部宿主在启动前注入的信令 HMAC 密钥

// SetDefaultAPISecret 设置后续 StartNode 的默认信令 HMAC 密钥（须在启动节点前调用）。
func SetDefaultAPISecret(secret string) { defaultAPISecret.Store(secret) }

func getDefaultAPISecret() string {
	if v, ok := defaultAPISecret.Load().(string); ok {
		return v
	}
	return ""
}

// trackerURL 返回 swarm tracker HTTP 地址（p2pserver Web 端口）。
// 约定：Web 端口 = 服务器地址的 host + config.json 中 web_port（默认 9100）。
// 调用方可通过 Config.TrackerURL 覆盖。
// TrackerBase 返回管理/tracker 的 HTTP 基地址（无尾斜杠）。
//
// 对外导出：CLI 等集成方需要直接调用管理端点（群组登录、文件列表），
// 自行拼 URL 会重复这里的 host:port 推导逻辑。
func (n *Node) TrackerBase() string { return n.trackerURL() }

// SetTrackerURL 运行期覆盖 tracker 地址。
//
// 存在的理由：服务器 web_port 不一定等于默认的 9100，而注册响应里没有
// 该字段（协议 v1）。CLI 若无法指定，就只能靠约定猜端口——猜错时
// 群组管理命令会连到一个不存在的地址。
func (n *Node) SetTrackerURL(u string) {
	if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
		n.cfg.TrackerURL = u
	}
}

func (n *Node) trackerURL() string {
	if n.cfg.TrackerURL != "" {
		return n.cfg.TrackerURL
	}
	// 默认：host + 9100（web_port）。**这是约定，不是协议保证**：
	// 部署方改了 web_port 就必须通过 Config.TrackerURL 显式指定。
	host := n.cfg.Server
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if i := strings.LastIndexByte(host, ':'); i >= 0 && strings.Count(host, ":") == 1 {
		// 无端口的主机名（如 "127.0.0.1"），或形如 "host:" 的残缺输入
		host = host[:i]
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]" // IPv6 字面量作为 URL host 必须用方括号包裹
	}
	return "http://" + host + ":9100"
}

// ExportIdentity 导出节点当前身份信息（JSON，含 ID/KEY/密钥对），仅返回到内存，
// 框架自身不写任何文件。身份为一次性临时身份：每次启动自动注册获得新 ID/KEY。
func (n *Node) ExportIdentity() []byte {
	n.stMu.Lock()
	data, _ := jsonMarshal(n.st)
	n.stMu.Unlock()
	return data
}

func (n *Node) sessParams() session.Params {
	return n.sessParamsForGroup("")
}

// sessParamsForGroup 构造会话参数，并记录建连所用群组（空 = 设备 KEY 会话）。
// group 只在本端使用：随会话保存，供块供应器做"调用方是否有权取该共享"的判定；
// 它不会出现在任何线上报文中（群组名不上网，避免泄漏群组标识）。
func (n *Node) sessParamsForGroup(group string) session.Params {
	return session.Params{
		MTU:             n.cfg.MTU,
		DownloadDir:     n.cfg.DownloadDir,
		LatencyMode:     n.cfg.LatencyMode,
		Logf:            n.logf,
		Group:           group,
		MaxRecvFileSize: n.cfg.MaxRecvFileSize,
		// 本端协议版本随 HS1/HS2 末字节发出；门槛由调用方配置
		// （MinServerProto 的反向语义：本端要求对端至少是这个版本）。
		// 同上：ProtocolVersion 是 uint32 而握手字段是 uint8。
		// 当前是 1，但写成 clampProto 是为了让"某天协议版本涨过 255"
		// 这件事变成编译期就能想到的问题，而不是静默截断。
		ProtoVersion: clampProto(wire.ProtocolVersion),
		// MinServerProto 是 uint32 而握手字段是 uint8：直接转换会在
		// 配置 >255 时静默回绕（256 → 0 意味着"完全不校验"，比用户设的更松）。
		// 钳到 255 而不是回绕：宁可门槛高到无人能过（立刻可见地失败），
		// 也不要悄悄放松——后者看起来一切正常，实际门槛消失了。
		MinProtoVersion: clampProto(n.cfg.MinServerProto),
		// 会话文件传输（SendFile/接收）统一走节点限速器：
		// swarm 块服务/下载另有自己的 WaitUpload/WaitDownload，本钩子只覆盖此前无限速的文件传输路径
		RateLimit: func(upload bool, bytes int) {
			if upload {
				n.getLimits().WaitUpload(bytes)
			} else {
				n.getLimits().WaitDownload(bytes)
			}
		},
	}
}

// Connect 发起连接：输入对方 ID + KEY，自动验证、打洞、握手。
// 打洞失败时 err 为 *PunchError（含详细报告）。
func (n *Node) Connect(peerID uint32, key string) (*session.Session, *natdisco.Report, error) {
	return n.connect(peerID, key, true)
}

func (n *Node) reportConnect(challenge []byte, targetID uint32, isSwarm bool, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess bool, transport string, started time.Time) {
	if n.sigc == nil {
		return
	}
	duration := uint64(time.Since(started).Milliseconds())
	requestID := hex.EncodeToString(secure.RandomBytes(8))
	go func() {
		if err := n.sigc.ReportConnect(challenge, targetID, isSwarm, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess, transport, duration, requestID); err != nil {
			n.logf("连接结果上报失败: target=%d err=%v", targetID, err)
		}
	}()
}

// watchLink 的内部重连必须传 false——否则每次重连都会多拉起一个监视协程，
// 协程数量随断线次数指数增长（且重复触发续传）。
func (n *Node) connect(peerID uint32, key string, autoWatch bool) (*session.Session, *natdisco.Report, error) {
	started := time.Now()
	online, salt, challenge, err := n.sigc.ConnectChallenge(peerID)
	if err != nil {
		return nil, nil, fmt.Errorf("p2p: connect %d: %w", peerID, err)
	}
	if !online {
		return nil, nil, fmt.Errorf("p2p: 设备 %d 不在线", peerID)
	}
	nonce := secure.RandomBytes(16)
	proofHash := secure.KeyProofHash(key, salt)
	proof := secure.KeyProof(proofHash, joinProofMsg(challenge, peerID, nonce))
	devNAT, cands, err := n.sigc.ConnectReq(peerID, proof, nonce, challenge)
	if err != nil {
		return nil, nil, fmt.Errorf("p2p: connect %d: %w", peerID, err)
	}
	var reportOnce sync.Once
	udpAttempt := !n.cfg.DisableUDPPunch
	udpSuccess, udpTimeout := false, false
	tcpAttempt, tcpSuccess, tcpTimedOut := false, false, false
	sessionSuccess, transport := false, ""
	defer func() {
		reportOnce.Do(func() {
			n.reportConnect(challenge, peerID, false, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimedOut, sessionSuccess, transport, started)
		})
	}()
	n.logf("KEY 验证通过，开始打洞 -> 设备 %d（对端NAT: %s）", peerID, wire.NATName(devNAT))
	udpCands, tcpCands := splitCands(cands)

	// 阶段一：UDP 打洞（DisableUDPPunch 时跳过，直走 TCP 回退）
	var report *natdisco.Report
	var addr net.Addr
	if !n.cfg.DisableUDPPunch {
		punchKey := secure.PunchKeyForChallenge(key, challenge)
		puncher := natdisco.Start(n.ep, punchKey, addrsOf(udpCands), n.natType, devNAT, n.cfg.PunchTimeout)
		if !n.addPuncher(puncher) {
			puncher.Stop()
			udpTimeout = true
			return nil, report, errors.New("p2p: node closed")
		}
		defer n.removePuncher(puncher)
		addr, report = puncher.Wait()
		puncher.Stop()
		udpSuccess = addr != nil && report != nil && report.Success
		udpTimeout = addr == nil
	} else {
		report = &natdisco.Report{MyNAT: n.natType, PeerNAT: devNAT,
			Outcome: "已按配置跳过 UDP 打洞"}
	}
	if addr != nil {
		sess, err := session.InitiateWithChallenge(n.hub, n.ep, addr, key, challenge, n.sessParams())
		if err != nil {
			return nil, report, err
		}
		n.trackSession(sess, peerID)
		// 与入站/重连路径一致：主动 Connect 建立的会话同样通知应用
		if fn := n.onSessionOnce(); fn != nil {
			fn(sess)
		}
		sessionSuccess = true
		transport = "udp"
		if autoWatch && n.cfg.AutoReconnect {
			go n.watchLink(sess, peerID, key)
		}
		return sess, report, nil
	}

	// 阶段二：TCP 打洞回退（对用户无感知）
	n.logf("UDP 打洞未成功，自动尝试 TCP 直连 ...")
	tcpTimeout := n.cfg.TCPPunchTimeout
	if tcpTimeout <= 0 {
		tcpTimeout = 10 * time.Second
	}
	conn, tcpRep := tcpunch.Dial(tcpAddrs(tcpCands), tcpTimeout, n.closed, n.logf)
	tcpAttempt = true
	if tcpRep != nil {
		tcpSuccess = tcpRep.Success
		tcpTimedOut = !tcpRep.Success
	}
	if conn == nil {
		return nil, report, &PunchError{Report: report, TCPReport: tcpRep}
	}
	sep := endpoint.NewStreamEndpoint(conn)
	sep.SetHSHandler(func(typ byte, body []byte, addr net.Addr) {
		n.hub.DispatchT(sep, typ, body, addr)
	})
	n.logf("TCP 通路就绪，开始握手（本端 %s 对端 %s）", sep.LocalAddr(), conn.RemoteAddr())
	sess, err := session.InitiateWithChallenge(n.hub, sep, conn.RemoteAddr(), key, challenge, n.sessParams())
	if err != nil {
		_ = sep.Close()
		report.Outcome += "；UDP 失败后 TCP 通路已建立但握手未完成（KEY 不匹配？）"
		return nil, report, err
	}
	go func() { <-sess.Done(); _ = sep.Close() }() // 流端点随会话存活
	report.Outcome += "；UDP 打洞失败，已自动回退 TCP 直连"
	n.logf("TCP 直连成功（TCP 模式会话）")
	n.trackSession(sess, peerID)
	if fn := n.onSessionOnce(); fn != nil {
		fn(sess)
	}
	sessionSuccess = true
	transport = "tcp"
	if autoWatch && n.cfg.AutoReconnect {
		go n.watchLink(sess, peerID, key)
	}
	return sess, report, nil
}

// splitCands 按承载协议拆分候选。
func splitCands(cands []wire.Cand) (udp []net.UDPAddr, tcp []*net.TCPAddr) {
	for _, c := range cands {
		if c.Addr.IP == nil {
			continue
		}
		if c.Proto == wire.ProtoTCP {
			tcp = append(tcp, &net.TCPAddr{IP: c.Addr.IP, Port: c.Addr.Port})
		} else {
			udp = append(udp, c.Addr)
		}
	}
	return
}

func addrsOf(cands []net.UDPAddr) []net.UDPAddr { return cands }

func tcpAddrs(cands []*net.TCPAddr) []*net.TCPAddr { return cands }

// localCands 本机候选：UDP 局域网 + TCP 局域网（同端口异协议）。
func localCands(port int) []wire.Cand {
	var out []wire.Cand
	for _, a := range natdisco.LocalCandidates(port) {
		out = append(out, wire.Cand{Addr: a, Proto: wire.ProtoUDP})
		out = append(out, wire.Cand{Addr: a, Proto: wire.ProtoTCP})
	}
	return out
}

// tcpObserve 向服务器 TCP 观测端口拨入，上报本机 ID，
// 服务器记录该连接的源地址作为本机 TCP 公网映射候选。
func (n *Node) tcpObserve(serverAddr *net.UDPAddr) {
	d := net.Dialer{Timeout: 3 * time.Second}
	if la, ok := n.ep.LocalAddr().(*net.UDPAddr); ok && la.Port > 0 {
		d.LocalAddr = &net.TCPAddr{Port: la.Port}
	}
	conn, err := d.Dial("tcp", serverAddr.String())
	if err != nil {
		return
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], n.id.Load())
	if _, err := conn.Write(buf[:]); err != nil {
		_ = conn.Close()
		return
	}
	// 等服务器（读后即关）先发 FIN，本端被动关闭——本机不留 TIME_WAIT。
	// 否则本端主动 Close 会让本地端口（= UDP 端口）进入长达 60s 的
	// TIME_WAIT，期间 TCP 回退监听同号端口必然 EADDRINUSE（Linux 下
	// SO_REUSEADDR 越不过对端无 REUSEADDR 的 TIME_WAIT socket；Windows
	// 的 SO_REUSEADDR 语义宽松，因此该问题只在 Linux/CI 上暴露）。
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Read(make([]byte, 16)) // 读到 EOF 即服务器已关闭；超时也直接走 Close
	_ = conn.Close()
}

func (n *Node) addPuncher(p *natdisco.Puncher) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	select {
	case <-n.closed:
		return false
	default:
	}
	n.punchers[p] = true
	return true
}

func (n *Node) removePuncher(p *natdisco.Puncher) {
	n.mu.Lock()
	delete(n.punchers, p)
	n.mu.Unlock()
}

func (n *Node) trackSession(sess *session.Session, peerID uint32) {
	// Close 快照后新入站的会话会漏关：注册前先拒绝，入站握手在节点关闭后不再接入
	select {
	case <-n.closed:
		sess.Close()
		return
	default:
	}
	n.sessMu.Lock()
	n.sessSet[sess] = struct{}{}
	n.sessPeer[sess] = peerID
	n.sessMu.Unlock()
	n.sessCount.Add(1) // 此前从未写入，SessionCount() 恒为 0
	// swarm 块服务：所有会话统一接线到本机供应注册表（n.swarmFiles）。
	// 此前只有"主动连接 peer"一侧接线，且供应注册表无人写入——P2P 拉块从未真正工作。
	sess.SetSwarmProvider(n.serveSwarmChunkAuth)
	sess.OnClosed(func(err error) {
		n.sessMu.Lock()
		delete(n.sessSet, sess)
		delete(n.sessPeer, sess)
		n.sessMu.Unlock()
		n.sessCount.Add(-1)
	})
}

// AppendSwarmGroupKey 追加信任的 swarm 群组密钥（自动去重）。
// 参与（下载/分享）某群组时由框架自动调用；应用也可手动注入。
// 新增密钥后立即向 tracker 申报群组归属，管理台设备表“群组”列即时可见。
func (n *Node) AppendSwarmGroupKey(key string) {
	if key == "" {
		return
	}
	n.swarmMu.Lock()
	for _, k := range n.swarmKeys {
		if k == key {
			n.swarmMu.Unlock()
			return
		}
	}
	n.swarmKeys = append(n.swarmKeys, key)
	n.swarmMu.Unlock()
	n.announcePresence(key)
}

// announcePresence 向 tracker 申报本节点在群组中的存在（异步，失败静默：
// 服务器重启后由 reconnectLoop 的重新申报兜底）。
func (n *Node) announcePresence(key string) {
	if key == "" || n.id.Load() == 0 {
		return
	}
	if tc := swarm.NewTrackerClient(n.trackerURL(), key); tc != nil {
		go func() { _ = tc.Presence(n.id.Load(), key) }()
	}
}

// serveSwarmChunk 按本机供应注册表读取一个块（swarm 做种）。
// 上传限速与上传量公告在此统一生效（主动连接与入站两条 provider 路径共用）。
// serveSwarmChunkAuth 是 swarm 块供应器的授权入口：先判定调用方是否有权
// 拉取该共享，再转 serveSwarmChunk 读块。
//
// 授权规则（群组隔离）：
//   - 共享登记了群组 G（SwarmShare.Group != ""）→ 调用方会话必须也是用 G 建连的；
//   - 共享未登记群组（Group == ""）→ 允许任意会话（等价于公开共享）。
//
// 这条规则此前完全缺失：SetSwarmProvider 的无条件接线 + provider 回调里只有
// fileKey，导致任何能用设备 KEY 建立普通会话的节点，只要知道 fileKey（= 整包
// SHA-256，可从 tracker 枚举），就能拉走本机所有群组的共享内容——群组密钥
// 只防住了"能不能连上"，没防住"连上后能取什么"。
//
// 错误信息刻意不区分"文件不存在"与"无权访问"：否则可用来探测本机共享了
// 哪些 fileKey（枚举探测）。
func (n *Node) serveSwarmChunkAuth(fileKey string, chunkIndex int, group string) ([]byte, error) {
	n.swarmMu.Lock()
	sh := n.swarmFiles[fileKey]
	n.swarmMu.Unlock()
	if sh == nil {
		return nil, errSwarmChunkDenied
	}
	// 群组隔离：共享属于某个群组时，只接受同群组会话的请求。
	if sh.Group != "" && sh.Group != group {
		n.logf("swarm 拒绝越权取块: fileKey=%s 共享群组=%q 请求方群组=%q",
			fileKey[:min(16, len(fileKey))], sh.Group, group)
		return nil, errSwarmChunkDenied
	}
	return n.readSwarmChunk(fileKey, chunkIndex)
}

// errSwarmChunkDenied 统一的拒绝错误：不区分"未共享"与"无权访问"，
// 避免被用来枚举本机共享了哪些 fileKey。
var errSwarmChunkDenied = errors.New("file not shared")

// readSwarmChunk 读取一个块并通过限速/上传公告。调用方必须已通过
// serveSwarmChunkAuth 的授权判定（此函数不再重复校验）。
func (n *Node) readSwarmChunk(fileKey string, chunkIndex int) ([]byte, error) {
	n.swarmMu.Lock()
	sh := n.swarmFiles[fileKey]
	n.swarmMu.Unlock()
	if sh == nil || sh.Path == "" {
		return nil, errSwarmChunkDenied
	}
	f, err := os.Open(sh.Path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	// 块大小按登记清单的值（与块哈希的切分边界一致）；0 = 默认 256KB
	chunkSize := sh.ChunkSize
	if chunkSize <= 0 {
		chunkSize = swarm.DefaultChunkSize
	}
	data := make([]byte, chunkSize)
	off := int64(chunkIndex) * chunkSize
	rn, err := f.ReadAt(data, off)
	if err != nil && rn == 0 {
		return nil, fmt.Errorf("read chunk %d: %w", chunkIndex, err)
	}
	data = data[:rn]

	// 上传限速
	n.getLimits().WaitUpload(rn)

	// 上传量公告（节流：每累计一个块大小公告一次；群组取登记值）。
	// tracker 客户端来自共享对象复用：每次新建 *http.Client 会让高频供块
	// 路径（每块一次公告）彻底失去连接复用。
	n.swarmMu.Lock()
	sh.UploadedPending += uint64(rn)
	announceIt := sh.UploadedPending >= uint64(chunkSize)
	pending := sh.UploadedPending
	if announceIt {
		sh.UploadedPending = 0
	}
	totalUp := sh.TotalUploaded + pending
	if announceIt {
		sh.TotalUploaded = totalUp
	}
	var tc *swarm.TrackerClient
	if announceIt {
		tc = n.shareTracker(sh)
	}
	n.swarmMu.Unlock()
	if announceIt && tc != nil {
		bm := fullBitmap(len(sh.Manifest.ChunkHashes))
		go func() { _ = tc.AnnounceEx(fileKey, n.id.Load(), bm, totalUp, 0, 0, 0) }()
	}
	return data, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// watchLink 发起会话的断线自动重连：指数退避重试，重连成功后自动续传未完成文件。
// 主动断开（DisconnectPeer/DisconnectAll）会递增对应代数，使在途重连作废。
// 对端 BYE（ErrKicked）：宿主可经 Session.Err() 区分，自动重连行为不受影响——
// BYE 只是"对端会话此刻关闭"，发送方 Close/重启/丢包都会产生，不足以判定对端
// 永久拒绝本连接（自动续传等场景依赖重连）。
func (n *Node) watchLink(sess *session.Session, peerID uint32, key string) {
	<-sess.Done()
	if errors.Is(sess.Err(), session.ErrSessionClosed) {
		return // 本端主动关闭，不重连
	}
	// 记录启动时的重连代数：重连成功后发现代数已变（期间发生过主动断开），立即放弃
	n.wgMu.Lock()
	gen, globalGen := n.watchPeerGen[peerID], n.watchGlobalGen
	n.wgMu.Unlock()
	max := n.cfg.ReconnectAttempts
	if max <= 0 {
		max = 3
	}
	backoff := n.cfg.ReconnectBackoff
	if backoff <= 0 {
		backoff = 2 * time.Second
	}
	for i := 1; i <= max; i++ {
		// 退避等待与每轮重试前都核对代数：主动断开（DisconnectPeer/DisconnectAll）
		// 后绝不能再发起重连——不只是"重连成功后关掉"，而是根本不发起。
		if n.watchCancelled(gen, globalGen, peerID) {
			n.logf("检测到主动断开，终止自动重连 -> 设备 %d", peerID)
			return
		}
		select {
		case <-time.After(backoff):
		case <-n.closed:
			return
		}
		backoff *= 2
		n.logf("自动重连 (%d/%d) -> 设备 %d ...", i, max, peerID)
		// autoWatch=false：本函数接管新会话的监视，避免协程指数复制
		sess2, _, err := n.connect(peerID, key, false)
		if err != nil {
			n.logf("自动重连失败: %v", err)
			continue
		}
		if n.watchCancelled(gen, globalGen, peerID) {
			n.logf("重连成功但期间发生过主动断开，关闭新会话 -> 设备 %d", peerID)
			sess2.Close()
			return
		}
		for _, path := range sess.UnfinishedFiles() {
			n.logf("自动续传文件: %s", path)
			if _, err := sess2.SendFile(path); err != nil {
				n.logf("续传启动失败: %v", err)
			}
		}
		// trackSession 已在 connect 内完成（此前此处重复注册，OnClosed 多播下会双重清理）
		if fn := n.onSessionOnce(); fn != nil {
			fn(sess2)
		}
		go n.watchLink(sess2, peerID, key)
		return
	}
	n.logf("自动重连放弃（已尝试 %d 次）-> 设备 %d", max, peerID)
}

func (n *Node) handlePunchReqWithNonce(ctrlID uint32, ctrlPublic *net.UDPAddr, ctrlNAT uint8, challenge []byte, cands []wire.Cand, isSwarm bool) {
	requestKey := string(challenge)
	if requestKey == "" {
		requestKey = fmt.Sprintf("legacy:%d:%s", ctrlID, ctrlPublic)
	}
	n.mu.Lock()
	if _, exists := n.punchReqs[requestKey]; exists {
		n.mu.Unlock()
		return
	}
	n.punchReqs[requestKey] = struct{}{}
	n.mu.Unlock()

	go func() {
		defer func() {
			n.mu.Lock()
			delete(n.punchReqs, requestKey)
			n.mu.Unlock()
		}()

		// n.key 运行时可被 RotateKey 更新：读走 stMu 快照防竞态
		n.stMu.Lock()
		selfKey := n.key
		n.stMu.Unlock()
		authKeys := []string{selfKey}
		if isSwarm {
			n.swarmMu.Lock()
			if len(n.swarmKeys) > 0 {
				authKeys = append([]string(nil), n.swarmKeys...)
			}
			n.swarmMu.Unlock()
		}
		udpCands, _ := splitCands(cands)
		n.logf("收到连接请求: 发起方 %s（NAT: %s, swarm=%v）", ctrlPublic, wire.NATName(ctrlNAT), isSwarm)

		var punchers []*natdisco.Puncher
		for _, k := range authKeys {
			punchKey := secure.PunchKey(k)
			if len(challenge) > 0 {
				punchKey = secure.PunchKeyForChallenge(k, challenge)
			}
			p := natdisco.Start(n.ep, punchKey, udpCands, n.natType, ctrlNAT, n.cfg.PunchTimeout)
			n.mu.Lock()
			n.punchers[p] = true
			n.mu.Unlock()
			punchers = append(punchers, p)
		}
		defer func() {
			for _, p := range punchers {
				p.Stop()
				n.mu.Lock()
				delete(n.punchers, p)
				n.mu.Unlock()
				go func(p *natdisco.Puncher) {
					if _, rep := p.Wait(); rep != nil {
						n.logf("打洞应答统计: %s", rep.String())
					}
				}(p)
			}
		}()

		tcpTimeout := n.cfg.TCPPunchTimeout
		if tcpTimeout <= 0 {
			tcpTimeout = 10 * time.Second
		}
		hsID, hsCh := n.hub.Listen()
		defer n.hub.Unlisten(hsID)
		reportDone := make(chan *natdisco.Report, 1)
		go func() {
			_, report := punchers[0].Wait()
			reportDone <- report
		}()
		// TCP 回退监听为节点级共享：拨入连接各自成为 StreamEndpoint 并接入
		// 握手 hub，本 punch 经 HS1 事件的 Tr 字段认领属于自己的连接
		//（此前 per-punch 抢同一端口，并发 punch 第二个必 EADDRINUSE）。
		if n.ensureTCPPunchListener() == nil {
			n.logf("TCP 阶段未就绪: 本地监听 :%d 不可用", n.localPort)
		}

		deadline := time.Now().Add(n.cfg.PunchTimeout + tcpTimeout + 5*time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-n.closed:
				return
			case ev := <-hsCh:
				if ev.Type != wire.TypeHS1 {
					continue
				}
				tr := ev.Tr
				if tr == nil {
					tr = n.ep
				}
				var s *session.Session
				var err error
				for _, k := range authKeys {
					// 群组隔离的关键点：swarm 连接下命中的群组密钥**就是**群组名，
					// 必须随会话记录下来；否则供块时无法判断调用方属于哪个群组。
					// 设备 KEY 连接（isSwarm=false）群组为空，只能取公开共享。
					group := ""
					if isSwarm {
						group = k
					}
					p := n.sessParamsForGroup(group)
					if len(challenge) > 0 {
						s, err = session.RespondWithChallenge(n.hub, tr, ev.Body, ev.Addr, k, challenge, p)
					} else {
						s, err = session.Respond(n.hub, tr, ev.Body, ev.Addr, k, p)
					}
					if err == nil {
						break
					}
				}
				if err != nil {
					// 全部密钥均不匹配：该 HS1 不属于本 punch。共享监听下
					// 它可能是并发的另一个 punch 正在握手的对端（其 authKeys
					// 与本 punch 不同），因此只在尚无会话认领时才关闭该流，
					// 避免误伤归属方的握手。
					if sep, ok := tr.(*endpoint.StreamEndpoint); ok {
						sep.CloseIfIdle()
					}
					n.logf("握手失败（来自 %s）: %v", ev.Addr, err)
					continue
				}
				if sep, ok := tr.(*endpoint.StreamEndpoint); ok {
					// 会话存活期间保持流端点，会话结束即关闭
					go func() { <-s.Done(); _ = sep.Close() }()
				}
				// 入站会话的对端就是发起方 ctrlID（服务器已用设备 KEY 认证过
				// 该请求，因此该 ID 可信）。
				n.trackSession(s, ctrlID)
				if fn := n.onSessionOnce(); fn != nil {
					fn(s)
				}
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
		select {
		case report := <-reportDone:
			if report != nil && !report.Success {
				n.logf("与发起方 %s 的打洞失败（含 TCP 回退）", ctrlPublic)
			}
		default:
		}
	}()
}

func (n *Node) Close() {
	n.closeOnce.Do(func() {
		close(n.closed)

		// 停止心跳协程（此前 hbStop 从未关闭，Close 后协程与 10s ticker 常驻泄漏）
		n.sigc.StopHeartbeat()

		// 取消进行中的下载任务（写盘协程随之退出）
		n.dlMu.Lock()
		for tk := range n.dlTasks {
			tk.Cancel()
		}
		n.dlMu.Unlock()

		n.sessMu.Lock()
		sessions := make([]*session.Session, 0, len(n.sessSet))
		for s := range n.sessSet {
			sessions = append(sessions, s)
		}
		n.sessMu.Unlock()
		for _, s := range sessions {
			s.Close()
		}
		// trackSession 与本快照存在竞态：Close 快照后新入站的会话不在其中。
		// 二次重扫收取漏网者（trackSession 已在注册前检查 closed，这里的重扫是双保险）。
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			n.sessMu.Lock()
			leftover := make([]*session.Session, 0, len(n.sessSet))
			for s := range n.sessSet {
				leftover = append(leftover, s)
			}
			n.sessMu.Unlock()
			if len(leftover) == 0 {
				break
			}
			for _, s := range leftover {
				s.Close()
			}
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond) // 给 BYE 留出发送窗口

		n.mu.Lock()
		for p := range n.punchers {
			p.Stop()
		}
		n.punchers = make(map[*natdisco.Puncher]bool)
		n.mu.Unlock()

		// TCP 回退共享监听与在途拨入端点一并释放
		n.tcpPunchMu.Lock()
		ln := n.tcpPunchLn
		n.tcpPunchLn = nil
		eps := make([]*endpoint.StreamEndpoint, 0, len(n.tcpPunchEps))
		for tr := range n.tcpPunchEps {
			eps = append(eps, tr)
		}
		n.tcpPunchEps = make(map[*endpoint.StreamEndpoint]struct{})
		n.tcpPunchMu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
		for _, tr := range eps {
			_ = tr.Close()
		}

		_ = n.ep.Close()
	})
}

// ensureTCPPunchListener 返回节点级共享的 TCP 回退监听（懒创建）。
// 返回 nil 表示本地端口绑定失败（本连接无 TCP 回退可用，不影响 UDP 打洞）。
func (n *Node) ensureTCPPunchListener() net.Listener {
	select {
	case <-n.closed:
		return nil // 节点已关闭：不得重建监听（否则 accept 协程永久泄漏）
	default:
	}
	n.tcpPunchMu.Lock()
	defer n.tcpPunchMu.Unlock()
	if n.tcpPunchLn != nil {
		return n.tcpPunchLn
	}
	lc := tcpunch.PunchListenConfig()
	ln, err := lc.Listen(context.TODO(), "tcp", fmt.Sprintf(":%d", n.localPort))
	if err != nil {
		n.logf("TCP 回退监听 :%d 失败: %v", n.localPort, err)
		return nil
	}
	n.tcpPunchLn = ln
	go n.tcpPunchAcceptLoop(ln)
	return ln
}

// tcpPunchAcceptLoop 接受发起方拨入：每条连接独立成 StreamEndpoint 接入握手
// hub，由对应 punch 流程经 HS1 事件的 Tr 认领并在收尾时清理（非本 punch 的
// 连接随其 defer 兜底关闭）。端点登记进 tcpPunchEps，Node.Close 统一释放。
func (n *Node) tcpPunchAcceptLoop(ln net.Listener) {
	errBackoff := 0
	for {
		select {
		case <-n.closed:
			return
		default:
		}
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-n.closed:
				return
			default:
			}
			errBackoff++
			if errBackoff > 100 { // 持续错误退避，防 fd 耗尽时忙旋
				time.Sleep(10 * time.Millisecond)
			}
			continue
		}
		errBackoff = 0
		tr := endpoint.NewStreamEndpoint(conn)
		tr.SetHSHandler(func(typ byte, body []byte, addr net.Addr) {
			n.hub.DispatchT(tr, typ, body, addr)
		})
		n.tcpPunchMu.Lock()
		n.tcpPunchEps[tr] = struct{}{}
		n.tcpPunchMu.Unlock()
		go func(tr *endpoint.StreamEndpoint) {
			<-tr.Done() // 连接结束即出表，避免长期运行节点上登记表无界增长
			n.tcpPunchMu.Lock()
			delete(n.tcpPunchEps, tr)
			n.tcpPunchMu.Unlock()
		}(tr)
	}
}

// ---------- 小工具 ----------

// joinProofMsg 与服务器约定的证明消息布局：challenge(16) || targetID(LE u32) || nonce(16)。
func joinProofMsg(challenge []byte, targetID uint32, nonce []byte) []byte {
	msg := make([]byte, 0, 16+4+16)
	msg = append(msg, challenge...)
	msg = append(msg, byte(targetID), byte(targetID>>8), byte(targetID>>16), byte(targetID>>24))
	msg = append(msg, nonce...)
	return msg
}

// ServerProto 返回服务器声明的协议版本（0 = 未获取或服务器未声明）。
//
// 反向校验（Config.MinServerProto）只在启动时判一次；运行期仍可能需要知道
// "当前连的是哪个版本"，例如集成方要据此决定启用哪些可选功能。
func (n *Node) ServerProto() uint32 {
	n.serverProtoMu.RLock()
	defer n.serverProtoMu.RUnlock()
	return n.serverProto
}

// clampProto 把 uint32 门槛钳到 uint8 范围。
//
// 为什么不是直接 uint8(v)：>255 时会静默回绕（256 → 0 = 完全不校验），
// 用户设了严格门槛却得到"更松"的行为，而且看不出来。
// 钳到 255 则是"严格到无人能过"——立刻失败，肉眼可见。
func clampProto(v uint32) uint8 {
	if v > 255 {
		return 255
	}
	return uint8(v)
}
