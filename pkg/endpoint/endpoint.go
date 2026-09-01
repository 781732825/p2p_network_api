// Package endpoint 管理客户端唯一的 UDP socket：
// 信令（对服务器）、打洞探测、握手、已建立会话的数据包都在它上面复用与分发。
package endpoint

import (
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"p2p/pkg/wire"
)

// DataSink 是一个已建立会话对加密数据包的接收入口。
type DataSink interface {
	// Incoming 收到该会话的一个加密包（DATA/BEAT）。
	// aad = 包前 16 字节（外层包头+会话ID+计数器，参与 GCM 认证），body = 密文。
	Incoming(sessID uint32, ctr uint64, typ byte, aad, body []byte, addr net.Addr)
}

// Endpoint 封装单 socket 的读循环与分发。
type Endpoint struct {
	conn net.PacketConn

	mu          sync.RWMutex
	onSign      func(*wire.SignFrame, net.Addr)
	onPunch     map[int]func(nonce, tag []byte, addr net.Addr)
	nextPunchID int
	onHS        func(typ byte, body []byte, addr net.Addr)
	sinks       map[uint32]DataSink

	closed atomic.Bool
	wg     sync.WaitGroup
}

func New(conn net.PacketConn) *Endpoint {
	e := &Endpoint{conn: conn, sinks: make(map[uint32]DataSink), onPunch: make(map[int]func(nonce, tag []byte, addr net.Addr))}
	e.wg.Add(1)
	go e.readLoop()
	return e
}

func (e *Endpoint) SetSignalingHandler(f func(*wire.SignFrame, net.Addr)) {
	e.mu.Lock()
	e.onSign = f
	e.mu.Unlock()
}

// AddPunchHandler 追加一个打洞探测处理器，返回用于注销的 ID。
func (e *Endpoint) AddPunchHandler(f func(nonce, tag []byte, addr net.Addr)) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	id := e.nextPunchID
	e.nextPunchID++
	e.onPunch[id] = f
	return id
}

// RemovePunchHandler 注销打洞探测处理器（会话结束后必须调用，防止泄漏放大流量）。
func (e *Endpoint) RemovePunchHandler(id int) {
	e.mu.Lock()
	delete(e.onPunch, id)
	e.mu.Unlock()
}

func (e *Endpoint) SetHSHandler(f func(typ byte, body []byte, addr net.Addr)) {
	e.mu.Lock()
	e.onHS = f
	e.mu.Unlock()
}

func (e *Endpoint) AddSink(sessID uint32, s DataSink) {
	e.mu.Lock()
	e.sinks[sessID] = s
	e.mu.Unlock()
}

func (e *Endpoint) RemoveSink(sessID uint32) {
	e.mu.Lock()
	delete(e.sinks, sessID)
	e.mu.Unlock()
}

// WriteTo 原始发送。
func (e *Endpoint) WriteTo(b []byte, addr net.Addr) error {
	_, err := e.conn.WriteTo(b, addr)
	return err
}

func (e *Endpoint) LocalAddr() net.Addr { return e.conn.LocalAddr() }

// Mode 承载协议标识。
func (e *Endpoint) Mode() string { return "udp" }

func (e *Endpoint) Close() error {
	if e.closed.Swap(true) {
		return nil
	}
	return e.conn.Close()
}

func (e *Endpoint) Done() <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(ch)
	}()
	return ch
}

func (e *Endpoint) readLoop() {
	defer e.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, addr, err := e.conn.ReadFrom(buf)
		if err != nil {
			if e.closed.Load() {
				return
			}
			// 持久错误（网卡失效/路由丢失）退避，避免 100% CPU 忙旋
			time.Sleep(10 * time.Millisecond)
			continue
		}
		e.dispatch(buf[:n], addr)
	}
}

func (e *Endpoint) dispatch(b []byte, addr net.Addr) {
	typ, err := wire.ParseHeader(b)
	if err != nil {
		return
	}
	// 关键：读缓冲会被下一个包复用，而处理器多为异步消费，
	// 因此分发给处理器前必须复制一份。
	b = append([]byte(nil), b...)
	body := b[wire.HeaderSz:]
	switch typ {
	case wire.TypeSignaling:
		e.mu.RLock()
		h := e.onSign
		e.mu.RUnlock()
		if h == nil {
			return
		}
		if sf, err := wire.UnmarshalSignStrict(body); err == nil {
			h(sf, addr)
		}
	case wire.TypePunch:
		if len(body) != secure_PunchNonce+secure_TagSize {
			return
		}
		e.mu.RLock()
		handlers := make([]func(nonce, tag []byte, addr net.Addr), 0, len(e.onPunch))
		for _, h := range e.onPunch {
			handlers = append(handlers, h)
		}
		e.mu.RUnlock()
		for _, h := range handlers {
			h(body[:secure_PunchNonce], body[secure_PunchNonce:secure_PunchNonce+secure_TagSize], addr)
		}
	case wire.TypeHS1, wire.TypeHS2, wire.TypeHS3, wire.TypeHS4:
		e.mu.RLock()
		h := e.onHS
		e.mu.RUnlock()
		if h != nil {
			h(typ, body, addr)
		}
	case wire.TypeData, wire.TypeBeat:
		if len(body) < 12 {
			return
		}
		sessID := binary.LittleEndian.Uint32(body)
		ctr := binary.LittleEndian.Uint64(body[4:])
		e.mu.RLock()
		sink := e.sinks[sessID]
		e.mu.RUnlock()
		if sink != nil {
			sink.Incoming(sessID, ctr, typ, b[4:16], body[12:], addr)
		}
	}
}

// 占位常量引用，避免 endpoint 直接依赖 secure 包（真实值一致）。
const (
	secure_PunchNonce = 8
	secure_TagSize    = 16
)

// BuildData 组装加密数据包外层（sessID + ctr + 密文）。
func BuildData(typ byte, sessID uint32, ctr uint64, ciphertext []byte) []byte {
	out := make([]byte, wire.HeaderSz+12+len(ciphertext))
	wire.PutHeader(out, typ)
	binary.LittleEndian.PutUint32(out[4:], sessID)
	binary.LittleEndian.PutUint64(out[8:], ctr)
	copy(out[wire.HeaderSz+12:], ciphertext)
	return out
}
