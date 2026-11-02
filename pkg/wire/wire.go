// Package wire 定义所有线上字节格式：P2P 外层包头、信令帧编解码。
// 所有多字节整数一律小端（LE）。
package wire

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
)

// ProtocolVersion 是**协议语义版本**——唯一真源。
//
// 三处引用它，不得各自定义：
//   - pkg/buildinfo.ProtocolVersion（别名）
//   - cgo.p2p_version_impl()（C ABI 的 p2p_version()）
//   - api.Config / server 配置里的 min_api_version 比较
//
// 注意与 wire.Version 区分：wire.Version 是**外层帧头**（'P”2' Ver Type 的 Ver
// 字节）的格式版本，两者是不同层次。只改协议语义不必改帧头。
//
// 改它 = 不兼容变更，必须同步：CHANGELOG.md、docs/03 的校验矩阵、
// 以及建议的 min_api_version 取值。scripts/check-docs.py 会断言三处一致。
const ProtocolVersion uint32 = 1

// APIVersion 保留为别名（历史命名），新代码用 ProtocolVersion。
const APIVersion = ProtocolVersion

// ErrAuth 安全信封校验失败。
var ErrAuth = errors.New("p2p wire: security envelope mismatch")

// 信令安全信封：payload 尾部追加 [ts u64][nonce 16B][mac 32B]。
// mac = HMAC-SHA256(secret, payload(不含信封) || ts || nonce)。
const (
	SecTailSize  = 8 + 16 + 32
	SecTagSize   = 32
	SecNonceSize = 16
)

// SealSign 为信令 payload 附加安全信封（ts=nowUnix，nonce 随机）。
func SealSign(payload []byte, secret string, nowUnix int64, nonce []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	var tsB [8]byte
	binary.LittleEndian.PutUint64(tsB[:], uint64(nowUnix))
	mac.Write(tsB[:])
	mac.Write(nonce)
	out := make([]byte, 0, len(payload)+SecTailSize)
	out = append(out, payload...)
	out = binary.LittleEndian.AppendUint64(out, uint64(nowUnix))
	out = append(out, nonce...)
	out = append(out, mac.Sum(nil)...)
	return out
}

// OpenSign 校验并剥离安全信封。返回剥离后的 payload 与 ts/nonce。
// secret 为空视为未启用（原样返回，ts=0）。
func OpenSign(payload []byte, secret string) (clean []byte, ts int64, nonce []byte, err error) {
	if secret == "" {
		return payload, 0, nil, nil
	}
	if len(payload) < SecTailSize {
		return payload, 0, nil, ErrShortPacket
	}
	tail := payload[len(payload)-SecTailSize:]
	clean = payload[:len(payload)-SecTailSize]
	ts = int64(binary.LittleEndian.Uint64(tail[0:]))
	nonce = tail[8:24]
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(clean)
	mac.Write(tail[0:8])
	mac.Write(tail[8:24])
	if !hmac.Equal(mac.Sum(nil), tail[24:56]) {
		return clean, 0, nonce, ErrAuth
	}
	return clean, ts, nonce, nil
}

// 外层包头：'P' '2' Ver Type，共 4 字节。
const (
	Magic0   = 'P'
	Magic1   = '2'
	Version  = 1
	HeaderSz = 4
)

// 外层包类型。
const (
	TypePunch     byte = 0x01 // 打洞探测（握手前）
	TypeHS1       byte = 0x02 // 握手：发起方 -> 应答方
	TypeHS2       byte = 0x03 // 握手：应答方 -> 发起方
	TypeHS3       byte = 0x04 // 握手确认：发起方（加密）
	TypeHS4       byte = 0x05 // 握手确认：应答方（加密）
	TypeData      byte = 0x10 // 会话数据（加密的 rudp 帧）
	TypeBeat      byte = 0x11 // 会话心跳（加密空载荷）
	TypeSignaling byte = 0x20 // 客户端 <-> 服务器信令
)

var ErrShortPacket = errors.New("p2p: packet too short")
var ErrBadMagic = errors.New("p2p: bad packet magic")
var ErrBadVersion = errors.New("p2p: unsupported protocol version")

var (
	ErrTrailingData          = errors.New("p2p: trailing data")
	ErrSignFrameTooLarge     = errors.New("p2p: signaling frame payload too large")
	ErrInvalidNonce          = errors.New("p2p: invalid signaling nonce length")
	ErrInvalidSignFrame      = errors.New("p2p: invalid signaling frame")
	ErrInvalidCandidate      = errors.New("p2p: invalid candidate")
	ErrInvalidCandidateProto = errors.New("p2p: unsupported candidate protocol")
	ErrInvalidCandidateCount = errors.New("p2p: too many candidates")
	ErrInvalidAddressFamily  = errors.New("p2p: invalid address family")
	ErrInvalidPort           = errors.New("p2p: invalid port")
)

// PutHeader 写入外层包头，返回剩余偏移。
func PutHeader(b []byte, typ byte) int {
	b[0] = Magic0
	b[1] = Magic1
	b[2] = Version
	b[3] = typ
	return HeaderSz
}

// ParseHeader 校验包头，返回类型。
func ParseHeader(b []byte) (byte, error) {
	if len(b) < HeaderSz {
		return 0, ErrShortPacket
	}
	if b[0] != Magic0 || b[1] != Magic1 {
		return 0, ErrBadMagic
	}
	if b[2] != Version {
		return 0, ErrBadVersion
	}
	return b[3], nil
}

// ---------- 信令帧（承载于 TypeSignaling 内） ----------

// 信令帧：ReqID(4) Type(2) Len(2) Payload(Len)。
const SignFrameHdr = 8

// 信令消息类型。
const (
	SigRegisterReq      uint16 = 1 // 注册
	SigRegisterRsp      uint16 = 2
	SigLoginReq         uint16 = 3 // 登录（上线）
	SigLoginRsp         uint16 = 4
	SigHeartbeatReq     uint16 = 5
	SigHeartbeatRsp     uint16 = 6
	SigNatTestReq       uint16 = 7 // NAT 检测探测（sub 字段区分）
	SigNatTestRsp       uint16 = 8
	SigConnectChalReq   uint16 = 9 // 主控端请求连接挑战
	SigConnectChalRsp   uint16 = 10
	SigConnectReq       uint16 = 11 // 提交 KEY 证明
	SigConnectRsp       uint16 = 12 // 应答方候选地址下发
	SigPunchReq         uint16 = 13 // 服务器 -> 应答端：有授权连接进来
	SigPunchAck         uint16 = 14 // 应答端确认收到
	SigConnectReportReq uint16 = 15 // 客户端 -> 服务器：连接结果报告
	SigConnectReportRsp uint16 = 16
)

// NAT 检测子类型（NatTestReq 的第一个字节）。
const (
	NatSubNormal       byte = 0 // 正常探测：发往主端口，主端口应答
	NatSubAltPort      byte = 1 // 发往主端口，请求服务器从副端口回包
	NatSubAltIP        byte = 2 // 发往主端口，请求服务器从第二IP回包
	NatSubAltPortProbe byte = 3 // 发往副端口，副端口应答（映射行为对比用）
)

// NAT 类型判定结果。
const (
	NATUnknown          uint8 = 0
	NATFullCone         uint8 = 1 // 全锥形
	NATRestrictedCone   uint8 = 2 // 地址受限锥形
	NATPortRestricted   uint8 = 3 // 端口受限锥形
	NATSymmetric        uint8 = 4 // 对称NAT
	NATRestrictedOrFull uint8 = 5 // 地址受限/全锥（服务器无第二IP无法细分）
	NATNone             uint8 = 6 // 无NAT（服务器观测到私网/回环地址，同网直连）
)

func NATName(t uint8) string {
	switch t {
	case NATFullCone:
		return "全锥形NAT (Full Cone)"
	case NATRestrictedCone:
		return "地址受限锥形NAT (Restricted Cone)"
	case NATPortRestricted:
		return "端口受限锥形NAT (Port-Restricted Cone)"
	case NATSymmetric:
		return "对称NAT (Symmetric)"
	case NATRestrictedOrFull:
		return "地址受限锥形/全锥形 (服务器未配置第二IP，无法细分)"
	case NATNone:
		return "无NAT（私网/本地直连）"
	default:
		return "未知 (未检测)"
	}
}

// SignFrame 是一帧信令消息。
type SignFrame struct {
	ReqID   uint32
	Type    uint16
	Payload []byte
}

func MarshalSign(f *SignFrame, buf []byte) []byte {
	n := SignFrameHdr + len(f.Payload)
	if cap(buf) < n {
		buf = make([]byte, n)
	}
	b := buf[:n]
	binary.LittleEndian.PutUint32(b[0:], f.ReqID)
	binary.LittleEndian.PutUint16(b[4:], f.Type)
	binary.LittleEndian.PutUint16(b[6:], uint16(len(f.Payload)))
	copy(b[SignFrameHdr:], f.Payload)
	return b
}

// MarshalSignChecked encodes a signaling frame only when its payload fits the
// on-wire uint16 length field. MarshalSign retains its legacy behavior.
func MarshalSignChecked(f *SignFrame, buf []byte) ([]byte, error) {
	if f == nil {
		return buf, ErrInvalidSignFrame
	}
	if len(f.Payload) > int(^uint16(0)) {
		return buf, ErrSignFrameTooLarge
	}
	return MarshalSign(f, buf), nil
}

// MarshalSignStrict is an alias for MarshalSignChecked.
func MarshalSignStrict(f *SignFrame, buf []byte) ([]byte, error) {
	return MarshalSignChecked(f, buf)
}

func UnmarshalSign(b []byte) (*SignFrame, error) {
	if len(b) < SignFrameHdr {
		return nil, ErrShortPacket
	}
	l := int(binary.LittleEndian.Uint16(b[6:]))
	if len(b) < SignFrameHdr+l {
		return nil, ErrShortPacket
	}
	return &SignFrame{
		ReqID:   binary.LittleEndian.Uint32(b[0:]),
		Type:    binary.LittleEndian.Uint16(b[4:]),
		Payload: b[SignFrameHdr : SignFrameHdr+l],
	}, nil
}

// UnmarshalSignStrict parses exactly one signaling frame and rejects trailing
// bytes. UnmarshalSign remains the compatibility parser.
func UnmarshalSignStrict(b []byte) (*SignFrame, error) {
	if len(b) < SignFrameHdr {
		return nil, ErrShortPacket
	}
	l := int(binary.LittleEndian.Uint16(b[6:]))
	want := SignFrameHdr + l
	if len(b) < want {
		return nil, ErrShortPacket
	}
	if len(b) != want {
		return nil, ErrTrailingData
	}
	return &SignFrame{
		ReqID:   binary.LittleEndian.Uint32(b[0:]),
		Type:    binary.LittleEndian.Uint16(b[4:]),
		Payload: b[SignFrameHdr:want],
	}, nil
}

// UnmarshalSignExact is an alias for UnmarshalSignStrict.
func UnmarshalSignExact(b []byte) (*SignFrame, error) {
	return UnmarshalSignStrict(b)
}

// SealSignStrict appends a security envelope after requiring a 16-byte nonce.
func SealSignStrict(payload []byte, secret string, nowUnix int64, nonce []byte) ([]byte, error) {
	if len(nonce) != SecNonceSize {
		return nil, ErrInvalidNonce
	}
	return SealSign(payload, secret, nowUnix, nonce), nil
}

// SealSignChecked is an alias for SealSignStrict.
func SealSignChecked(payload []byte, secret string, nowUnix int64, nonce []byte) ([]byte, error) {
	return SealSignStrict(payload, secret, nowUnix, nonce)
}

// ---------- 信令载荷的简单编解码辅助 ----------

type Buf struct{ b []byte }

func NewBuf(cap0 int) *Buf       { return &Buf{b: make([]byte, 0, cap0)} }
func (w *Buf) Bytes() []byte     { return w.b }
func (w *Buf) U8(v uint8) *Buf   { w.b = append(w.b, byte(v)); return w }
func (w *Buf) U16(v uint16) *Buf { w.b = binary.LittleEndian.AppendUint16(w.b, v); return w }
func (w *Buf) U32(v uint32) *Buf { w.b = binary.LittleEndian.AppendUint32(w.b, v); return w }
func (w *Buf) U64(v uint64) *Buf { w.b = binary.LittleEndian.AppendUint64(w.b, v); return w }
func (w *Buf) Raw(p []byte) *Buf { w.b = append(w.b, p...); return w }
func (w *Buf) Str(s string) *Buf { return w.U16(uint16(len(s))).Raw([]byte(s)) }

type Rd struct {
	b   []byte
	err error
}

func NewRd(b []byte) *Rd { return &Rd{b: b} }
func (r *Rd) Err() error { return r.err }

func (r *Rd) fail() { r.err = ErrShortPacket }
func (r *Rd) need(n int) bool {
	if r.err != nil {
		return false
	}
	if len(r.b) < n {
		r.fail()
		return false
	}
	return true
}
func (r *Rd) U8() uint8 {
	if !r.need(1) {
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}
func (r *Rd) U16() uint16 {
	if !r.need(2) {
		return 0
	}
	v := binary.LittleEndian.Uint16(r.b)
	r.b = r.b[2:]
	return v
}
func (r *Rd) U32() uint32 {
	if !r.need(4) {
		return 0
	}
	v := binary.LittleEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}
func (r *Rd) U64() uint64 {
	if !r.need(8) {
		return 0
	}
	v := binary.LittleEndian.Uint64(r.b)
	r.b = r.b[8:]
	return v
}
func (r *Rd) Raw(n int) []byte {
	if !r.need(n) {
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

// Remaining 返回尚未读取的字节数。
func (r *Rd) Remaining() int { return len(r.b) }

func (r *Rd) Str() string {
	n := int(r.U16())
	if r.err != nil {
		return ""
	}
	return string(r.Raw(n))
}

// ---------- 地址编解码（支持 IPv4/IPv6） ----------

// 地址族常量。
const (
	FamilyIPv4 byte = 4
	FamilyIPv6 byte = 6
)

// AppendAddr 编码一个地址：family(1) + ip(4 或 16 字节) + port(2)。
func AppendAddr(dst []byte, a *net.UDPAddr) []byte {
	if v4 := a.IP.To4(); v4 != nil {
		dst = append(dst, FamilyIPv4)
		dst = append(dst, v4...)
	} else {
		dst = append(dst, FamilyIPv6)
		dst = append(dst, a.IP.To16()...)
	}
	return binary.LittleEndian.AppendUint16(dst, uint16(a.Port))
}

// ValidateAddr checks that an address can be represented by the wire format.
func ValidateAddr(a *net.UDPAddr) error {
	if a == nil || a.IP == nil {
		return ErrInvalidAddressFamily
	}
	if a.IP.To4() == nil && a.IP.To16() == nil {
		return ErrInvalidAddressFamily
	}
	if a.Port < 0 || a.Port > int(^uint16(0)) {
		return ErrInvalidPort
	}
	return nil
}

// AppendAddrChecked encodes an address only when its address family is valid.
func AppendAddrChecked(dst []byte, a *net.UDPAddr) ([]byte, error) {
	if err := ValidateAddr(a); err != nil {
		return dst, err
	}
	return AppendAddr(dst, a), nil
}

// Addr 将地址编码进写入缓冲。
func (w *Buf) Addr(a *net.UDPAddr) *Buf {
	return w.Raw(AppendAddr(nil, a))
}

// ReadAddr 从读取器解出一个地址。
func (r *Rd) Addr() *net.UDPAddr {
	fam := r.U8()
	var ip net.IP
	switch fam {
	case FamilyIPv4:
		ip = net.IP(append([]byte(nil), r.Raw(4)...))
	case FamilyIPv6:
		ip = net.IP(append([]byte(nil), r.Raw(16)...))
	default:
		r.fail()
		return nil
	}
	port := r.U16()
	if r.err != nil {
		return nil
	}
	return &net.UDPAddr{IP: ip, Port: int(port)}
}

// AddrStrict decodes an address and preserves a distinct address-family error.
func (r *Rd) AddrStrict() *net.UDPAddr {
	fam := r.U8()
	var ip net.IP
	switch fam {
	case FamilyIPv4:
		ip = net.IP(append([]byte(nil), r.Raw(4)...))
	case FamilyIPv6:
		ip = net.IP(append([]byte(nil), r.Raw(16)...))
	default:
		r.failWith(ErrInvalidAddressFamily)
		return nil
	}
	port := r.U16()
	if r.err != nil {
		return nil
	}
	return &net.UDPAddr{IP: ip, Port: int(port)}
}

// IsLanIP 判断是否局域网地址（IPv4 私网/回环；IPv6 回环/ULA/链路本地）。
func IsLanIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		return v4[0] == 10 ||
			(v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31) ||
			(v4[0] == 192 && v4[1] == 168)
	}
	// IPv6：ULA fc00::/7 或链路本地 fe80::/10 视为局域网
	return ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// ---------- 候选地址（含承载协议） ----------

const (
	ProtoUDP byte = 0
	ProtoTCP byte = 1
)

// Cand 一条打洞候选地址。
type Cand struct {
	Addr  net.UDPAddr
	Proto byte // ProtoUDP / ProtoTCP
}

// AppendCand 编码候选：proto(1) + addr。
func AppendCand(dst []byte, c *Cand) []byte {
	dst = append(dst, c.Proto)
	return AppendAddr(dst, &c.Addr)
}

// ValidateCand checks the candidate protocol and address family.
func ValidateCand(c *Cand) error {
	if c == nil {
		return ErrInvalidCandidate
	}
	if c.Proto != ProtoUDP && c.Proto != ProtoTCP {
		return ErrInvalidCandidateProto
	}
	return ValidateAddr(&c.Addr)
}

// ValidateCands checks all candidates and the one-byte candidate count.
func ValidateCands(cands []Cand) error {
	if len(cands) > int(^uint8(0)) {
		return ErrInvalidCandidateCount
	}
	for i := range cands {
		if err := ValidateCand(&cands[i]); err != nil {
			return err
		}
	}
	return nil
}

// AppendCandChecked encodes a validated candidate.
func AppendCandChecked(dst []byte, c *Cand) ([]byte, error) {
	if err := ValidateCand(c); err != nil {
		return dst, err
	}
	dst = append(dst, c.Proto)
	return AppendAddrChecked(dst, &c.Addr)
}

// ReadCand 解码候选。
func (r *Rd) Cand() *Cand {
	proto := r.U8()
	a := r.Addr()
	if r.err != nil || a == nil {
		return nil
	}
	return &Cand{Addr: *a, Proto: proto}
}

// CandStrict decodes a candidate with protocol and address-family checks.
func (r *Rd) CandStrict() *Cand {
	proto := r.U8()
	if r.err != nil {
		return nil
	}
	if proto != ProtoUDP && proto != ProtoTCP {
		r.failWith(ErrInvalidCandidateProto)
		return nil
	}
	a := r.AddrStrict()
	if r.err != nil || a == nil {
		return nil
	}
	return &Cand{Addr: *a, Proto: proto}
}

// AppendCands 编码候选列表：count(1) + 列表。
func AppendCands(dst []byte, cands []Cand) []byte {
	dst = append(dst, byte(len(cands)))
	for i := range cands {
		dst = AppendCand(dst, &cands[i])
	}
	return dst
}

// AppendCandsChecked encodes a validated candidate list.
func AppendCandsChecked(dst []byte, cands []Cand) ([]byte, error) {
	if err := ValidateCands(cands); err != nil {
		return dst, err
	}
	dst = append(dst, byte(len(cands)))
	for i := range cands {
		var err error
		dst, err = AppendCandChecked(dst, &cands[i])
		if err != nil {
			return dst, err
		}
	}
	return dst, nil
}

// ReadCands 解码候选列表。
func (r *Rd) Cands() []Cand {
	n := int(r.U8())
	out := make([]Cand, 0, n)
	for i := 0; i < n; i++ {
		c := r.Cand()
		if r.err != nil || c == nil {
			return out
		}
		out = append(out, *c)
	}
	return out
}

// CandsStrict decodes exactly the declared number of validated candidates and
// rejects trailing bytes.
func (r *Rd) CandsStrict() []Cand {
	n := int(r.U8())
	if r.err != nil {
		return nil
	}
	const minCandSize = 1 + 1 + 4 + 2
	if n > len(r.b)/minCandSize {
		r.failWith(ErrShortPacket)
		return nil
	}
	out := make([]Cand, 0, n)
	for i := 0; i < n; i++ {
		c := r.CandStrict()
		if r.err != nil || c == nil {
			return nil
		}
		out = append(out, *c)
	}
	if r.Remaining() != 0 {
		r.failWith(ErrTrailingData)
		return nil
	}
	return out
}

// ParseCandsStrict parses an entire candidate list.
func ParseCandsStrict(b []byte) ([]Cand, error) {
	r := NewRd(b)
	out := r.CandsStrict()
	if err := r.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Rd) failWith(err error) {
	if r.err == nil {
		r.err = err
	}
}
