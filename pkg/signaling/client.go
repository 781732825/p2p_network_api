// Package signaling 实现客户端侧信令：注册、登录、心跳、NAT 探测、连接协调。
// 全部信令走与 P2P 会话相同的 UDP socket（单 socket 打洞前提），请求-应答带重传。
package signaling

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"p2p/pkg/endpoint"
	"strings"

	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

var (
	ErrNoResponse    = errors.New("p2p: no response from server")
	ErrServerRefused = errors.New("p2p: server refused")
)

// Candidate 编码用常量。
const (
	CandLAN    uint8 = 0
	CandPublic uint8 = 1
)

// Client 是面向单服务器的信令客户端。
type Client struct {
	ep     *endpoint.Endpoint
	server *net.UDPAddr

	mu      sync.Mutex
	reqID   uint32
	pending map[uint32]*pendingCall

	serverIP2 net.IP

	onPunchReq          func(ctrlID uint32, ctrlPublic *net.UDPAddr, ctrlNAT uint8, cands []wire.Cand, isSwarm bool)
	onPunchReqWithNonce func(ctrlID uint32, ctrlPublic *net.UDPAddr, ctrlNAT uint8, chalNonce []byte, cands []wire.Cand, isSwarm bool)
	candFn              func() []wire.Cand

	hbStop     chan struct{}
	hbStopMu   sync.Mutex // close(hbStop) 互斥：并发 StopHeartbeat 此前可 double-close panic
	natData    atomic.Uint32
	hbOnce     sync.Once
	signer     func(ts uint64) []byte // 心跳签名器（证明设备身份，支持地址迁移）
	reportID   uint32
	reportPriv []byte
	secret     atomic.Value // 信令 HMAC 密钥（非空时所有信令携带安全信封）
	clockOff   atomic.Int64 // 服务器时钟偏移（秒）：服务器时间 - 本机时间，签名/信封时间戳统一校正

	logf func(string, ...any)
}

type pendingCall struct {
	ch           chan *wire.SignFrame
	accept       func(net.Addr) bool
	responseType uint16
}

func NewClient(ep *endpoint.Endpoint, server *net.UDPAddr) *Client {
	c := &Client{ep: ep, server: server, pending: make(map[uint32]*pendingCall), hbStop: make(chan struct{}), logf: func(string, ...any) {}}
	ep.SetSignalingHandler(c.route)
	return c
}

// SetLogf 设置日志回调（默认静默丢弃）。
func (c *Client) SetLogf(f func(string, ...any)) {
	if f != nil {
		c.mu.Lock()
		c.logf = f
		c.mu.Unlock()
	}
}

// SwarmConnectReq swarm 连接请求（免设备 KEY 验证，用 GroupKey HMAC 鉴权）。
func (c *Client) SwarmConnectReq(targetID uint32, proof, nonce, challenge []byte) (devNAT uint8, cands []wire.Cand, err error) {
	w := wire.NewBuf(96).U32(targetID).Raw(proof).Raw(nonce).Raw(challenge).U8(1) // swarm=1
	rsp, cerr := c.call(wire.SigConnectReq, w.Bytes(), 3, time.Second)
	if cerr != nil {
		return 0, nil, cerr
	}
	return decodeConnectResponse(rsp.Payload)
}

func decodeConnectResponse(p []byte) (uint8, []wire.Cand, error) {
	r := wire.NewRd(p)
	msg := r.Str()
	if r.Err() != nil {
		return 0, nil, r.Err()
	}
	if msg != "" {
		if r.Remaining() != 0 {
			return 0, nil, errors.New("p2p: malformed connect error response")
		}
		return 0, nil, fmt.Errorf("%s", msg)
	}
	devNAT := r.U8()
	if !validNATClass(devNAT) {
		return 0, nil, errors.New("p2p: invalid NAT class")
	}
	cands, err := decodeCandsStrict(r)
	if err != nil {
		return 0, nil, err
	}
	if r.Remaining() != 0 {
		return 0, nil, errors.New("p2p: trailing connect response data")
	}
	return devNAT, cands, nil
}

// OnPunchReq 注册"服务器通知有授权连接进来"的回调（应答方向）。
func (c *Client) OnPunchReq(fn func(ctrlID uint32, ctrlPublic *net.UDPAddr, ctrlNAT uint8, cands []wire.Cand, isSwarm bool)) {
	c.mu.Lock()
	c.onPunchReq = fn
	c.mu.Unlock()
}

func (c *Client) route(sf *wire.SignFrame, addr net.Addr) {
	c.mu.Lock()
	p, ok := c.pending[sf.ReqID]
	c.mu.Unlock()
	if ok {
		// A request ID is never reused for unsolicited traffic.  In particular,
		// a frame with the wrong response type must not fall through to push
		// handling and must not satisfy the pending call.
		if sf.Type == p.responseType && p.accept(addr) {
			select {
			case p.ch <- sf:
			default:
			}
		}
		return
	}
	if !addrIsServer(addr, c.server) {
		return // 忽略非服务器来源的主动推送
	}
	switch sf.Type {
	case wire.SigPunchReq:
		c.mu.Lock()
		punchReq, punchReqNonce := c.onPunchReq, c.onPunchReqWithNonce
		c.mu.Unlock()
		if punchReq != nil || punchReqNonce != nil {
			ctrlID, ctrlPublic, ctrlNAT, chalNonce, isSwarm, cands, err := decodePunchReq(sf.Payload)
			if err == nil {
				go c.notify(wire.SigPunchAck, chalNonce)
				if punchReqNonce != nil {
					punchReqNonce(ctrlID, ctrlPublic, ctrlNAT, chalNonce, cands, isSwarm)
				} else {
					punchReq(ctrlID, ctrlPublic, ctrlNAT, cands, isSwarm)
				}
			}
			// malformed unsolicited PUNCH_REQ is ignored; diagnostics are intentionally omitted
		}
	}
}

// OnPunchReqWithNonce 注册带连接挑战 nonce 的入站连接回调。
func (c *Client) OnPunchReqWithNonce(fn func(ctrlID uint32, ctrlPublic *net.UDPAddr, ctrlNAT uint8, chalNonce []byte, cands []wire.Cand, isSwarm bool)) {
	c.mu.Lock()
	c.onPunchReqWithNonce = fn
	c.mu.Unlock()
}

func addrIsServer(addr net.Addr, server *net.UDPAddr) bool {
	ua, ok := addr.(*net.UDPAddr)
	return ok && ua.IP.Equal(server.IP) && ua.Port == server.Port
}

// call 发送一帧信令并等待同 reqID 应答，共尝试 tries 次。
func (c *Client) call(typ uint16, payload []byte, tries int, timeout time.Duration) (*wire.SignFrame, error) {
	return c.callTo(typ, payload, tries, timeout, c.server, func(addr net.Addr) bool {
		return addrIsServer(addr, c.server)
	})
}

func (c *Client) callTo(typ uint16, payload []byte, tries int, timeout time.Duration, dest *net.UDPAddr, accept func(net.Addr) bool) (*wire.SignFrame, error) {
	var lastErr = ErrNoResponse
	resyncs := 0 // 安全参数自适应重试预算（防服务器持续拒绝导致热循环）
	for i := 0; i < tries; i++ {
		id := atomic.AddUint32(&c.reqID, 1)
		p := &pendingCall{ch: make(chan *wire.SignFrame, 1), accept: accept, responseType: typ + 1}

		c.mu.Lock()
		c.pending[id] = p
		c.mu.Unlock()
		// 信令安全信封（服务器开启 sig_secure 时启用）
		wirePayload := payload
		if sec := c.getAPISecret(); sec != "" {
			wirePayload = wire.SealSign(payload, sec, c.NowUnix(), secure.RandomBytes(16))
		}
		frame := wire.SignFrame{ReqID: id, Type: typ, Payload: wirePayload}
		pkt := make([]byte, 0, wire.HeaderSz+wire.SignFrameHdr+len(wirePayload))
		pkt = pkt[:wire.HeaderSz]
		wire.PutHeader(pkt, wire.TypeSignaling)
		// Checked 变体：载荷超 64KB 时显式报错，静默截断会让长度字段回绕、对端拒收
		enc, merr := wire.MarshalSignChecked(&frame, nil)
		if merr != nil {
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			return nil, merr
		}
		pkt = append(pkt, enc...)
		if err := c.ep.WriteTo(pkt, dest); err != nil {
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			return nil, err
		}
		select {
		case rsp := <-p.ch:
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			// 信令安全自适应：密钥不符/包不合法/时间戳过期时，服务器以
			// "SEC:密钥|窗口|服务器时间" 错误应答——解析并自动应用后立即重试。
			if serr := serverErr(rsp); serr != nil && resyncs < maxSecResyncs &&
				applyServerSecurity(c, serr.Error()) {
				resyncs++
				i--
				continue
			}
			return rsp, nil
		case <-time.After(timeout):
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			lastErr = ErrNoResponse
		}
	}
	return nil, lastErr
}

// maxSecResyncs 单次 call 内安全参数自适应重试上限。
const maxSecResyncs = 3

// applyServerSecurity 解析服务器错误文本中的 "SEC:密钥|时间窗|服务器时间" 安全参数
// 并自动应用：密钥（"-" 表示保持不变；空表示服务器未启用信封）与时钟偏移。
// 返回 true 表示命中安全应答（调用方应立即重试）。
func applyServerSecurity(c *Client, msg string) bool {
	idx := strings.Index(msg, "SEC:")
	if idx < 0 {
		return false
	}
	parts := strings.SplitN(msg[idx+len("SEC:"):], "|", 3)
	if len(parts) > 0 && parts[0] != "-" {
		c.SetAPISecret(parts[0])
	}
	if len(parts) >= 3 {
		if now, err := strconv.ParseInt(parts[2], 10, 64); err == nil && now > 0 {
			c.SetClockOffset(now - time.Now().Unix())
		}
	}
	return true
}

// logfSafe 线程安全地取回调：setter 可能与任意协程并发。
func (c *Client) logfSafe(format string, args ...any) {
	c.mu.Lock()
	f := c.logf
	c.mu.Unlock()
	if f != nil {
		f(format, args...)
	}
}

// notify 发送不需要应答的通知帧。
func (c *Client) notify(typ uint16, payload []byte) {
	if sec := c.getAPISecret(); sec != "" {
		payload = wire.SealSign(payload, sec, c.NowUnix(), secure.RandomBytes(16))
	}
	frame := wire.SignFrame{ReqID: atomic.AddUint32(&c.reqID, 1), Type: typ, Payload: payload}
	pkt := make([]byte, 0, wire.HeaderSz+wire.SignFrameHdr+len(payload))
	pkt = pkt[:wire.HeaderSz]
	wire.PutHeader(pkt, wire.TypeSignaling)
	// Checked 变体：载荷超 64KB 无法编码（长度字段 uint16 会回绕），静默丢弃
	if enc, err := wire.MarshalSignChecked(&frame, nil); err != nil {
		c.logfSafe("信令编码失败（载荷超限）: type=%d", typ)
		return
	} else {
		pkt = append(pkt, enc...)
	}
	if err := c.ep.WriteTo(pkt, c.server); err != nil {
		c.logfSafe("信令发送失败: type=%d err=%v", typ, err)
	}
}

func serverErr(rsp *wire.SignFrame) error {
	r := wire.NewRd(rsp.Payload)
	if msg := r.Str(); msg != "" {
		return fmt.Errorf("%w: %s", ErrServerRefused, msg)
	}
	if r.Err() != nil {
		return r.Err()
	}
	return nil
}

// ---------- 具体信令 ----------

// Register 注册设备，返回分配的 ID。sig 为注册载荷签名（secure.RegisterSig）。
func (c *Client) Register(pub, salt, keyHash []byte, name, keyPlain string, sig []byte) (uint32, error) {
	return c.RegisterWithMeta(pub, salt, keyHash, name, keyPlain, "", "", "", sig)
}

// RegisterWithMeta 注册设备并附带客户端运行环境元数据。
// sig 为载荷尾部 Ed25519 签名（secure.RegisterSig），服务器强制校验。
// keyPlain 为设备明文 KEY（管理台展示/复制用；服务器同样存储 keyHash 做连接验证）。
func (c *Client) RegisterWithMeta(pub, salt, keyHash []byte, name, keyPlain, osName, arch, version string, sig []byte) (uint32, error) {
	payload := wire.NewBuf(224).Raw(pub).Raw(salt).Raw(keyHash).Str(name).Str(keyPlain).U32(wire.APIVersion).Str(osName).Str(arch).Str(version).Raw(sig).Bytes()
	rsp, err := c.call(wire.SigRegisterReq, payload, 3, time.Second)
	if err != nil {
		return 0, err
	}
	if err := serverErr(rsp); err != nil {
		return 0, err
	}
	r := wire.NewRd(rsp.Payload)
	if r.Str() != "" || r.Err() != nil {
		if r.Err() != nil {
			return 0, r.Err()
		}
		return 0, errors.New("p2p: malformed register response")
	}
	id := r.U32()
	if r.Err() != nil {
		return 0, r.Err()
	}
	if r.Remaining() != 0 {
		return 0, errors.New("p2p: trailing register response data")
	}
	return id, nil
}

// Login 上线并携带本机候选地址，返回服务器观测到的公网地址与第二 IP。
// ts 必须与签名时使用的值一致。
func (c *Client) Login(id uint32, ts uint64, sig []byte, natClass uint8, cands []wire.Cand) (public *net.UDPAddr, ip2 net.IP, err error) {
	w := wire.NewBuf(128).U32(id).U64(ts).Raw(sig).U8(natClass)
	encodeCands(w, cands)
	rsp, err := c.call(wire.SigLoginReq, w.Bytes(), 3, time.Second)
	if err != nil {
		return nil, nil, err
	}
	if err := serverErr(rsp); err != nil {
		return nil, nil, err
	}
	r := wire.NewRd(rsp.Payload)
	if r.Str() != "" || r.Err() != nil {
		if r.Err() != nil {
			return nil, nil, r.Err()
		}
		return nil, nil, errors.New("p2p: malformed login response")
	}
	public = r.Addr()
	hasIP2 := r.U8()
	if hasIP2 > 1 {
		return nil, nil, errors.New("p2p: invalid second IP flag")
	}
	var second net.IP
	// v1 server always appends a four-byte IPv4-zero placeholder when IP2 is absent.
	if hasIP2 == 1 {
		second = net.IP(append([]byte(nil), r.Raw(4)...))
	} else {
		r.Raw(4)
	}
	if r.Err() != nil {
		return nil, nil, r.Err()
	}
	if r.Remaining() != 0 {
		return nil, nil, errors.New("p2p: trailing login response data")
	}
	c.SetServerSecondIP(second)
	return public, second, nil
}

// StartHeartbeat 周期心跳（携带最新 NAT 类型），间隔 10s。
func (c *Client) StartHeartbeat(id uint32) {
	c.hbOnce.Do(func() {
		go func() {
			t := time.NewTicker(10 * time.Second)
			defer t.Stop()
			c.heartbeat(id) // 立即一次
			for {
				select {
				case <-t.C:
					c.heartbeat(id)
				case <-c.hbStop:
					return
				}
			}
		}()
	})
}

func (c *Client) heartbeat(id uint32) {
	ts := uint64(c.NowUnix())
	w := wire.NewBuf(96).U32(id).U64(ts).U8(uint8(c.natData.Load()))
	c.mu.Lock()
	signer, candFn := c.signer, c.candFn
	c.mu.Unlock()
	if signer != nil {
		w.Raw(signer(ts))
	}
	if candFn != nil {
		encodeCands(w, candFn())
	}
	c.notify(wire.SigHeartbeatReq, w.Bytes()) // notify 内部统一附加安全信封
}

func (c *Client) SetNATClass(class uint8) { c.natData.Store(uint32(class)) }

// SetSigner 设置心跳签名器（ed25519，证明设备身份）。
func (c *Client) SetSigner(fn func(ts uint64) []byte) {
	c.mu.Lock()
	c.signer = fn
	c.mu.Unlock()
}

// SetReportIdentity 设置连接结果上报所用的设备身份。
func (c *Client) SetReportIdentity(id uint32, priv []byte) {
	c.mu.Lock()
	c.reportID = id
	c.reportPriv = append([]byte(nil), priv...)
	c.mu.Unlock()
}

// SetCandidateProvider 设置心跳时读取最新本地候选地址的函数。
func (c *Client) SetCandidateProvider(fn func() []wire.Cand) {
	c.mu.Lock()
	c.candFn = fn
	c.mu.Unlock()
}

// ReportConnect 上报一次连接尝试的 UDP/TCP/最终会话结果。
func (c *Client) ReportConnect(challenge []byte, targetID uint32, isSwarm bool, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess bool, transport string, durationMs uint64, requestID string) error {
	c.mu.Lock()
	reporterID := c.reportID
	priv := append([]byte(nil), c.reportPriv...)
	c.mu.Unlock()
	if reporterID == 0 || len(priv) != 64 {
		return errors.New("p2p: report identity not configured")
	}
	ts := uint64(c.NowUnix())
	sig := secure.ConnectReportSig(priv, challenge, reporterID, targetID, isSwarm, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess, transport, durationMs, ts, requestID)
	w := wire.NewBuf(192).Raw(challenge).U32(reporterID).U32(targetID)
	flags := []bool{isSwarm, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess}
	for _, flag := range flags {
		if flag {
			w.U8(1)
		} else {
			w.U8(0)
		}
	}
	w.Str(transport).U64(durationMs).U64(ts).Str(requestID).Raw(sig)
	rsp, err := c.call(wire.SigConnectReportReq, w.Bytes(), 2, time.Second)
	if err != nil {
		return err
	}
	if serr := serverErr(rsp); serr != nil {
		return serr
	}
	return nil
}

// 通常无需调用：客户端启动时从 /api/security 自动获取，密钥不符时由服务器
// SEC 错误应答自动下发。
func (c *Client) SetAPISecret(secret string) { c.secret.Store(secret) }

// getAPISecret 取当前信令 HMAC 密钥（空 = 未启用安全信封）。
func (c *Client) getAPISecret() string {
	if v, ok := c.secret.Load().(string); ok {
		return v
	}
	return ""
}

// NowUnix 返回按服务器时钟偏移校正后的当前 Unix 秒。
// 登录/心跳签名与安全信封统一使用，消除本机时钟偏差导致的
// "bad timestamp" / 信封时间戳超窗拒绝。
func (c *Client) NowUnix() int64 { return time.Now().Unix() + c.clockOff.Load() }

// SetClockOffset 设置服务器时钟偏移（秒）：服务器时间 - 本机时间。
func (c *Client) SetClockOffset(off int64) { c.clockOff.Store(off) }

// StopHeartbeat 停止心跳协程（节点关闭时调用；幂等）。
func (c *Client) StopHeartbeat() {
	c.hbOnce.Do(func() {}) // 若从未启动则标记已启动，避免之后重复拉起
	// select+default 的判重与 close 非原子，Node.Close 与用户并发停止时
	// 第二个 close 会 panic——互斥保证幂等
	c.hbStopMu.Lock()
	defer c.hbStopMu.Unlock()
	select {
	case <-c.hbStop:
	default:
		close(c.hbStop)
	}
}

// NatTest NAT 探测。ok=false 表示应答被过滤/超时（本身即检测信号）。
func (c *Client) NatTest(sub byte) (string, bool, error) {
	if !validNatSub(sub) {
		return "", false, errors.New("p2p: invalid NAT test subtype")
	}
	dest := c.server
	accept := func(addr net.Addr) bool { return addrIsServer(addr, c.server) }
	if sub == wire.NatSubAltPortProbe {
		if c.server.Port >= 65535 {
			return "", false, nil
		}
		dest = &net.UDPAddr{IP: append(net.IP(nil), c.server.IP...), Port: c.server.Port + 1, Zone: c.server.Zone}
		accept = func(addr net.Addr) bool { return addrIsServer(addr, dest) }
	} else if sub == wire.NatSubAltPort {
		if c.server.Port >= 65535 {
			return "", false, nil
		}
		alt := &net.UDPAddr{IP: append(net.IP(nil), c.server.IP...), Port: c.server.Port + 1, Zone: c.server.Zone}
		accept = func(addr net.Addr) bool {
			return addrIsServer(addr, alt) || addrIsServer(addr, c.server)
		}
	} else if sub == wire.NatSubAltIP {
		c.mu.Lock()
		ip2 := append(net.IP(nil), c.serverIP2...)
		c.mu.Unlock()
		if ip2 == nil {
			return "", false, nil
		}
		altIP := &net.UDPAddr{IP: ip2, Port: c.server.Port}
		accept = func(addr net.Addr) bool {
			return addrIsServer(addr, altIP) || addrIsServer(addr, c.server)
		}
	}
	rsp, err := c.callTo(wire.SigNatTestReq, []byte{sub}, 2, 1200*time.Millisecond, dest, accept)
	if err != nil {
		if errors.Is(err, ErrNoResponse) {
			return "", false, nil
		}
		return "", false, err
	}
	r := wire.NewRd(rsp.Payload)
	gotSub := r.U8()
	if !validNatSub(gotSub) || gotSub != sub {
		return "", false, errors.New("p2p: invalid NAT test response subtype")
	}
	a := r.Addr()
	msg := r.Str()
	if r.Err() != nil {
		return "", false, r.Err()
	}
	if r.Remaining() != 0 {
		return "", false, errors.New("p2p: trailing NAT test response data")
	}
	if msg != "" {
		return "", false, fmt.Errorf("%s", msg)
	}
	return a.String(), true, nil
}

func (c *Client) SetServerSecondIP(ip2 net.IP) {
	c.mu.Lock()
	c.serverIP2 = ip2
	c.mu.Unlock()
}

// ServerSecondIP 返回服务器第二 IP（未配置则 ok=false）。
func (c *Client) ServerSecondIP() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.serverIP2 == nil {
		return "", false
	}
	return c.serverIP2.String(), true
}

func (c *Client) ConnectChallenge(targetID uint32) (online bool, salt, challenge []byte, err error) {
	rsp, cerr := c.call(wire.SigConnectChalReq, wire.NewBuf(4).U32(targetID).Bytes(), 3, time.Second)
	if cerr != nil {
		return false, nil, nil, cerr
	}
	r := wire.NewRd(rsp.Payload)
	status := r.U8()
	if status > 1 {
		return false, nil, nil, errors.New("p2p: invalid challenge status")
	}
	salt = append([]byte(nil), r.Raw(16)...)
	challenge = append([]byte(nil), r.Raw(16)...)
	msg := r.Str()
	if r.Err() != nil {
		return false, nil, nil, r.Err()
	}
	if r.Remaining() != 0 {
		return false, nil, nil, errors.New("p2p: trailing challenge response data")
	}
	if len(salt) != 16 || len(challenge) != 16 {
		return false, nil, nil, errors.New("p2p: invalid challenge response lengths")
	}
	if msg != "" {
		return status == 1, nil, nil, fmt.Errorf("%s", msg)
	}
	if status != 1 {
		return false, nil, nil, errors.New("p2p: invalid challenge response")
	}
	return true, salt, challenge, nil
}

// ConnectReq 提交 KEY 证明与挑战回显，成功则拿到对端候选地址。
func (c *Client) ConnectReq(targetID uint32, proof, nonce, challenge []byte) (devNAT uint8, cands []wire.Cand, err error) {
	w := wire.NewBuf(96).U32(targetID).Raw(proof).Raw(nonce).Raw(challenge)
	rsp, cerr := c.call(wire.SigConnectReq, w.Bytes(), 3, time.Second)
	if cerr != nil {
		return 0, nil, cerr
	}
	return decodeConnectResponse(rsp.Payload)
}

// ---------- 编解码辅助 ----------

func encodeCands(w *wire.Buf, cands []wire.Cand) {
	var valid []wire.Cand
	for _, c := range cands {
		if c.Addr.IP == nil {
			continue
		}
		valid = append(valid, c)
	}
	w.U8(uint8(len(valid)))
	for _, c := range valid {
		typ := uint8(CandLAN)
		if !wire.IsLanIP(c.Addr.IP) {
			typ = CandPublic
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
		typ := r.U8()
		if typ != CandLAN && typ != CandPublic {
			return nil, errors.New("p2p: invalid candidate class")
		}
		c := r.Cand()
		if r.Err() != nil || c == nil {
			if r.Err() != nil {
				return nil, r.Err()
			}
			return nil, errors.New("p2p: invalid candidate")
		}
		if c.Proto != wire.ProtoUDP && c.Proto != wire.ProtoTCP {
			return nil, errors.New("p2p: invalid candidate protocol")
		}
		out = append(out, *c)
	}
	return out, nil
}

func validNATClass(v uint8) bool { return v <= wire.NATNone }

func validNatSub(v byte) bool {
	return v == wire.NatSubNormal || v == wire.NatSubAltPort || v == wire.NatSubAltIP || v == wire.NatSubAltPortProbe
}

func decodePunchReq(p []byte) (uint32, *net.UDPAddr, uint8, []byte, bool, []wire.Cand, error) {
	r := wire.NewRd(p)
	ctrlID := r.U32()
	ctrlPublic := r.Addr()
	ctrlNAT := r.U8()
	chalNonce := append([]byte(nil), r.Raw(16)...)
	swarmFlag := r.U8()
	if r.Err() != nil {
		return 0, nil, 0, nil, false, nil, r.Err()
	}
	if !validNATClass(ctrlNAT) {
		return 0, nil, 0, nil, false, nil, errors.New("p2p: invalid punch NAT class")
	}
	if swarmFlag > 1 {
		return 0, nil, 0, nil, false, nil, errors.New("p2p: invalid punch swarm flag")
	}
	cands, err := decodeCandsStrict(r)
	if err != nil {
		return 0, nil, 0, nil, false, nil, err
	}
	if r.Remaining() != 0 {
		return 0, nil, 0, nil, false, nil, errors.New("p2p: trailing punch request data")
	}
	if len(chalNonce) != 16 || ctrlPublic == nil {
		return 0, nil, 0, nil, false, nil, errors.New("p2p: invalid punch request")
	}
	return ctrlID, ctrlPublic, ctrlNAT, chalNonce, swarmFlag == 1, cands, nil
}
