package endpoint

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"

	"p2p/pkg/wire"
)

var ErrStreamFrameTooLarge = errors.New("p2p: stream frame too large")

// PacketTransport 会话层所需的端点能力。
// UDP Endpoint 与 TCP 流端点（StreamEndpoint）均实现此接口，
// 使握手/会话代码对底层载体无感知（TCP 回退零改动复用）。
type PacketTransport interface {
	WriteTo(b []byte, addr net.Addr) error
	AddSink(sessID uint32, s DataSink)
	RemoveSink(sessID uint32)
	LocalAddr() net.Addr
	SetHSHandler(f func(typ byte, body []byte, addr net.Addr))
	// Mode 返回承载协议标识："udp" / "tcp"。
	Mode() string
}

// 编译期确认 UDP Endpoint 满足接口。
var _ PacketTransport = (*Endpoint)(nil)

// StreamEndpoint 将一条 TCP 连接适配为单会话端点：
// 写入 = 2 字节大端长度前缀 + 包体；读取循环按帧拆包并分发。
// HS* 事件交给握手 hub，DATA/BEAT 按 sessID 路由到会话。
type StreamEndpoint struct {
	conn net.Conn

	mu      sync.Mutex
	sinks   map[uint32]DataSink
	onHS    func(typ byte, body []byte, addr net.Addr)
	closed  bool
	writeMu sync.Mutex // TCP 写串行化

	wg   sync.WaitGroup
	done chan struct{}
	once sync.Once
}

// NewStreamEndpoint 创建流端点并启动读循环。
func NewStreamEndpoint(conn net.Conn) *StreamEndpoint {
	se := &StreamEndpoint{conn: conn, sinks: make(map[uint32]DataSink), done: make(chan struct{})}
	se.wg.Add(1)
	go se.readLoop()
	return se
}

// SetHSHandler 注册握手事件处理器。
func (e *StreamEndpoint) SetHSHandler(f func(typ byte, body []byte, addr net.Addr)) {
	e.mu.Lock()
	e.onHS = f
	e.mu.Unlock()
}

func (e *StreamEndpoint) AddSink(sessID uint32, s DataSink) {
	e.mu.Lock()
	e.sinks[sessID] = s
	e.mu.Unlock()
}

func (e *StreamEndpoint) RemoveSink(sessID uint32) {
	e.mu.Lock()
	delete(e.sinks, sessID)
	e.mu.Unlock()
}

func (e *StreamEndpoint) WriteTo(b []byte, _ net.Addr) error {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if len(b) > int(^uint16(0)) {
		return ErrStreamFrameTooLarge
	}
	if len(b) < wire.HeaderSz {
		return errors.New("p2p: stream frame too short")
	}
	streamDebugf("write typ=%d len=%d local=%v remote=%v", b[3], len(b), e.conn.LocalAddr(), e.conn.RemoteAddr())
	hdr := []byte{byte(len(b) >> 8), byte(len(b))}
	if err := writeFullConn(e.conn, hdr); err != nil {
		return err
	}
	return writeFullConn(e.conn, b)
}

func (e *StreamEndpoint) LocalAddr() net.Addr { return e.conn.LocalAddr() }

// Remote 返回对端地址。
func (e *StreamEndpoint) Remote() net.Addr { return e.conn.RemoteAddr() }

// Mode 承载协议标识。
func (e *StreamEndpoint) Mode() string { return "tcp" }

// Close 关闭底层连接并结束读循环。
func (e *StreamEndpoint) Close() error {
	e.once.Do(func() {
		e.mu.Lock()
		e.closed = true
		close(e.done)
		e.mu.Unlock()
	})
	return e.conn.Close()
}

// CloseIfIdle 仅在尚无会话认领该流端点时关闭它。
//
// TCP 回退监听是节点级共享的，一条 HS1 事件可能属于并发进行的另一个 punch；
// 失败方不能无条件 Close，否则会误伤归属方正在进行的握手。
// 一旦会话建立（AddSink），本端点即被认领，此调用成为空操作。
func (e *StreamEndpoint) CloseIfIdle() {
	e.mu.Lock()
	idle := len(e.sinks) == 0
	e.mu.Unlock()
	if idle {
		_ = e.Close()
	}
}

// Done 读循环退出信号。
func (e *StreamEndpoint) Done() <-chan struct{} {
	ch := make(chan struct{})
	go func() { e.wg.Wait(); close(ch) }()
	return ch
}

// readLoop 读取循环：2 字节大端长度前缀 + 包体，逐帧拆包分发。
func (e *StreamEndpoint) readLoop() {
	defer e.wg.Done()
	for {
		var hdr [2]byte
		if err := readFullConn(e.conn, hdr[:]); err != nil {
			e.once.Do(func() { close(e.done) })
			return
		}
		n := int(hdr[0])<<8 | int(hdr[1])
		if n == 0 {
			e.once.Do(func() { close(e.done) })
			return
		}
		buf := make([]byte, n)
		if err := readFullConn(e.conn, buf); err != nil {
			e.once.Do(func() { close(e.done) })
			return
		}
		e.dispatch(buf)
	}
}

func (e *StreamEndpoint) dispatch(b []byte) {
	typ, err := wire.ParseHeader(b)
	if err != nil {
		return
	}
	b = append([]byte(nil), b...) // 防止处理器异步消费时被复用
	body := b[wire.HeaderSz:]
	switch typ {
	case wire.TypeHS1, wire.TypeHS2, wire.TypeHS3, wire.TypeHS4:
		e.mu.Lock()
		h := e.onHS
		e.mu.Unlock()
		if h != nil {
			h(typ, body, e.conn.RemoteAddr())
		}
	case wire.TypeData, wire.TypeBeat:
		if len(body) < 12 {
			return
		}
		sessID := binary.LittleEndian.Uint32(body)
		ctr := binary.LittleEndian.Uint64(body[4:])
		e.mu.Lock()
		sink := e.sinks[sessID]
		e.mu.Unlock()
		if sink != nil {
			sink.Incoming(sessID, ctr, typ, b[4:16], body[12:], e.conn.RemoteAddr())
		}
	}
}

func readFullConn(c net.Conn, buf []byte) error {
	n := 0
	for n < len(buf) {
		k, err := c.Read(buf[n:])
		n += k
		if err != nil {
			return err
		}
		if k == 0 {
			return errors.New("no progress")
		}
	}
	return nil
}

func writeFullConn(w io.Writer, buf []byte) error {
	n := 0
	for n < len(buf) {
		k, err := w.Write(buf[n:])
		if k < 0 || k > len(buf)-n {
			return errors.New("p2p: invalid write count")
		}
		n += k
		if err != nil {
			return err
		}
		if k == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
