// Package rudp 实现可靠 UDP 传输：在单条 UDP 路径上提供多条有序可靠字节流（通道）。
//
// 语义对标 TCP：累计确认 + 选择性确认（SACK）、超时重传（RTT 自适应）+ 基于失序
// 证据的快速重传、滑动窗口流控（按字节计的接收缓冲）、慢启动 + AIMD 拥塞控制。
// 丢包重传完全由本层自动完成，上层无感知。
package rudp

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Stats 通道运行统计（供上层 stats/诊断功能读取）。
type Stats struct {
	BytesSent   uint64
	BytesRecv   uint64
	FramesSent  uint64
	FramesRecv  uint64
	Retransmits uint64
	SRTT        time.Duration
	RTTVar      time.Duration
	RTO         time.Duration
	CWND        int
	InFlight    int
	PeerWnd     int
	LossRate    float64 // 重传帧占比（0~1）
}

// 帧头 20 字节：Channel(2) Seq(4) Ack(4) Sack(4) Wnd(2) Flags(1) Rsv(1) Len(2)
const (
	FrameHeader = 20
	DefaultMTU  = 1200 // 单个 UDP 包上限（避免 IP 分片）

	FlagFIN = 0x01 // 序号占用型结束标记

	// StreamMode 对端失联逃生阈值：流模式无 RTO 重传，最老未确认段
	// 停滞超过该时长即判死通道，避免窗口满 + 对端死亡时写方永久阻塞。
	streamStallTimeout = 30 * time.Second
)

var (
	ErrClosed = errors.New("p2p: connection closed")
	ErrEOF    = io.EOF

	ErrFrameTooShort  = errors.New("p2p: frame too short")
	ErrFrameTruncated = errors.New("p2p: frame truncated")
	ErrFrameTrailing  = errors.New("p2p: frame has trailing data")
	ErrFrameReserved  = errors.New("p2p: frame reserved byte is non-zero")
	ErrFrameFlags     = errors.New("p2p: frame has unsupported flags")
	ErrFrameTooLarge  = errors.New("p2p: frame exceeds MTU")
	ErrInvalidMTU     = errors.New("p2p: invalid MTU")
)

// Frame 是一条通道上的一个传输帧。
type Frame struct {
	Channel uint16
	Seq     uint32 // 发送序号
	Ack     uint32 // 累计确认：小于该值的序号已全部收到
	Sack    uint32 // 选择性确认位图：Ack+1 .. Ack+32
	Wnd     uint16 // 接收窗口余量（包数）
	Flags   uint8
	Payload []byte
}

// IsPureAck 报告该帧是否不携带数据（不占用发送序号）。
func IsPureAck(f *Frame) bool { return len(f.Payload) == 0 && f.Flags&FlagFIN == 0 }

// AppendFrame 将帧追加到 dst（容量足够时零分配）。
func AppendFrame(dst []byte, f *Frame) []byte {
	dst = binary.LittleEndian.AppendUint16(dst, f.Channel)
	dst = binary.LittleEndian.AppendUint32(dst, f.Seq)
	dst = binary.LittleEndian.AppendUint32(dst, f.Ack)
	dst = binary.LittleEndian.AppendUint32(dst, f.Sack)
	dst = binary.LittleEndian.AppendUint16(dst, f.Wnd)
	dst = append(dst, f.Flags, 0)
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(f.Payload)))
	return append(dst, f.Payload...)
}

// MarshalFrame 编码一帧（测试/工具用；主路径经 AppendFrame）。
func MarshalFrame(f *Frame) []byte {
	return AppendFrame(nil, f)
}

func UnmarshalFrame(b []byte) (*Frame, error) {
	if len(b) < FrameHeader {
		return nil, errors.New("p2p: frame too short")
	}
	l := int(binary.LittleEndian.Uint16(b[18:]))
	if len(b) < FrameHeader+l {
		return nil, errors.New("p2p: frame truncated")
	}
	return &Frame{
		Channel: binary.LittleEndian.Uint16(b[0:]),
		Seq:     binary.LittleEndian.Uint32(b[2:]),
		Ack:     binary.LittleEndian.Uint32(b[6:]),
		Sack:    binary.LittleEndian.Uint32(b[10:]),
		Wnd:     binary.LittleEndian.Uint16(b[14:]),
		Flags:   b[16],
		Payload: b[FrameHeader : FrameHeader+l],
	}, nil
}

// UnmarshalFrameStrict parses exactly one frame using DefaultMTU unless an MTU
// is supplied. It rejects trailing bytes, non-zero reserved bits, unknown
// flags, and frames whose declared size exceeds the MTU. UnmarshalFrame
// remains compatibility-focused.
func UnmarshalFrameStrict(b []byte, mtu ...int) (*Frame, error) {
	limit := DefaultMTU
	if len(mtu) > 1 {
		return nil, ErrInvalidMTU
	}
	if len(mtu) == 1 {
		limit = mtu[0]
	}
	return UnmarshalFrameStrictMTU(b, limit)
}

// UnmarshalFrameStrictMTU is UnmarshalFrameStrict with an explicit MTU.
func UnmarshalFrameStrictMTU(b []byte, mtu int) (*Frame, error) {
	if mtu < FrameHeader {
		return nil, ErrInvalidMTU
	}
	if len(b) < FrameHeader {
		return nil, ErrFrameTooShort
	}
	if b[17] != 0 {
		return nil, ErrFrameReserved
	}
	if b[16]&^FlagFIN != 0 {
		return nil, ErrFrameFlags
	}
	l := int(binary.LittleEndian.Uint16(b[18:]))
	frameSize := FrameHeader + l
	if frameSize > mtu {
		return nil, ErrFrameTooLarge
	}
	if len(b) < frameSize {
		return nil, ErrFrameTruncated
	}
	if len(b) != frameSize {
		return nil, ErrFrameTrailing
	}
	return &Frame{
		Channel: binary.LittleEndian.Uint16(b[0:]),
		Seq:     binary.LittleEndian.Uint32(b[2:]),
		Ack:     binary.LittleEndian.Uint32(b[6:]),
		Sack:    binary.LittleEndian.Uint32(b[10:]),
		Wnd:     binary.LittleEndian.Uint16(b[14:]),
		Flags:   b[16],
		Payload: b[FrameHeader:frameSize],
	}, nil
}

// ---------- 参数 ----------

type Params struct {
	MTU             int           // 线上单包上限
	RecvBuf         int           // 每通道接收缓冲（字节）
	RTOMin          time.Duration // 重传超时下限
	RTOMax          time.Duration // 重传超时上限
	DelayedAck      time.Duration // 延迟确认间隔
	InitialWindow   int           // 初始拥塞窗口（包数）
	MaxRTXPerPacket int           // 单包最大重传次数（超过判死通道）
	LatencyMode     bool          // 低延迟模式：不做拥塞收敛，窗口直接对齐对端（内网/专线）
	StreamMode      bool          // 流载体模式：载体（TCP）已保证可靠，禁用 RUDP 层重传，仅保留确认/窗口/排序
}

func DefaultParams() Params {
	return Params{
		MTU:             DefaultMTU,
		RecvBuf:         4 << 20,
		RTOMin:          200 * time.Millisecond,
		RTOMax:          3 * time.Second,
		DelayedAck:      15 * time.Millisecond,
		InitialWindow:   16,
		MaxRTXPerPacket: 12,
	}
}

// Out 把一帧发给对端（实现方负责加密与 socket 写入；回调不得持有 Conn 内部锁）。
type Out func(Frame)

type segment struct {
	seq      uint32
	data     []byte
	fin      bool
	rtx      int // 已发送次数（1 = 首发）
	rttOK    bool
	sent     time.Time
	deadline time.Time
	sacked   bool
}

type flushReq struct {
	seq uint32
	fn  func(error)
}

type chunk struct{ data []byte }

// Conn 是一条通道上的可靠有序字节流（类似 TCP 连接，但复用同一 UDP 端点）。
type Conn struct {
	channel uint16
	p       Params
	payload int // 单帧最大载荷
	out     Out

	// sendQ 保证同一连接的帧按序上网：写泵、确认、重传都只入队，
	// 由专职 goroutine 依次调用 out。并发 sendto 会造成接收端乱序，
	// 触发不必要的 SACK 重传风暴。
	sendQ    chan Frame
	sendDone chan struct{}
	sendOnce sync.Once

	mu         sync.Mutex
	cond       *sync.Cond
	readQ      []chunk
	bufN       int                // 待读 + 失序缓存占用字节
	ooo        map[uint32]segment // 失序缓存（含 FIN 标记）
	expected   uint32
	eofPending bool
	readErr    error

	// 接收停滞判死：pushInOrder（持锁）发现越过接收缓冲上界时置位，
	// 由 HandleFrame 解锁后调 closeWith 完成判死（closeWith 会重入加锁）。
	pendingCloseErr error

	nextSeq    uint32
	unacked    map[uint32]*segment
	lowUnacked uint32
	highSacked uint32
	inflight   int
	peerWnd    int
	cwnd       float64
	ssthresh   float64
	rto        time.Duration
	srtt       time.Duration
	rttvar     time.Duration
	finQueued  bool
	finSeq     uint32
	writeErr   error
	flushQ     []flushReq
	needAck    bool
	ackDue     time.Time
	closed     bool

	bytesSent   atomic.Uint64
	bytesRecv   atomic.Uint64
	framesSent  atomic.Uint64
	framesRecv  atomic.Uint64
	retransmits atomic.Uint64
}

func NewConn(channel uint16, p Params, out Out) *Conn {
	if p.MTU <= 0 {
		p = DefaultParams()
	}
	payload := p.MTU - FrameHeader
	if payload < 64 {
		payload = 64
	}
	c := &Conn{
		channel:  channel,
		p:        p,
		payload:  payload,
		out:      out,
		ooo:      make(map[uint32]segment),
		unacked:  make(map[uint32]*segment),
		peerWnd:  64,
		cwnd:     float64(p.InitialWindow),
		ssthresh: 1 << 30,
		rto:      300 * time.Millisecond,
	}
	c.cond = sync.NewCond(&c.mu)
	c.sendQ = make(chan Frame, 4096)
	c.sendDone = make(chan struct{})
	go func() {
		for {
			select {
			case f, ok := <-c.sendQ:
				if !ok {
					return
				}
				c.out(f)
			case <-c.sendDone:
				// 连接已关闭：排空残余帧后退出
				for {
					select {
					case f := <-c.sendQ:
						c.out(f)
					default:
						return
					}
				}
			}
		}
	}()
	return c
}

// Channel 返回通道号。
func (c *Conn) Channel() uint16 { return c.channel }

// ---------- 发送 ----------

// Write 阻塞写入：数据全部进入发送窗口后返回（不等待对端确认）。
func (c *Conn) Write(b []byte) (int, error) {
	return c.write(b, nil)
}

// WriteFlush 异步写入并注册"传输级送达"回调：对端确认收到（累计或 SACK）后触发，
// 通道关闭或出错时以错误触发。契约：回调恰好触发一次——即便写入在入口即失败
// （通道已死）也会同步以错误触发；依赖回调收尾的调用方因此不会挂死。
func (c *Conn) WriteFlush(b []byte, onFlush func(error)) int {
	n, _ := c.write(b, onFlush)
	return n
}

// CloseWrite 发送 FIN（占一个序号），本端不再写入；对端读尽缓冲后得到 EOF。
func (c *Conn) CloseWrite() { c.sendFIN() }

func (c *Conn) write(b []byte, onFlush func(error)) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	var frames []Frame
	var flushSeq uint32
	// writeErr 出口：回调尚未入 flushQ（注册在正常路径末尾），必须就地以
	// 错误触发一次，保证"回调恰好一次"契约。
	writeErr := func(n int, err error) (int, error) {
		c.mu.Unlock()
		if onFlush != nil {
			onFlush(err)
		}
		return n, err
	}
	c.mu.Lock()
	if err := c.writeBlocked(); err != nil {
		return writeErr(0, err)
	}
	total := len(b)
	n := 0
	for n < total {
		// 逐块检查发送窗口，满了就等待确认释放
		for {
			wnd := int(c.cwnd)
			if c.p.LatencyMode || int(c.peerWnd) < wnd {
				wnd = int(c.peerWnd)
			}
			if wnd < 1 {
				wnd = 1
			}
			if c.inflight < wnd {
				break
			}
			// 关键：等待前必须把已创建的帧发上线，
			// 否则帧滞留在本地、对端无数据可确认，只能靠 RTO 兜底
			if len(frames) > 0 {
				c.mu.Unlock()
				c.sendAll(frames)
				frames = frames[:0]
				c.mu.Lock()
				if err := c.writeBlocked(); err != nil {
					return writeErr(n, err)
				}
			}
			c.cond.Wait()
			if err := c.writeBlocked(); err != nil {
				return writeErr(n, err)
			}
		}
		sz := total - n
		if sz > c.payload {
			sz = c.payload
		}
		// 时间戳按段现取：cond.Wait 等 ACK 后创建的段若沿用入口处的旧时间，
		// 大写（>cwnd×payload）+ 高 RTT 链路下会"出生即过期"引发伪重传
		now := time.Now()
		seg := &segment{
			seq:      c.nextSeq,
			data:     append([]byte(nil), b[n:n+sz]...),
			rtx:      1,
			rttOK:    true,
			sent:     now,
			deadline: now.Add(c.rto),
		}
		c.unacked[seg.seq] = seg
		c.inflight++
		c.nextSeq++
		frames = append(frames, c.dataFrame(seg))
		c.framesSent.Add(1)
		c.bytesSent.Add(uint64(len(seg.data)))
		n += sz
	}
	flushSeq = c.nextSeq - 1
	if onFlush != nil {
		c.flushQ = append(c.flushQ, flushReq{seq: flushSeq, fn: onFlush})
	}
	c.mu.Unlock()
	c.sendAll(frames)
	return n, nil
}

func (c *Conn) writeBlocked() error {
	if c.writeErr != nil {
		return c.writeErr
	}
	if c.closed || c.finQueued {
		return ErrClosed
	}
	return nil
}

func (c *Conn) sendFIN() {
	var frames []Frame
	c.mu.Lock()
	if !c.finQueued && !c.closed {
		c.finQueued = true
		c.finSeq = c.nextSeq
		c.nextSeq++
		now := time.Now()
		seg := &segment{seq: c.finSeq, fin: true, rtx: 1, sent: now, deadline: now.Add(c.rto)}
		c.unacked[seg.seq] = seg
		c.inflight++
		frames = append(frames, c.dataFrame(seg))
	}
	c.mu.Unlock()
	c.sendAll(frames)
}

// Close 立即终止通道：唤醒所有阻塞者，未确认数据以错误回调。
func (c *Conn) Close() error { return c.closeWith(ErrClosed) }

func (c *Conn) closeWith(err error) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.sendOnce.Do(func() { close(c.sendDone) }) // 让发送协程退出
	if err == nil {
		err = ErrClosed
	}
	if c.writeErr == nil {
		c.writeErr = err
	}
	if c.readErr == nil {
		c.readErr = err
	}
	fq := c.flushQ
	c.flushQ = nil
	c.cond.Broadcast()
	c.mu.Unlock()
	for _, f := range fq {
		f.fn(err)
	}
	return nil
}

// dataFrame 组装数据帧，捎带本端确认信息（类 TCP 捎带 ACK）。
// 调用方必须持有 c.mu。
func (c *Conn) dataFrame(seg *segment) Frame {
	f := Frame{
		Channel: c.channel,
		Seq:     seg.seq,
		Ack:     c.expected,
		Sack:    c.sackBits(),
		Wnd:     c.recvWnd(),
		Payload: seg.data,
	}
	if seg.fin {
		f.Flags = FlagFIN
	}
	return f
}

func (c *Conn) ackFrame() Frame {
	return Frame{
		Channel: c.channel,
		Ack:     c.expected,
		Sack:    c.sackBits(),
		Wnd:     c.recvWnd(),
	}
}

func (c *Conn) sackBits() uint32 {
	var bits uint32
	for i := 0; i < 32; i++ {
		if _, ok := c.ooo[c.expected+uint32(i)+1]; ok {
			bits |= 1 << uint(i)
		}
	}
	return bits
}

func (c *Conn) recvWnd() uint16 {
	free := c.p.RecvBuf - c.bufN
	n := free / (c.payload + FrameHeader)
	if n < 1 {
		n = 1 // 永不为 0，避免零窗口死锁（满时靠对端重传逐步挤入）
	}
	if n > 65535 {
		n = 65535
	}
	return uint16(n)
}

func (c *Conn) sendAll(frames []Frame) {
	for _, f := range frames {
		select {
		case c.sendQ <- f:
		case <-c.sendDone:
			return
		}
	}
}

// ---------- 接收 ----------

// Read 阻塞读取有序数据。对端 FIN 且缓冲读尽时返回 io.EOF。
func (c *Conn) Read(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if len(c.readQ) > 0 {
			ch := &c.readQ[0]
			n := copy(b, ch.data)
			ch.data = ch.data[n:]
			c.bufN -= n
			if len(ch.data) == 0 {
				c.readQ = c.readQ[1:]
			}
			c.cond.Broadcast()
			return n, nil
		}
		if c.readErr == nil && c.eofPending {
			c.readErr = ErrEOF
		}
		if c.readErr != nil {
			return 0, c.readErr
		}
		c.cond.Wait()
	}
}

// handleFrame 处理对端来帧（已解密）。只处理数据/重复帧部分；确认字段由 handleAck 处理。
func (c *Conn) HandleFrame(f *Frame, now time.Time) {
	var frames []Frame
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	switch {
	case f.Seq == c.expected:
		c.framesRecv.Add(1)
		c.bytesRecv.Add(uint64(len(f.Payload)))
		// 按序到达
		if f.Flags&FlagFIN != 0 {
			c.eofPending = true
			c.expected++
			// 必须唤醒可能已阻塞的 Read：FIN 是"再无数据"的最终信号，
			// 而 Read 只在 Wait 前检查 eofPending。此前这里漏了 Broadcast，
			// 导致 FIN 晚于 Read 进入 Wait 时，Read 永久挂死
			// （表现为 TestEOFAfterFIN 偶发超时，1/20 量级）。
			c.cond.Broadcast()
		} else if len(f.Payload) > 0 {
			c.pushInOrder(f.Payload)
			c.expected++
		} else {
			c.expected++
		}
		c.drainOOO()
		c.needAck = true
		c.ackDue = now.Add(c.p.DelayedAck)
	case f.Seq > c.expected:
		c.framesRecv.Add(1)
		c.bytesRecv.Add(uint64(len(f.Payload)))
		// 失序：缓存并立即确认，促使对端快速重传缺失段
		if _, ok := c.ooo[f.Seq]; !ok {
			if c.bufN+len(f.Payload) <= c.p.RecvBuf {
				cp := append([]byte(nil), f.Payload...)
				c.ooo[f.Seq] = segment{data: cp, fin: f.Flags&FlagFIN != 0}
				c.bufN += len(cp)
			}
		}
		c.needAck = true
		c.ackDue = now
	default:
		// 重复帧（对端重传，说明它没收到我们的确认）：立即重发确认
		c.needAck = true
		c.ackDue = now
	}
	if c.needAck && !now.Before(c.ackDue) {
		frames = append(frames, c.ackFrame())
		c.needAck = false
	}
	stall := c.pendingCloseErr
	c.mu.Unlock()
	if stall != nil {
		_ = c.closeWith(stall)
		return
	}
	c.sendAll(frames)
}

// recvStallSlack 按序接收队列的余量：正常满窗在途即接近 RecvBuf，
// 只在明显越过已通告窗口（读方停滞却持续收新数据）时判死。
const recvStallSlack = 64 << 10

// pushInOrder 按序入读队列。
// 失序路径有 RecvBuf 约束（HandleFrame ooo 分支）而按序路径此前无上界：
// 读方停滞（用户回调占满分发协程等）时窗口被压到最小值 1 仍持续接收，
// 每通道内存无界增长。越过上界判死通道——宁可响亮失败也不无界吃内存。
// 须持锁调用；判死交由 HandleFrame 解锁后执行（closeWith 会重入加锁）。
func (c *Conn) pushInOrder(data []byte) {
	if c.pendingCloseErr == nil && c.bufN+len(data) > c.p.RecvBuf+recvStallSlack {
		c.pendingCloseErr = errors.New("p2p: receive stalled (reader not draining)")
	}
	c.readQ = append(c.readQ, chunk{data: append([]byte(nil), data...)})
	c.bufN += len(data)
	c.cond.Broadcast()
}

// pushInOrderFromOOO 把失序缓存中的段转入按序读队列：这些字节在入缓存时已计入
// bufN，这里只挪位置不得再计一次（否则失序场景下 bufN 永久虚高，接收窗口坍缩）。
func (c *Conn) pushInOrderFromOOO(data []byte) {
	c.readQ = append(c.readQ, chunk{data: data})
	c.cond.Broadcast()
}

func (c *Conn) drainOOO() {
	for {
		s, ok := c.ooo[c.expected]
		if !ok {
			return
		}
		delete(c.ooo, c.expected)
		if s.fin {
			c.eofPending = true
			c.expected++
			// 同 HandleFrame 按序分支：置 eofPending 后必须唤醒阻塞的 Read。
			c.cond.Broadcast()
			return
		}
		if len(s.data) > 0 {
			c.pushInOrderFromOOO(s.data)
		}
		c.expected++
	}
}

// ---------- 确认处理 ----------

// handleAck 处理来帧中的确认字段（每个来帧都携带最新 ack/sack/wnd）。
func (c *Conn) HandleAck(ack, sack uint32, wnd uint16, now time.Time) {
	var frames []Frame
	var flushed []flushReq
	var rtxList []*segment
	grow := 0
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.peerWnd = int(wnd)
	if c.peerWnd < 1 {
		c.peerWnd = 1
	}
	// SACK 标记（仅记录新增项，供下方 O(释放数) 清理）
	var newSacked []uint32
	for i := 0; i < 32; i++ {
		if sack&(1<<uint(i)) == 0 {
			continue
		}
		seq := ack + uint32(i) + 1
		if seg, ok := c.unacked[seq]; ok && !seg.sacked {
			seg.sacked = true
			newSacked = append(newSacked, seq)
			if seq > c.highSacked {
				c.highSacked = seq
			}
		}
	}
	// 确认释放：累计部分自 lowUnacked 前向推进 + 本轮新增 SACK 项
	var rttSample time.Duration
	haveSample := false
	free := func(seg *segment) {
		delete(c.unacked, seg.seq)
		c.inflight--
		if seg.rttOK && seg.rtx == 1 {
			rttSample = now.Sub(seg.sent) // 多个样本取最后一个（一次快照）
			haveSample = true
		}
		grow++
	}
	if diff := ack - c.lowUnacked; diff < 1<<31 { // 防回绕
		// 前跳距离以上限距离为界：超过意味着 ack 乱造（在途序号不可能这么远），
		// 持锁空转数十亿次 map 查找会冻结整个会话。
		// 合法前跳最大为 len(unacked) + 32：缺口之后的段可能已先被 SACK 位图
		// （32 位）释放出 unacked，不再计入长度——若上限只按 len(unacked) 计，
		// 补齐缺口后对端回的最终累计 ACK 会被误判为乱造而整帧丢弃，缺口段只能
		// RTO 重传直至超限强杀通道。多出的 32 覆盖全部已被 SACK 释放的段。
		if diff > uint32(len(c.unacked))+32+1 {
			c.mu.Unlock()
			return
		}
		for seq := c.lowUnacked; seq != ack; seq++ {
			if seg, ok := c.unacked[seq]; ok {
				free(seg)
			}
		}
		c.lowUnacked = ack
	}
	for _, seq := range newSacked {
		if seg, ok := c.unacked[seq]; ok {
			free(seg)
		}
	}
	// flush 回调（传输级送达：累计确认或 SACK 证实已收到）
	for len(c.flushQ) > 0 {
		fq := c.flushQ[0]
		acked := fq.seq < ack
		if !acked {
			if seg, ok := c.unacked[fq.seq]; !ok {
				acked = true
			} else {
				acked = seg.sacked
			}
		}
		if !acked {
			break
		}
		c.flushQ = c.flushQ[1:]
		flushed = append(flushed, fq)
	}
	if haveSample {
		c.updateRTT(rttSample)
	}
	if c.p.LatencyMode {
		// 低延迟模式：不做拥塞收敛，窗口对齐对端接收能力
		if int(c.cwnd) < c.peerWnd {
			c.cwnd = float64(c.peerWnd)
		}
	} else {
		for i := 0; i < grow; i++ {
			if c.cwnd < c.ssthresh {
				c.cwnd++
			} else {
				c.cwnd += 1.0 / c.cwnd
			}
		}
	}
	// SACK 快速重传：未确认段的后面第 3 个包已被确认收到 ⇒ 判定该段丢失
	// （流载体模式跳过：TCP 自会重传，RUDP 层重发是浪费）。
	// 扫描范围限定在 SACK 位图视野（ack+32）内：位图之外的段来自更早的帧、
	// 其 sacked 标记早已落定，逐 ACK 全区间扫描到 highSacked 是纯浪费
	//（大窗口丢包期 CPU 放大 + 无谓重复重传）。缺口只可能 ≥ 当前累计 ack
	//（小于 ack 的段已被确认释放），故 [lowUnacked, ack+32) 恰是有效全区间。
	highest := c.highSacked
	// 扫描守卫与上方累计确认释放同构：模 2^32 距离内 ack 领先才扫。
	// 陈旧 ack（落后 lowUnacked 半圈以上）直接跳过；步进等值终止
	// （seq != ack+33）在回绕点附近依然正确，裸比较则会漏扫。
	if highest > 0 && !c.p.StreamMode && ack-c.lowUnacked < 1<<31 {
		limit := ack + 33
		for seq := c.lowUnacked; seq != limit; seq++ {
			seg, ok := c.unacked[seq]
			if !ok || seg.sacked {
				continue
			}
			if highest >= seq+3 && now.Sub(seg.sent) >= c.rto/4 {
				seg.sent = now
				seg.rtx++
				seg.rttOK = false
				seg.deadline = now.Add(c.rto)
				rtxList = append(rtxList, seg)
			}
		}
	}
	for _, seg := range rtxList {
		frames = append(frames, c.dataFrame(seg))
		c.framesSent.Add(1)
		c.retransmits.Add(1)
	}
	c.cond.Broadcast() // 窗口可能已打开
	c.mu.Unlock()
	for _, fq := range flushed {
		fq.fn(nil)
	}
	c.sendAll(frames)
}

func (c *Conn) updateRTT(sample time.Duration) {
	if sample <= 0 {
		return
	}
	if c.srtt == 0 {
		c.srtt = sample
		c.rttvar = sample / 2
	} else {
		diff := c.srtt - sample
		if diff < 0 {
			diff = -diff
		}
		c.rttvar = time.Duration(0.75*float64(c.rttvar)) + time.Duration(0.25*float64(diff))
		c.srtt = time.Duration(0.875*float64(c.srtt)) + time.Duration(0.125*float64(sample))
	}
	rto := c.srtt + 4*c.rttvar
	if rto < c.p.RTOMin {
		rto = c.p.RTOMin
	}
	if rto > c.p.RTOMax {
		rto = c.p.RTOMax
	}
	c.rto = rto
}

// ---------- 周期任务 ----------

// Tick 由会话定时器驱动（约 10ms 一次）：超时重传、延迟确认。
func (c *Conn) Tick(now time.Time) {
	var frames []Frame
	c.mu.Lock()
	if !c.closed {
		if c.needAck && !now.Before(c.ackDue) {
			frames = append(frames, c.ackFrame())
			c.needAck = false
		}
		if c.p.StreamMode {
			// 流载体：可靠由载体保证，无需 RTO 重传/拥塞坍缩；但必须保留
			// 对端失联逃生——窗口满 + 对端死亡时 WriteFlush 的 cond.Wait
			// 没有任何唤醒来源，会话将永久卡死。最老未确认段超过
			// streamStallTimeout 仍未被确认即判死关闭（closeWith 会
			// 广播唤醒全部等待者）。
			if len(c.unacked) > 0 {
				var oldest time.Time
				for _, seg := range c.unacked {
					if oldest.IsZero() || seg.sent.Before(oldest) {
						oldest = seg.sent
					}
				}
				if now.Sub(oldest) >= streamStallTimeout {
					c.mu.Unlock()
					_ = c.closeWith(errors.New("p2p: stream stalled (peer unresponsive)"))
					return
				}
			}
			c.mu.Unlock()
			c.sendAll(frames)
			return
		}
		rtoFired := false
		var over []*segment
		for _, seg := range c.unacked {
			if now.After(seg.deadline) {
				over = append(over, seg)
			}
		}
		for _, seg := range over {
			if seg.rtx >= c.p.MaxRTXPerPacket {
				c.mu.Unlock()
				_ = c.closeWith(errors.New("p2p: retransmit limit exceeded"))
				return
			}
			// 连续第二次超时才判定真实拥塞（首次重传可能是调度/GC 抖动导致的伪超时）
			if seg.rtx >= 2 && !rtoFired && !c.p.LatencyMode {
				rtoFired = true
				c.ssthresh = float64(c.inflight) / 2
				if c.ssthresh < float64(c.p.InitialWindow) {
					c.ssthresh = float64(c.p.InitialWindow)
				}
				c.cwnd = float64(c.p.InitialWindow) / 2
			}
			seg.rtx++
			seg.rttOK = false
			backoff := c.rto << uint(seg.rtx-1)
			if backoff > c.p.RTOMax {
				backoff = c.p.RTOMax
			}
			seg.deadline = now.Add(backoff)
			frames = append(frames, c.dataFrame(seg))
			c.framesSent.Add(1)
			c.retransmits.Add(1)
		}
	}
	c.mu.Unlock()
	c.sendAll(frames)
}

// ---------- 状态查询 ----------

// Stats 返回通道运行统计快照。
func (c *Conn) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := Stats{
		BytesSent:   c.bytesSent.Load(),
		BytesRecv:   c.bytesRecv.Load(),
		FramesSent:  c.framesSent.Load(),
		FramesRecv:  c.framesRecv.Load(),
		Retransmits: c.retransmits.Load(),
		SRTT:        c.srtt,
		RTTVar:      c.rttvar,
		RTO:         c.rto,
		CWND:        int(c.cwnd),
		InFlight:    c.inflight,
		PeerWnd:     c.peerWnd,
	}
	if total := st.FramesSent; total > 0 {
		st.LossRate = float64(st.Retransmits) / float64(total)
	}
	return st
}

// Buffered 返回当前可立即读取的字节数。
func (c *Conn) Buffered() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, ch := range c.readQ {
		n += len(ch.data)
	}
	return n
}
