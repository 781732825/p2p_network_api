// Package session 实现加密 P2P 会话：握手（发起/应答）、多通道可靠传输、
// 消息分帧与两级确认、大文件传输（断点续传）。
package session

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"p2p/pkg/endpoint"
	"p2p/pkg/rudp"
	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

// ErrSessionClosed 本端主动关闭。
var ErrSessionClosed = errors.New("p2p: session closed")

// ErrKicked 被对端主动断开（收到 BYE，如对端调用了 DisconnectPeer/DisconnectAll）。
// 宿主可据此区分"对端拒绝了本连接"（不应自动重连）与普通网络断开。
var ErrKicked = errors.New("p2p: closed by peer")

// ErrTimeout 对端无响应超时（死链检测触发，网络层面不可达）。
var ErrTimeout = errors.New("p2p: peer timeout")

// Params 会话参数。
type Params struct {
	MTU               int
	DownloadDir       string
	Logf              func(string, ...any)
	HeartbeatInterval time.Duration // 默认 5s
	DeadTimeout       time.Duration // 默认 15s
	LatencyMode       bool          // 低延迟模式：不做拥塞收敛（内网/专线建议开启）

	// RateLimit 会话内流量限速钩子（文件传输收发方向；nil = 不限速）。
	// upload=true 为发送方向，n 为本次字节数（同步阻塞直到配额可用）。
	RateLimit func(upload bool, n int)

	// MaxRecvFileSize 单次文件接收的大小上限（字节）。0 = 不限（保持向后兼容）。
	//
	// 为什么需要：接收路径此前只校验 hdr.Size >= 0，没有任何上限——对端可声明
	// 一个 100TB 的文件把接收方磁盘写满。OnFileRequest 钩子能拦，但它是可选的，
	// 未注册时是自动接收。
	//
	// 注意与消息上限（ctrlFrameMax 4MB）的区别：文件本来就是大对象，默认不限；
	// 面向不可信环境的宿主应显式设置（例如 16GB）。
	MaxRecvFileSize int64

	// ProtoVersion 本端协议版本（随 HS1/HS2 的末字节发出）。
	// 0 = 不声明（对端按最低版本处理）。
	ProtoVersion uint8

	// MinProtoVersion 对端协议版本的下限门槛：低于它则握手直接失败。
	// 0 = 不校验（默认，与服务器 min_api_version 默认 0 的理念一致：
	// 默认宽松，收紧是显式决策）。
	//
	// 为什么在握手里也要校验：信令注册只覆盖"上网关"这一道，
	// 已注册的旧客户端仍可能只跑 P2P 握手——只校验注册等于漏了一半。
	MinProtoVersion uint8

	// Group 建连时使用的群组密钥（swarm 群组会话）；空字串 = 设备 KEY 会话。
	// 会话层不理解群组语义，也不会把它发给对端——仅在握手时随本端密钥一起
	// 记录，供上层（api）在做“谁能取哪些共享块”的授权判定时使用。
	//
	// 为什么必须存在：此前块供应器（SwarmFileProvider）的回调里只有 fileKey，
	// 上层无法得知呼求方属于哪个群组，导致任何能建立设备会话的节点都能
	// 拉取本机全部群的共享块（越权）。
	Group string
}

func (p *Params) fill() {
	if p.MTU <= 0 {
		p.MTU = rudp.DefaultMTU
	}
	if p.HeartbeatInterval <= 0 {
		p.HeartbeatInterval = 5 * time.Second
	}
	if p.DeadTimeout <= 0 {
		p.DeadTimeout = 15 * time.Second
	}
}

// Channel 常量。
const (
	ChanControl uint16 = 0 // 双向控制/消息通道
)

// HandshakeTimeout 单次握手总时长。
const HandshakeTimeout = 12 * time.Second

// swarm chunk requests use fileKey(32B) + chunkIndex(4B LE).
const (
	swarmFileKeySize         = 32
	swarmChunkIndexSize      = 4
	swarmChunkReqSize        = swarmFileKeySize + swarmChunkIndexSize
	swarmChunkLenSize        = 4
	swarmChunkRespHeaderSize = swarmChunkReqSize + swarmChunkLenSize
)

// FileProgress 文件传输进度。
type FileProgress struct {
	FileID uint16
	Name   string
	Done   int64
	Total  int64
	Speed  float64 // 字节/秒
}

// FileResult 文件传输结果。
type FileResult struct {
	FileID uint16
	Name   string
	OK     bool
	Err    string
}

// Session 一条已建立的加密 P2P 会话。
type Session struct {
	id        uint32
	initiator bool
	tr        endpoint.PacketTransport
	mode      string
	remote    net.Addr
	p         Params

	sendCipher *secure.Cipher // 本端发送方向
	sendMu     sync.Mutex
	recvCipher *secure.Cipher // 本端接收方向

	connsMu sync.Mutex
	conns   map[uint16]*rudp.Conn
	nextCh  uint16

	startedAt time.Time
	lastRecv  atomic.Int64
	ticker    *time.Ticker
	closed    chan struct{}
	closeErr  atomic.Value
	closeOnce sync.Once

	// group 建连群组（来自 Params.Group，空 = 设备 KEY 会话）。
	// 只读：握手时确定，此后不变。用 atomic.Value 是为了不引入额外锁，
	// 且多个协程（供块协程/用户代码）会并发读取。
	group atomic.Value // string

	// socket 出口持续失败检测（writeOut 用）：首败时间戳，10s 窗口判定
	firstWriteErr   atomic.Int64
	lastWriteErrLog atomic.Int64

	// ---- 应用回调（经 callbacks.go 的导出方法设置，cbMu 保护） ----
	cbMu           sync.RWMutex
	onMessage      func(data []byte)
	onMessageSent  func(data []byte, err error)
	onFileProgress func(FileProgress)
	onFileDone     func(FileResult)
	onFileRequest  func(FileRequest) bool
	onClosed       []func(error) // 多播：api 层与 cgo/DLL 层各自注册，互不覆盖

	// ---- 控制通道 / 文件状态 ----
	fmu           sync.Mutex
	pendingAcks   map[uint32]chan error
	pendingResult map[uint16]chan FileResult
	resumeCh      map[uint16]chan resumeResp
	readers       map[uint16]bool
	finished      map[uint16]bool // 已结束（成功/失败）的接收通道（防 FIN 重传重复回调）
	sendFiles     map[uint16]*fileSend
	swarmProvider SwarmFileProvider
	swarmReqMu    sync.Mutex             // swarm 块请求等待表锁
	swarmReqWait  map[string]chan []byte // 键=请求前缀(fileKey32+idx4)，并发请求互不串扰
	ctrlSend      chan []byte
	dispCh        chan func()
	dispMu        sync.Mutex // 保护 dispStopped 与 dispCh 的入队
	dispStopped   bool       // 分发协程已退出：dispatch 改同步执行
	// swarm 块请求有界并发闸门：防止恶意/高频控制帧打爆协程与磁盘 I/O
	swarmSem chan struct{}
	badPkt   atomic.Uint64
	msgID    atomic.Uint32
}

func newSession(id uint32, initiator bool, tr endpoint.PacketTransport, remote net.Addr,
	kSend, kRecv *secure.Cipher, p Params) *Session {
	p.fill()
	if tr.Mode() == "tcp" {
		// TCP 自带保活：心跳降频，死链检测相应放宽
		//（此前这段在 Session 创建之后执行，修改的是局部拷贝，从未生效）
		if p.HeartbeatInterval < 15*time.Second {
			p.HeartbeatInterval = 15 * time.Second
		}
		if p.DeadTimeout < 45*time.Second {
			p.DeadTimeout = 45 * time.Second
		}
	}
	s := &Session{
		id:            id,
		initiator:     initiator,
		tr:            tr,
		mode:          tr.Mode(),
		remote:        remote,
		p:             p,
		sendCipher:    kSend,
		recvCipher:    kRecv,
		conns:         make(map[uint16]*rudp.Conn),
		closed:        make(chan struct{}),
		pendingAcks:   make(map[uint32]chan error),
		pendingResult: make(map[uint16]chan FileResult),
		resumeCh:      make(map[uint16]chan resumeResp),
		readers:       make(map[uint16]bool),
		finished:      make(map[uint16]bool),
		sendFiles:     make(map[uint16]*fileSend),
		ctrlSend:      make(chan []byte, 256),
		// 分发队列容量：64×4MB 消息 = 256MB 最坏峰值。此前 512 缓冲 +
		// 每条再拷贝一次可达 ~2GB；慢消费者靠 dispatch 阻塞背压而非堆内存。
		dispCh:   make(chan func(), 64),
		swarmSem: make(chan struct{}, 8),
	}
	s.group.Store(p.Group)
	if initiator {
		s.nextCh = 2 // 发起方占用偶数文件通道
	} else {
		s.nextCh = 1 // 应答方占用奇数文件通道
	}
	s.startedAt = time.Now()
	s.lastRecv.Store(time.Now().UnixNano())
	s.ticker = time.NewTicker(10 * time.Millisecond)
	go s.tickLoop()
	go s.controlLoop()
	go s.controlWriter()
	go s.dispatchLoop()
	return s
}

// dispatchLoop 在独立协程中串行执行用户回调：
// 即使回调阻塞（如在回调里 SendMessage），协议栈读循环也不会停摆，
// 从而杜绝"回调内发包 → 窗口满 → 读停 → ACK 不来 → 窗口永不打开"的死锁。
// dispatchLoop 串行执行用户回调（用户代码不必自己加锁）。
//
// 退出前必须把已入队的回调跑完：它们可能是终态通知（OnFileDone 失败）。
// 先置 dispStopped（持 dispMu）再排空，保证排空期间没有新的入队者；
// 之后 dispatch 一律走同步执行。
func (s *Session) dispatchLoop() {
	for {
		select {
		case fn := <-s.dispCh:
			fn()
		case <-s.closed:
			// 关停：拒绝新入队，然后把缓冲里剩余的跑完
			s.dispMu.Lock()
			s.dispStopped = true
			s.dispMu.Unlock()
			for {
				select {
				case fn := <-s.dispCh:
					fn()
				default:
					return
				}
			}
		}
	}
}

// dispatch 投递一个用户回调。
//
// 会话已关闭时不能简单放弃：终态回调（OnFileDone 失败、OnClosed）恰恰
// 产生在关闭路径上。例：sendFileLoop 的
// `case <-s.closed: finish(false, "session closed")` 经 dispatch 投递，
// 而 dispatchLoop 此时已退出——回调永远不执行，宿主的 OnFileDone 就
// 再也等不到（实测：中断后 30s 无回调，调用方永久挂起）。
//
// 所以关闭后必须**同步执行**，让 "回调一定送达" 成为接口承诺。
//
// 实现要点（这里不能用裸 select）：`select { case ch <- fn: case <-closed: }`
// 在两个 case 同时就绪时**随机**选，可能把回调塞进无人读取的缓冲通道，
// 恢复成丢回调。因此用 dispMu 把"是否还允许入队"与"入队动作"绑在一起：
//
//   - shutdown 先置 dispStopped（持锁），再 close(s.closed)
//   - dispatch 持锁检查 dispStopped；为真则同步执行，否则在锁内入队
//
// 于是"标志已置但回调还在缓冲里"的情况不存在；已入队的项由
// dispatchLoop 在退出前排空。
func (s *Session) dispatch(fn func()) {
	s.dispMu.Lock()
	if s.dispStopped {
		s.dispMu.Unlock()
		fn() // 分发协程已（或即将）退出：就地执行
		return
	}
	s.dispCh <- fn // 容量 64，且 dispMu 保证不并发阻塞写者
	s.dispMu.Unlock()
}

// controlWriter 独立发送控制通道的回执类帧（ACK/结果/续传偏移），
// 保证 controlLoop 的读取永不因发送窗口阻塞而停摆。
func (s *Session) controlWriter() {
	c := s.getConn(ChanControl)
	if c == nil {
		return // 会话已关闭
	}
	for {
		select {
		case b := <-s.ctrlSend:
			_, _ = c.Write(b)
		case <-s.closed:
			return
		}
	}
}

// ID 返回会话 ID。
func (s *Session) ID() uint32 { return s.id }

// Initiator 返回本端是否为连接发起方（true = 主动 Connect 侧；false = 被连入侧）。
func (s *Session) Initiator() bool { return s.initiator }

// Remote 返回对端地址。
func (s *Session) Remote() net.Addr { return s.remote }

// Transport 返回承载协议（"udp" / "tcp"，TCP 为打洞回退模式）。
func (s *Session) Transport() string { return s.mode }

func (s *Session) logf(f string, a ...any) {
	if s.p.Logf != nil {
		s.p.Logf("[会话%d] "+f, append([]any{s.id}, a...)...)
	}
}

// ---------- 通道管理 ----------

// maxConnsPerSession 单会话 rudp.Conn 数上限：已认证对端可伪造任意通道号制造
// 无限 Conn（每个含发送泵协程 + 4MB 窗口额度）+ 永久阻塞的读协程，构成资源消耗。
func maxConnsPerSession() int { return 64 }

func (s *Session) getConn(ch uint16) *rudp.Conn {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	c := s.conns[ch]
	if c == nil {
		// 已认证对端资源消耗防护：连接数超限时拒绝新通道（控制通道 0 恒放行）
		if ch != ChanControl && len(s.conns) >= maxConnsPerSession() {
			s.logf("通道数已达上限 %d，拒绝新通道 %d", maxConnsPerSession(), ch)
			return nil
		}
		p := rudp.DefaultParams()
		p.MTU = s.p.MTU
		if s.mode == "tcp" {
			// 流载体：TCP 已保证可靠，RUDP 只做排序/确认/窗口
			p.StreamMode = true
		}
		if s.p.LatencyMode {
			p.LatencyMode = true
			p.RTOMin = 100 * time.Millisecond
			p.RTOMax = time.Second
		}
		c = rudp.NewConn(ch, p, s.frameOut)
		s.conns[ch] = c
	}
	// 关闭竞态防护：shutdown 快照 conns 之后新建的 conn 不会被关闭，
	// 其发送泵 goroutine 会随会话引用链泄漏——发现已关闭立即回收
	select {
	case <-s.closed:
		delete(s.conns, ch)
		_ = c.Close()
		return nil
	default:
	}
	return c
}

func (s *Session) lookupConn(ch uint16) *rudp.Conn {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	return s.conns[ch]
}

// releaseFileChannel 回收文件通道：关闭 rudp 连接（发送泵协程随之退出）
// 并从会话连接表删除，通道号空间得以保住上限语义。
// 仅发送侧调用。
func (s *Session) releaseFileChannel(ch uint16) {
	s.connsMu.Lock()
	c := s.conns[ch]
	delete(s.conns, ch)
	s.connsMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// releaseRecvChannel 接收侧回收：立即关闭（发送泵退出），宽限期后出表。
// 不能立即删——迟到的重发 header 是数据帧，走 getConn 会重建连接并泄漏
// 发送泵；宽限 30s 覆盖重发窗口，出表时校验身份防止误删重建的新连接。
func (s *Session) releaseRecvChannel(ch uint16, c *rudp.Conn) {
	_ = c.Close()
	time.AfterFunc(30*time.Second, func() {
		s.connsMu.Lock()
		if s.conns[ch] == c {
			delete(s.conns, ch)
		}
		s.connsMu.Unlock()
	})
}

// allocChannel 分配本端拥有的文件通道号（发起方偶数、应答方奇数，避免冲突）。
// 通道号耗尽（回绕会撞控制通道 0 或破坏奇偶约定）时报错而非回绕。
func (s *Session) allocChannel() (uint16, error) {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	ch := s.nextCh
	if s.nextCh > 0xFFFF-2 {
		return 0, errors.New("p2p: channel numbers exhausted for this session")
	}
	s.nextCh += 2
	return ch, nil
}

// pktPool 出站包缓冲池（大于 64KB 的缓冲不归还，避免池被大帧占满）。
// partialBusy 正在接收的 .p2ppart 归一化路径 → 占用计数（同名并发接收互斥）。
// 包级而非 per-Session：跨会话接收同名文件此前互不可见，会交叉写坏同一 partial。
var (
	partialBusyMu sync.Mutex
	partialBusy   = make(map[string]int)
)

var pktPool = sync.Pool{New: func() any { b := make([]byte, 0, 2048); return &b }}

func (s *Session) getPkt() *[]byte { return pktPool.Get().(*[]byte) }
func (s *Session) putPkt(bp *[]byte) {
	if cap(*bp) <= 64<<10 {
		*bp = (*bp)[:0]
		pktPool.Put(bp)
	}
}

// writeOut 统一的 socket 出口：WriteTo 失败在此前被全部静默丢弃——TCP 回退断连后
// 心跳/数据/握手确认全无声失败，只能等 DeadTimeout 兜底且无日志线索。这里限速
// 记录；持续失败超过 10 秒（首败起算）才提前触发关闭——纯次数阈值会把活跃传输
// 时的秒级网络抖动放大成会话拆除，时间窗判定可扛瞬时中断、仍快于 DeadTimeout。
func (s *Session) writeOut(buf []byte) {
	if err := s.tr.WriteTo(buf, s.remote); err != nil {
		now := time.Now()
		if s.firstWriteErr.Load() == 0 {
			s.firstWriteErr.CompareAndSwap(0, now.UnixNano())
		}
		if now.Sub(time.Unix(0, s.lastWriteErrLog.Load())) > 5*time.Second {
			s.lastWriteErrLog.Store(now.UnixNano())
			s.logf("会话发送失败: %v", err)
		}
		if first := time.Unix(0, s.firstWriteErr.Load()); now.Sub(first) > 10*time.Second {
			s.firstWriteErr.Store(0) // 触发后复位，shutdown 幂等
			s.shutdown(fmt.Errorf("write failing for over 10s: %w", err))
		}
		return
	}
	s.firstWriteErr.Store(0)
}

// frameOut rudp 帧出口：加密 + 外层封装 + socket 发送（池化，稳态零分配）。
// 包布局: [wire头4][sessID4][ctr8][rudp帧 || GCM tag]，AAD = buf[4:16]。
func (s *Session) frameOut(f rudp.Frame) {
	bp := s.getPkt()
	buf := (*bp)[:0]
	buf = append(buf, 0, 0, 0, 0)
	wire.PutHeader(buf, wire.TypeData)
	buf = binary.LittleEndian.AppendUint32(buf, s.id)
	buf = binary.LittleEndian.AppendUint32(buf, 0)
	buf = binary.LittleEndian.AppendUint32(buf, 0)
	buf = rudp.AppendFrame(buf, &f)
	s.sendMu.Lock()
	ctr := s.sendCipher.BumpCtr()
	binary.LittleEndian.PutUint64(buf[8:16], ctr)
	sealed := s.sendCipher.SealInto(buf[16:16], ctr, buf[16:], buf[4:16])
	s.sendMu.Unlock()
	s.writeOut(buf[:16+len(sealed)])
	*bp = buf
	s.putPkt(bp)
}

// sendBeat 发送心跳（兼保活 NAT 映射）。
func (s *Session) sendBeat() {
	bp := s.getPkt()
	buf := (*bp)[:0]
	buf = append(buf, 0, 0, 0, 0)
	wire.PutHeader(buf, wire.TypeBeat)
	buf = binary.LittleEndian.AppendUint32(buf, s.id)
	buf = binary.LittleEndian.AppendUint32(buf, 0)
	buf = binary.LittleEndian.AppendUint32(buf, 0)
	s.sendMu.Lock()
	ctr := s.sendCipher.BumpCtr()
	binary.LittleEndian.PutUint64(buf[8:16], ctr)
	sealed := s.sendCipher.SealInto(buf[16:16], ctr, nil, buf[4:16])
	s.sendMu.Unlock()
	s.writeOut(buf[:16+len(sealed)])
	*bp = buf
	s.putPkt(bp)
}

// sendEncrypted 发送握手确认包（HS3/HS4）。
func (s *Session) sendEncrypted(typ byte, plaintext []byte) {
	bp := s.getPkt()
	buf := (*bp)[:0]
	buf = append(buf, 0, 0, 0, 0)
	wire.PutHeader(buf, typ)
	buf = binary.LittleEndian.AppendUint32(buf, s.id)
	buf = binary.LittleEndian.AppendUint32(buf, 0)
	buf = binary.LittleEndian.AppendUint32(buf, 0)
	s.sendMu.Lock()
	ctr := s.sendCipher.BumpCtr()
	binary.LittleEndian.PutUint64(buf[8:16], ctr)
	sealed := s.sendCipher.SealInto(buf[16:16], ctr, plaintext, buf[4:16])
	s.sendMu.Unlock()
	s.writeOut(buf[:16+len(sealed)])
	*bp = buf
	s.putPkt(bp)
}

// ---------- 收包 ----------

// Incoming 实现 endpoint.DataSink。
func (s *Session) Incoming(sessID uint32, ctr uint64, typ byte, aad, body []byte, addr net.Addr) {
	select {
	case <-s.closed:
		return
	default:
	}
	pt, err := s.recvCipher.Open(ctr, body, aad)
	if err != nil {
		// 采样限流：公网被扫描时不刷爆日志
		if n := s.badPkt.Add(1); n == 1 || n%1000 == 0 {
			s.logf("丢弃伪造/损坏包(累计 %d): %v", n, err)
		}
		return
	}
	s.lastRecv.Store(time.Now().UnixNano())
	if typ == wire.TypeBeat {
		return
	}
	f, err := rudp.UnmarshalFrameStrict(pt, s.p.MTU)
	if err != nil {
		s.logf("坏帧: %v", err)
		return
	}
	now := time.Now()
	if rudp.IsPureAck(f) {
		if c := s.lookupConn(f.Channel); c != nil {
			c.HandleAck(f.Ack, f.Sack, f.Wnd, now)
		}
		return
	}
	c := s.getConn(f.Channel)
	if c == nil {
		return // 会话已关闭（conn 已回收）
	}
	c.HandleFrame(f, now)
	c.HandleAck(f.Ack, f.Sack, f.Wnd, now)
	// 对端发起的文件通道：启动接收协程（对端通道奇偶性与本端相反）
	s.connsMu.Lock()
	parity := s.nextCh % 2
	s.connsMu.Unlock()
	if f.Channel != ChanControl && f.Channel%2 != parity {
		s.ensureFileReader(f.Channel)
	}
}

// ---------- 心跳与死链检测 ----------

// tickLoop 心跳、死链检测与通道周期任务（约 10ms 一次 tick）。
// 通道快照与 Tick 每 3 个 tick（~30ms）执行一次：RUDP 内部 deadline 粒度本就
// 远大于 10ms（延迟确认/重传计时），逐 tick 快照是每会话每秒 100 次锁竞争 +
// 分配，纯粹浪费；心跳/死链检测保持每 tick 检查。
func (s *Session) tickLoop() {
	lastBeat := time.Now()
	tickCount := 0
	for {
		select {
		case now := <-s.ticker.C:
			if now.Sub(lastBeat) >= s.p.HeartbeatInterval {
				lastBeat = now
				s.sendBeat()
			}
			last := time.Unix(0, s.lastRecv.Load())
			if now.Sub(last) > s.p.DeadTimeout {
				// 包装 ErrTimeout 保留判定细节：宿主用 errors.Is 区分关闭原因
				s.shutdown(fmt.Errorf("p2p: 对端无响应超时（%s 未收到任何包）%w", s.p.DeadTimeout, ErrTimeout))
				return
			}
			tickCount++
			if tickCount%3 != 0 {
				continue
			}
			s.connsMu.Lock()
			conns := make([]*rudp.Conn, 0, len(s.conns))
			for _, c := range s.conns {
				conns = append(conns, c)
			}
			s.connsMu.Unlock()
			for _, c := range conns {
				c.Tick(now)
			}
		case <-s.closed:
			return
		}
	}
}

// ---------- 关闭 ----------

// Close 主动关闭会话（尽力通知对端）。
func (s *Session) Close() { s.shutdown(ErrSessionClosed) }

func (s *Session) shutdown(err error) {
	s.closeOnce.Do(func() {
		if err == nil {
			err = ErrSessionClosed
		}
		s.closeErr.Store(err)
		s.sendBye() // 尽力通知
		close(s.closed)
		s.ticker.Stop()
		s.connsMu.Lock()
		conns := make([]*rudp.Conn, 0, len(s.conns))
		for _, c := range s.conns {
			conns = append(conns, c)
		}
		s.connsMu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
		s.tr.RemoveSink(s.id)
		// 唤醒所有等待者
		s.fmu.Lock()
		for id, ch := range s.pendingAcks {
			select {
			case ch <- err:
			default:
			}
			delete(s.pendingAcks, id)
		}
		for ch16, ch := range s.pendingResult {
			select {
			case ch <- FileResult{FileID: ch16, Err: "session closed"}:
			default:
			}
			delete(s.pendingResult, ch16)
		}
		s.fmu.Unlock()
		s.logf("会话关闭: %v", err)
		for _, cb := range s.getOnClosedList() {
			cb := cb
			go cb(err)
		}
	})
}

// UnfinishedFiles 返回未完成传输的文件本地路径（供断线重连后自动续传）。
func (s *Session) UnfinishedFiles() []string {
	s.fmu.Lock()
	defer s.fmu.Unlock()
	var out []string
	for _, sf := range s.sendFiles {
		if !sf.done && sf.path != "" {
			out = append(out, sf.path)
		}
	}
	return out
}

// Err 返回会话结束原因（未结束时返回 nil）。
func (s *Session) Err() error {
	if v, ok := s.closeErr.Load().(error); ok {
		return v
	}
	return nil
}

// Done 返回会话结束信号。
func (s *Session) Done() <-chan struct{} { return s.closed }

// sendBye 尽力而为的 BYE（不可靠，对端超时兜底）。
// 写入最多等待 500ms：窗口满 + 对端失联时 WriteFlush 的窗口等待没有
// 外部唤醒源，关闭流程绝不能被它卡死——超时后照常推进 shutdown，
// 残留写入方由随后的 conns.Close 的 cond.Broadcast 唤醒退出。
func (s *Session) sendBye() {
	cc := s.getConn(ChanControl)
	if cc == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		cc.WriteFlush(marshalCtrl(&FrameCtrl{Type: CtrlBye}), nil)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
	}
}

// serveSwarmChunk 处理 swarm 块请求：读本地文件、发响应。
func (s *Session) serveSwarmChunk(payload []byte) {
	fileKey, chunkIndex, ok := parseSwarmChunkRequest(payload)
	if !ok {
		return
	}
	provider := s.getSwarmProvider()
	if provider == nil {
		return
	}
	data, err := provider(fileKey, chunkIndex, s.Group())
	if err != nil {
		data = nil // 不可用
	}
	if uint64(len(data)) > uint64(ctrlFrameMax-swarmChunkRespHeaderSize) {
		s.logf("swarm chunk resp too large: %d", len(data))
		data = nil
	}
	// 响应 = 原始请求(36B) + dataLen(4B) + data
	resp := make([]byte, swarmChunkRespHeaderSize+len(data))
	copy(resp, payload)
	binary.LittleEndian.PutUint32(resp[swarmChunkReqSize:], uint32(len(data)))
	copy(resp[swarmChunkRespHeaderSize:], data)

	c := s.getConn(ChanControl)
	if c == nil {
		return // 会话已关闭：丢弃响应（请求方超时兜底）
	}
	if _, err := c.Write(marshalCtrl(&FrameCtrl{
		Type:    CtrlSwarmChunkResp,
		Payload: resp,
	})); err != nil {
		s.logf("swarm chunk resp write: %v", err)
	}
}

func parseSwarmChunkRequest(payload []byte) (fileKey string, chunkIndex int, ok bool) {
	if len(payload) != swarmChunkReqSize {
		return "", 0, false
	}
	rawChunkIndex := binary.LittleEndian.Uint32(payload[swarmFileKeySize:])
	if uint64(rawChunkIndex) > uint64(^uint(0)>>1) {
		return "", 0, false
	}
	return fmt.Sprintf("%x", payload[:swarmFileKeySize]), int(rawChunkIndex), true
}

// RequestSwarmChunkContext 向对端请求一个块，支持调用方取消。
func (s *Session) RequestSwarmChunkContext(ctx context.Context, fileKey string, chunkIndex int, timeout time.Duration) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fk, err := hex.DecodeString(fileKey)
	if err != nil || len(fk) != swarmFileKeySize {
		return nil, fmt.Errorf("bad file key")
	}
	if chunkIndex < 0 || uint64(chunkIndex) > uint64(^uint32(0)) {
		return nil, fmt.Errorf("bad chunk index")
	}
	req := make([]byte, swarmChunkReqSize)
	copy(req, fk)
	binary.LittleEndian.PutUint32(req[swarmFileKeySize:], uint32(chunkIndex))

	key := string(req)
	respCh := make(chan []byte, 1)
	s.swarmReqMu.Lock()
	if s.swarmReqWait == nil {
		s.swarmReqWait = make(map[string]chan []byte)
	}
	// 同键并发请求不得互相顶替：后到者注册独立 channel 并与先到者级联投递，
	// 否则任一方的 defer 会删掉对方的注册，双方都收不到响应。
	if prev, dup := s.swarmReqWait[key]; dup {
		s.swarmReqWait[key+"\x00"+fmt.Sprint(time.Now().UnixNano())] = respCh
		_ = prev // 先到者的 channel 仍在 map，响应到达时由 deliver 广播
	} else {
		s.swarmReqWait[key] = respCh
	}
	s.swarmReqMu.Unlock()
	defer func() {
		s.swarmReqMu.Lock()
		for k, ch := range s.swarmReqWait {
			if ch == respCh {
				delete(s.swarmReqWait, k)
			}
		}
		s.swarmReqMu.Unlock()
	}()

	c := s.getConn(ChanControl)
	if c == nil {
		return nil, fmt.Errorf("p2p: session closed")
	}
	f := FrameCtrl{Type: CtrlSwarmChunkReq, Payload: req}
	if _, err := c.Write(marshalCtrl(&f)); err != nil {
		return nil, err
	}

	select {
	case data := <-respCh:
		if data == nil {
			// nil = 对端拒绝（未共享 / 无权访问 / 读取失败）。不能返回空块，
			// 否则调用方会把零字节当成成功数据写入文件（静默损坏）。
			return nil, ErrSwarmChunkRejected
		}
		return data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(timeout):
		return nil, fmt.Errorf("swarm chunk %d timeout", chunkIndex)
	case <-s.closed:
		return nil, fmt.Errorf("session closed")
	}
}

// ErrSwarmChunkRejected 表示对端拒绝提供该块：未共享、请求方无权限（跨群组）
// 或读取失败。对端刻意不区分具体原因，避免被用来枚举其共享清单。
var ErrSwarmChunkRejected = errors.New("p2p: 对端拒绝提供该块（未共享或无权访问）")

// RequestSwarmChunk 向对端请求一个块（兼容旧 API，无显式取消）。
func (s *Session) RequestSwarmChunk(fileKey string, chunkIndex int, timeout time.Duration) ([]byte, error) {
	return s.RequestSwarmChunkContext(context.Background(), fileKey, chunkIndex, timeout)
}

// deliverSwarmChunkResp 按请求前缀投递 swarm 块响应（控制帧分发协程调用）。
// 同键的多个并发等待者全部投递（等待者各自 channel 缓冲 1 + default 丢弃）。
//
// dataLen == 0 表示对端明确拒绝（未共享 / 无权限 / 读取失败）：投递 nil 唤醒
// 等待者，由等待者侧转换为 ErrSwarmChunkRejected。此前 dataLen=0 被当作合法
// 空块返回，使越权取块在客户端表现为"下载成功但内容为零字节"（静默数据损坏）。
//
// 用 dataLen==0 作拒绝标记是安全的：TotalChunks 对任何非空文件都不会产生零长
// 块（最后一块至少 1 字节），而空文件本身没有可请求的块。
func (s *Session) deliverSwarmChunkResp(resp []byte) {
	if len(resp) < swarmChunkRespHeaderSize {
		return
	}
	rawDataLen := binary.LittleEndian.Uint32(resp[swarmChunkReqSize:])
	if uint64(rawDataLen) > uint64(ctrlFrameMax-swarmChunkRespHeaderSize) {
		return
	}
	dataLen := int(rawDataLen)
	if len(resp) != swarmChunkRespHeaderSize+dataLen {
		return
	}
	rejected := dataLen == 0
	prefix := resp[:swarmChunkReqSize]
	s.swarmReqMu.Lock()
	for k, ch := range s.swarmReqWait {
		if len(k) < swarmChunkReqSize || k[:swarmChunkReqSize] != string(prefix) {
			continue
		}
		delete(s.swarmReqWait, k)
		if rejected {
			select {
			case ch <- nil: // nil = 被拒绝，等待者转 ErrSwarmChunkRejected
			default:
			}
			continue
		}
		select {
		case ch <- resp[swarmChunkRespHeaderSize:]:
		default:
		}
	}
	s.swarmReqMu.Unlock()
}
