package session

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"p2p/pkg/endpoint"
	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

// ---------- 握手事件分发 ----------

type hsEvent struct {
	Type byte
	Body []byte
	Addr net.Addr
	Tr   endpoint.PacketTransport // 事件来源通路（nil = 默认 UDP 端点）
}

// HSHub 把 endpoint 上的握手包分发给进行中的握手任务。
type HSHub struct {
	mu        sync.Mutex
	next      int64
	listeners map[int64]chan hsEvent
}

func NewHSHub() *HSHub {
	return &HSHub{listeners: make(map[int64]chan hsEvent)}
}

// Bind 把 hub 挂到默认端点（UDP）的握手分发。
func (h *HSHub) Bind(tr endpoint.PacketTransport) {
	tr.SetHSHandler(h.Dispatch)
}

func (h *HSHub) Dispatch(typ byte, body []byte, addr net.Addr) {
	h.dispatch(nil, typ, body, addr)
}

// DispatchT 分发来自指定通路（如 TCP 流端点）的握手事件。
func (h *HSHub) DispatchT(tr endpoint.PacketTransport, typ byte, body []byte, addr net.Addr) {
	h.dispatch(tr, typ, body, addr)
}

func (h *HSHub) dispatch(tr endpoint.PacketTransport, typ byte, body []byte, addr net.Addr) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.listeners {
		select {
		case ch <- hsEvent{Type: typ, Body: body, Addr: addr, Tr: tr}:
		default:
		}
	}
}

func (h *HSHub) Listen() (int64, chan hsEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := h.next
	h.next++
	ch := make(chan hsEvent, 16)
	h.listeners[id] = ch
	return id, ch
}

func (h *HSHub) Unlisten(id int64) {
	h.mu.Lock()
	delete(h.listeners, id)
	h.mu.Unlock()
}

// ---------- 版本协商 ----------

// ErrProtoTooLow 对端协议版本低于本端门槛。
var ErrProtoTooLow = errors.New("p2p: peer protocol version too low")

// protoOK 判定对端版本是否达到门槛。min == 0 表示不校验。
func protoOK(peer, min uint8) bool { return peer >= min }

// protoLowErr 构造可读错误：带上两个数字，与服务器端 protoRejectMsg 同格式。
// 集成方/CLI 直接展示这个字符串，因此文案必须自解释。
func protoLowErr(peer, min uint8) error {
	return fmt.Errorf("%w: 版本过低，最低接入通信协议的版本是:%d，当前通信协议版本是:%d",
		ErrProtoTooLow, min, peer)
}

// ---------- 发起方握手 ----------

// Initiate 发起方：打洞确认后调用，完成加密握手并返回会话。
// key 为对端 KEY（与应答端一致）。
func Initiate(hub *HSHub, tr endpoint.PacketTransport, remote net.Addr, key string, p Params) (*Session, error) {
	return initiateWithHSKey(hub, tr, remote, secure.HandshakeKey(key), p)
}

// InitiateWithChallenge 使用服务器连接 challenge 派生本次握手密钥。
func InitiateWithChallenge(hub *HSHub, tr endpoint.PacketTransport, remote net.Addr, key string, challenge []byte, p Params) (*Session, error) {
	return initiateWithHSKey(hub, tr, remote, secure.HandshakeKeyForChallenge(key, challenge), p)
}

func initiateWithHSKey(hub *HSHub, tr endpoint.PacketTransport, remote net.Addr, hsKey []byte, p Params) (*Session, error) {
	h1, priv, err := secure.NewHS1(hsKey, p.ProtoVersion)
	if err != nil {
		return nil, err
	}
	listenID, hsCh := hub.Listen()
	defer hub.Unlisten(listenID)

	pkt := hsPacket(wire.TypeHS1, secure.MarshalHS1(h1))
	deadline := time.Now().Add(HandshakeTimeout)
	var h2 *secure.HS2
	writeFails := 0
	for time.Now().Before(deadline) {
		if err := tr.WriteTo(pkt, remote); err != nil {
			// 同应答方：链路已断就不该把整个握手窗口耗完
			writeFails++
			if writeFails >= 3 {
				return nil, fmt.Errorf("p2p: 握手中止（传输层不可用）: %w", err)
			}
		} else {
			writeFails = 0
		}
		select {
		case ev := <-hsCh:
			if ev.Type == wire.TypeHS2 && matchHS(ev, tr, remote) {
				if h2, err = secure.UnmarshalHS2(ev.Body); err == nil {
					goto gotHS2
				}
				// 畸形 HS2（扫描/损坏包）：静默忽略继续等待真实应答，
				// 此前直接 return —— 握手窗口内收到一个坏包即握手失败
			}
		case <-time.After(time.Second):
		}
	}
	return nil, errors.New("p2p: 握手超时（未收到 HS2，请检查 KEY 是否正确）")
gotHS2:
	// 应答方的版本也要校验：本端可能比服务器新，也可能被要求
	// 连一个协议更低的节点（反向门槛由调用方通过 Params 传入）。
	if !protoOK(h2.Proto, p.MinProtoVersion) {
		return nil, protoLowErr(h2.Proto, p.MinProtoVersion)
	}
	_, kI2R, kR2I, err := secure.FinishHS2(hsKey, h1, h2, priv)
	if err != nil {
		return nil, err
	}
	sessID := beUint32(secure.RandomBytes(4))
	kSend, err := secure.NewCipher(kI2R, 1)
	if err != nil {
		return nil, err
	}
	kRecv, err := secure.NewCipher(kR2I, 2)
	if err != nil {
		return nil, err
	}
	s := newSession(sessID, true, tr, remote, kSend, kRecv, p)

	// HS3（加密确认 + 会话 ID），重试直至收到 HS4
	confirm := make([]byte, 4+3)
	copy(confirm, sessID4(sessID))
	copy(confirm[4:], "HS3")
	deadline = time.Now().Add(HandshakeTimeout)
	for time.Now().Before(deadline) {
		s.sendEncrypted(wire.TypeHS3, confirm)
		select {
		case ev := <-hsCh:
			if ev.Type != wire.TypeHS4 || !matchHS(ev, tr, remote) {
				continue
			}
			confirmedID, ok := decryptHSConfirmation(kRecv, ev.Body, "HS4")
			if ok && confirmedID == sessID {
				tr.AddSink(sessID, s)
				return s, nil
			}

		case <-time.After(time.Second):
		}
	}
	s.shutdown(errors.New("p2p: 握手超时（未收到 HS4）"))
	return nil, errors.New("p2p: 握手超时（未收到 HS4）")
}

// ---------- 应答方握手 ----------

// Respond 应答方：收到合法 HS1 后调用，完成握手并返回会话。
func Respond(hub *HSHub, tr endpoint.PacketTransport, h1body []byte, from net.Addr, key string, p Params) (*Session, error) {
	return respondWithHSKey(hub, tr, h1body, from, secure.HandshakeKey(key), p)
}

// RespondWithChallenge 使用服务器连接 challenge 派生本次握手密钥。
func RespondWithChallenge(hub *HSHub, tr endpoint.PacketTransport, h1body []byte, from net.Addr, key string, challenge []byte, p Params) (*Session, error) {
	return respondWithHSKey(hub, tr, h1body, from, secure.HandshakeKeyForChallenge(key, challenge), p)
}

func respondWithHSKey(hub *HSHub, tr endpoint.PacketTransport, h1body []byte, from net.Addr, hsKey []byte, p Params) (*Session, error) {
	h1, err := secure.UnmarshalHS1(h1body)
	if err != nil {
		return nil, err
	}
	// 对端版本门槛：低于门槛直接拒绝，不建立会话。
	// 放在 RespondHS2 之前——拒绝时不必消耗 X25519 运算，也不回 HS2。
	if !protoOK(h1.Proto, p.MinProtoVersion) {
		return nil, protoLowErr(h1.Proto, p.MinProtoVersion)
	}
	h2, shared, err := secure.RespondHS2(hsKey, h1, h1.Tag, p.ProtoVersion)
	if err != nil {
		return nil, err
	}
	kI2R, kR2I := secure.FinishHS1(shared, h1.Nonce, h2.Nonce)
	kSend, err := secure.NewCipher(kR2I, 2)
	if err != nil {
		return nil, err
	}
	kRecv, err := secure.NewCipher(kI2R, 1)
	if err != nil {
		return nil, err
	}

	listenID, hsCh := hub.Listen()
	defer hub.Unlisten(listenID)
	pkt := hsPacket(wire.TypeHS2, secure.MarshalHS2(h2))
	var s *Session
	deadline := time.Now().Add(HandshakeTimeout)
	resend := time.NewTicker(time.Second)
	defer resend.Stop()
	// 传输层出错时中止：此前 `_ = tr.WriteTo(...)` 丢弃错误，
	// 底层已断（TCP 关闭 / UDP socket 关闭）时仍会把 12s 握手窗口耗完——
	// 应答方协程与 hsCh 监听都白等一轮，客户端那边只能看到"握手超时"，
	// 而真实原因是链路已断。连续 3 次写失败视为传输不可用。
	writeFails := 0
	for time.Now().Before(deadline) {
		if err := tr.WriteTo(pkt, from); err != nil {
			writeFails++
			if writeFails >= 3 {
				if s != nil {
					s.shutdown(err)
				}
				return nil, fmt.Errorf("p2p: 握手中止（传输层不可用）: %w", err)
			}
		} else {
			writeFails = 0
		}
	drain:
		for {
			select {
			case ev := <-hsCh:
				hsDebugf("responder: hub event typ=%d", ev.Type)
				if ev.Type != wire.TypeHS3 || !matchHS(ev, tr, from) {
					continue drain // 丢弃陈旧事件
				}
				sessID, ok := decryptHSConfirmation(kRecv, ev.Body, "HS3")
				if !ok {
					continue drain
				}
				s = newSession(sessID, false, tr, from, kSend, kRecv, p)

				hello := make([]byte, 4+3)
				copy(hello, sessID4(sessID))
				copy(hello[4:], "HS4")
				tr.AddSink(sessID, s)
				// 先立即发送一枚 HS4，让发起端尽快进入数据阶段；
				// 后续有限重传在后台进行，避免阻塞应答端的会话回调注册。
				s.sendEncrypted(wire.TypeHS4, hello)
				go func() {
					for i := 0; i < 3; i++ {
						t := time.NewTimer(200 * time.Millisecond)
						select {
						case <-s.Done():
							t.Stop()
							return
						case <-t.C:
							s.sendEncrypted(wire.TypeHS4, hello)
						}
					}
				}()
				return s, nil
			case <-resend.C:
				break drain // 到点重发 HS2
			}
		}
	}
	if s != nil {
		s.shutdown(errors.New("p2p: 握手中止"))
	}
	return nil, errors.New("p2p: 握手超时（未收到 HS3）")
}

// matchHS 握手事件来源匹配：流通路按传输身份；UDP 按来源地址。
func matchHS(ev hsEvent, tr endpoint.PacketTransport, remote net.Addr) bool {
	if ev.Tr != nil {
		return tr != nil && ev.Tr == tr
	}
	return ev.Addr.String() == remote.String()
}

const encryptedHSPlaintextSize = 4 + 3

// decryptHSConfirmation 解密并校验 HS3/HS4 确认明文。
// 外层会话 ID 使用小端，确认明文中的 v1 会话 ID 使用大端；两者
// 表示的数值必须一致，不能仅凭标记字符串接受确认包。
func decryptHSConfirmation(cipher *secure.Cipher, body []byte, marker string) (uint32, bool) {
	if len(body) < 12 {
		return 0, false
	}
	outerID := binary.LittleEndian.Uint32(body[:4])
	ctr, ct, err := parseEncrypted(body)
	if err != nil {
		return 0, false
	}
	pt, err := cipher.Open(ctr, ct, body[:12])
	if err != nil || len(pt) != encryptedHSPlaintextSize || string(pt[4:]) != marker {
		return 0, false
	}
	innerID := beUint32(pt[:4])
	if innerID != outerID {
		return 0, false
	}
	return innerID, true
}

// parseEncrypted 解析 HS3/HS4 包体（前 12 字节与数据包同构：sessID+ctr，小端）。
func parseEncrypted(body []byte) (ctr uint64, ct []byte, err error) {
	if len(body) < 12 {
		return 0, nil, errors.New("p2p: short encrypted hs body")
	}
	return binary.LittleEndian.Uint64(body[4:12]), body[12:], nil
}

// ---------- 小工具 ----------

func hsPacket(typ byte, body []byte) []byte {
	pkt := make([]byte, wire.HeaderSz+len(body))
	wire.PutHeader(pkt, typ)
	copy(pkt[wire.HeaderSz:], body)
	return pkt
}

func beUint32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func sessID4(id uint32) []byte {
	return []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
}
