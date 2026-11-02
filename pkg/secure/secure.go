// Package secure 提供 P2P 会话的密码学原语：
// KEY 派生（打洞认证密钥/握手认证密钥）、X25519+HMAC 握手、AES-256-GCM 会话加密。
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/curve25519"
)

const (
	KeySize    = 32 // 各类对称密钥长度
	NonceSize  = 16 // 握手随机数长度
	TagSize    = 16 // HMAC 截断长度
	PunchNonce = 8  // 打洞探测随机数长度
)

var (
	ErrAuth = errors.New("p2p: authentication failed")
)

// ---------- 随机素材 ----------

// GenerateKey 生成随机 KEY（去除易混淆字符的字母数字集，4~8 位；节点默认 8 位）。
func GenerateKey(n int) string {
	const charset = "abcdefghjkmnpqrstuvwxyz23456789"
	if n < 4 {
		n = 4
	}
	if n > 8 {
		n = 8
	}
	b := make([]byte, n)
	rand.Read(b)
	out := make([]byte, n)
	for i, v := range b {
		out[i] = charset[int(v)%len(charset)]
	}
	return string(out)
}

func RandomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func GenerateSigningKeypair() (pub, priv []byte) {
	pub, priv, _ = ed25519.GenerateKey(rand.Reader)
	return pub, priv
}

// ---------- KEY 派生 ----------

// keyRoot：KEY 的根摘要。所有派生密钥都从它出发，避免直接使用 KEY。
func keyRoot(key string) []byte {
	h := sha256.Sum256([]byte("p2p-v1|" + key))
	return h[:]
}

// hkdf 以 SHA-256 为基础的精简 HKDF。
func hkdf(salt, ikm, info []byte, n int) []byte {
	if salt == nil {
		salt = make([]byte, sha256.Size)
	}
	extractor := hmac.New(sha256.New, salt)
	extractor.Write(ikm)
	prk := extractor.Sum(nil)
	out := make([]byte, 0, n)
	var t []byte
	for i := byte(1); len(out) < n; i++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(append(append(t, info...), i))
		t = mac.Sum(nil)
		out = append(out, t...)
	}
	return out[:n]
}

// PunchKey：打洞探测包认证密钥（双方由同一 KEY 派生；token 由服务器分发）。
func PunchKey(key string) []byte {
	return hkdf(nil, keyRoot(key), []byte("punch"), KeySize)
}

// PunchKeyForChallenge 为一次连接派生独立的打洞密钥，防止同一 KEY 的并发连接串线。
func PunchKeyForChallenge(key string, challenge []byte) []byte {
	return hkdf(challenge, keyRoot(key), []byte("punch-v2"), KeySize)
}

// HandshakeKey：握手包 HMAC 认证密钥。
func HandshakeKey(key string) []byte {
	return hkdf(nil, keyRoot(key), []byte("handshake"), KeySize)
}

// HandshakeKeyForChallenge 为一次连接派生独立的握手密钥。
func HandshakeKeyForChallenge(key string, challenge []byte) []byte {
	return hkdf(challenge, keyRoot(key), []byte("handshake-v2"), KeySize)
}

// PunchTag：打洞探测包的认证标签。
func PunchTag(punchKey, nonce []byte) []byte {
	mac := hmac.New(sha256.New, punchKey)
	mac.Write(nonce)
	return mac.Sum(nil)[:TagSize]
}

// VerifyPunch 校验打洞探测包（恒时比较）。
func VerifyPunch(punchKey, nonce, tag []byte) bool {
	want := PunchTag(punchKey, nonce)
	return subtle.ConstantTimeCompare(want, tag) == 1
}

// KeyProofHash：KEY 的慢哈希（注册时上传给服务器，连接时用于零知识证明）。
// salt 为 16 字节。参数取向中等强度（单次 <150ms）。
func KeyProofHash(key string, salt []byte) []byte {
	return argon2.IDKey([]byte(key), salt, 1, 64*1024, 4, KeySize)
}

// KeyProof：服务器连接验证的 HMAC 证明。
// msg 布局 = challenge(16) || targetID(u32 LE) || clientNonce(16)，由双方共同约定。
func KeyProof(proofHash, msg []byte) []byte {
	mac := hmac.New(sha256.New, proofHash)
	mac.Write(msg)
	return mac.Sum(nil)
}

// CreditMessage 返回 swarm 上传贡献签名的规范化消息。
// 签名覆盖文件、群组、双方设备、字节数、时间戳和请求 ID，防止跨请求重放/篡改。
func CreditMessage(fileKey, group string, downloaderID, seederID uint32, bytes uint64, ts int64, requestID string) []byte {
	out := make([]byte, 0, 64+len(fileKey)+len(group)+len(requestID))
	out = append(out, []byte("p2p-swarm-credit-v1\x00")...)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(fileKey)))
	out = append(out, fileKey...)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(group)))
	out = append(out, group...)
	out = binary.LittleEndian.AppendUint32(out, downloaderID)
	out = binary.LittleEndian.AppendUint32(out, seederID)
	out = binary.LittleEndian.AppendUint64(out, bytes)
	out = binary.LittleEndian.AppendUint64(out, uint64(ts))
	out = binary.LittleEndian.AppendUint16(out, uint16(len(requestID)))
	out = append(out, requestID...)
	return out
}

// CreditSig 为设备累计上传贡献生成 Ed25519 签名。
func CreditSig(priv []byte, fileKey, group string, downloaderID, seederID uint32, bytes uint64, ts int64, requestID string) []byte {
	return ed25519.Sign(ed25519.PrivateKey(priv), CreditMessage(fileKey, group, downloaderID, seederID, bytes, ts, requestID))
}

// VerifyCreditSig 校验设备累计上传贡献签名。
func VerifyCreditSig(pub []byte, fileKey, group string, downloaderID, seederID uint32, bytes uint64, ts int64, requestID string, sig []byte) bool {
	return ed25519.Verify(ed25519.PublicKey(pub), CreditMessage(fileKey, group, downloaderID, seederID, bytes, ts, requestID), sig)
}

// ConnectReportMessage 返回连接结果报告的规范化签名消息。
func ConnectReportMessage(challenge []byte, reporterID, targetID uint32, isSwarm bool, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess bool, transport string, durationMs, ts uint64, requestID string) []byte {
	out := make([]byte, 0, 128+len(challenge)+len(transport)+len(requestID))
	out = append(out, []byte("p2p-connect-report-v1\x00")...)
	out = append(out, challenge...)
	out = binary.LittleEndian.AppendUint32(out, reporterID)
	out = binary.LittleEndian.AppendUint32(out, targetID)
	flags := []bool{isSwarm, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess}
	for _, flag := range flags {
		if flag {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
	}
	out = binary.LittleEndian.AppendUint16(out, uint16(len(transport)))
	out = append(out, transport...)
	out = binary.LittleEndian.AppendUint64(out, durationMs)
	out = binary.LittleEndian.AppendUint64(out, ts)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(requestID)))
	out = append(out, requestID...)
	return out
}

func ConnectReportSig(priv []byte, challenge []byte, reporterID, targetID uint32, isSwarm bool, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess bool, transport string, durationMs, ts uint64, requestID string) []byte {
	return ed25519.Sign(ed25519.PrivateKey(priv), ConnectReportMessage(challenge, reporterID, targetID, isSwarm, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess, transport, durationMs, ts, requestID))
}

func VerifyConnectReportSig(pub []byte, challenge []byte, reporterID, targetID uint32, isSwarm bool, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess bool, transport string, durationMs, ts uint64, requestID string, sig []byte) bool {
	return ed25519.Verify(ed25519.PublicKey(pub), ConnectReportMessage(challenge, reporterID, targetID, isSwarm, udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess, transport, durationMs, ts, requestID), sig)
}

func LoginSig(priv []byte, id uint32, ts uint64) []byte {
	return signMsg("login", priv, id, ts)
}

// RegisterMessage 返回注册载荷的规范化签名消息。
// 覆盖全部注册字段：pub/salt/keyHash/name/keyPlain——keyHash 是 KEY 连接
// 验证的材料，keyPlain 供管理台展示/复制，name 影响展示与做种寻址。
func RegisterMessage(pub, salt, keyHash []byte, name, keyPlain string) []byte {
	out := make([]byte, 0, 32+len(pub)+len(salt)+len(keyHash)+len(name)+len(keyPlain))
	out = append(out, []byte("p2p-register-v1\x00")...)
	out = append(out, pub...)
	out = append(out, salt...)
	out = append(out, keyHash...)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(name)))
	out = append(out, name...)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(keyPlain)))
	out = append(out, keyPlain...)
	return out
}

// RegisterSig 为注册载荷生成 Ed25519 签名。
// 注册（含同公钥重注册）凭它证明私钥持有权——注册包若被捕获重放或
// 篡改，攻击者冒用公钥即可覆盖 KeyHash，长期阻断该设备的 KEY 连接
// 验证（授权 DoS）。
func RegisterSig(priv, pub, salt, keyHash []byte, name, keyPlain string) []byte {
	return ed25519.Sign(ed25519.PrivateKey(priv), RegisterMessage(pub, salt, keyHash, name, keyPlain))
}

// VerifyRegisterSig 校验注册载荷签名。
func VerifyRegisterSig(pub, salt, keyHash []byte, name, keyPlain string, sig []byte) bool {
	return ed25519.Verify(ed25519.PublicKey(pub), RegisterMessage(pub, salt, keyHash, name, keyPlain), sig)
}

// BeatSig 心跳签名（地址变化也可信地迁移在线位置）。
func BeatSig(priv []byte, id uint32, ts uint64) []byte {
	return signMsg("beat", priv, id, ts)
}

// VerifyBeatSig 校验心跳签名。
func VerifyBeatSig(pub []byte, id uint32, ts uint64, sig []byte) bool {
	return verifySig("beat", pub, id, ts, sig)
}

func signMsg(kind string, priv []byte, id uint32, ts uint64) []byte {
	var buf [8 + 12]byte
	copy(buf[:], []byte(kind))
	binary.LittleEndian.PutUint32(buf[5:], id)
	binary.LittleEndian.PutUint64(buf[9:], ts)
	return ed25519.Sign(ed25519.PrivateKey(priv), buf[:])
}

func verifySig(kind string, pub []byte, id uint32, ts uint64, sig []byte) bool {
	var buf [8 + 12]byte
	copy(buf[:], []byte(kind))
	binary.LittleEndian.PutUint32(buf[5:], id)
	binary.LittleEndian.PutUint64(buf[9:], ts)
	return ed25519.Verify(ed25519.PublicKey(pub), buf[:], sig)
}

func VerifyLoginSig(pub []byte, id uint32, ts uint64, sig []byte) bool {
	return verifySig("login", pub, id, ts, sig)
}

// ---------- 握手 ----------

// HS1：发起方第一包。Tag 证明发起方持有 KEY。
//
// 线上格式固定 65 字节：Pub(32) || Nonce(16) || Tag(16) || Proto(1)。
// Proto 在**末尾**而非头部：如果放在头部，改版本会改变 Tag 覆盖范围；
// 放末尾则 Tag 的计算不受影响，只是多带一个字节。
// 该字节**不参与** Tag/共享密钥计算——它不承担认证职责，仅用于版本协商；
// 真正的身份认证由 Tag 与 HS2 的共享密钥证明保证。
type HS1 struct {
	Pub   []byte // X25519 公钥 32B
	Nonce []byte // 16B
	Tag   []byte // 16B = HMAC(hsKey, "HS1"||Pub||Nonce)
	Proto uint8  // 协议版本（0 = 未声明）
}

func NewHS1(hsKey []byte, proto uint8) (*HS1, []byte, error) {
	priv, pub, err := genX25519()
	if err != nil {
		return nil, nil, err
	}
	h := &HS1{Pub: pub, Nonce: RandomBytes(NonceSize), Proto: proto}
	h.Tag = hs1Tag(hsKey, h.Pub, h.Nonce)
	return h, priv, nil
}

func hs1Tag(hsKey, pub, nonce []byte) []byte {
	mac := hmac.New(sha256.New, hsKey)
	mac.Write([]byte("HS1"))
	mac.Write(pub)
	mac.Write(nonce)
	return mac.Sum(nil)[:TagSize]
}

// HS1Size 是 HS1 的线上长度：32+16+16+1。
const HS1Size = 32 + NonceSize + TagSize + 1

func MarshalHS1(h *HS1) []byte {
	out := make([]byte, 0, HS1Size)
	out = append(out, h.Pub...)
	out = append(out, h.Nonce...)
	out = append(out, h.Tag...)
	out = append(out, h.Proto)
	return out
}

func UnmarshalHS1(b []byte) (*HS1, error) {
	if len(b) != HS1Size {
		return nil, errors.New("p2p: bad HS1 length")
	}
	return &HS1{Pub: b[:32], Nonce: b[32:48], Tag: b[48:64], Proto: b[64]}, nil
}

func (h *HS1) Verify(hsKey []byte) bool {
	want := hs1Tag(hsKey, h.Pub, h.Nonce)
	return subtle.ConstantTimeCompare(want, h.Tag) == 1
}

// HS2：应答方回包。Tag 同时证明：持有 KEY + 能算出 X25519 共享密钥。
// 线上格式固定 65 字节：Pub(32) || Nonce(16) || Tag(16) || Proto(1)。
// Proto 同样不参与 Tag 计算（理由见 HS1）。
type HS2 struct {
	Pub   []byte
	Nonce []byte
	Tag   []byte // HMAC(hsKey, "HS2"||Pub||Nonce||tagA||shared)
	Proto uint8
}

// RespondHS2 应答方处理 HS1：校验、计算共享密钥、生成 HS2。
func RespondHS2(hsKey []byte, h1 *HS1, hs1Tag []byte, proto uint8) (*HS2, []byte, error) {
	if !h1.Verify(hsKey) {
		return nil, nil, ErrAuth
	}
	priv, pub, err := genX25519()
	if err != nil {
		return nil, nil, err
	}
	shared, err := x25519(priv, h1.Pub)
	if err != nil {
		return nil, nil, err
	}
	h := &HS2{Pub: pub, Nonce: RandomBytes(NonceSize), Proto: proto}
	mac := hmac.New(sha256.New, hsKey)
	mac.Write([]byte("HS2"))
	mac.Write(h.Pub)
	mac.Write(h.Nonce)
	mac.Write(hs1Tag)
	mac.Write(shared)
	h.Tag = mac.Sum(nil)[:TagSize]
	return h, shared, nil
}

// HS2Size 是 HS2 的线上长度：32+16+16+1。
const HS2Size = 32 + NonceSize + TagSize + 1

func MarshalHS2(h *HS2) []byte {
	out := make([]byte, 0, HS2Size)
	out = append(out, h.Pub...)
	out = append(out, h.Nonce...)
	out = append(out, h.Tag...)
	out = append(out, h.Proto)
	return out
}

func UnmarshalHS2(b []byte) (*HS2, error) {
	if len(b) != HS2Size {
		return nil, errors.New("p2p: bad HS2 length")
	}
	return &HS2{Pub: b[:32], Nonce: b[32:48], Tag: b[48:64], Proto: b[64]}, nil
}

// FinishHS2 发起方校验 HS2，得到会话密钥与派生参数。
// salt = nonceA||nonceB；kI2R 为发起方发送密钥，kR2I 为应答方发送密钥。
func FinishHS2(hsKey []byte, h1 *HS1, h2 *HS2, priv []byte) (shared, kI2R, kR2I []byte, err error) {
	shared, err = x25519(priv, h2.Pub)
	if err != nil {
		return nil, nil, nil, err
	}
	mac := hmac.New(sha256.New, hsKey)
	mac.Write([]byte("HS2"))
	mac.Write(h2.Pub)
	mac.Write(h2.Nonce)
	mac.Write(h1.Tag)
	mac.Write(shared)
	if subtle.ConstantTimeCompare(mac.Sum(nil)[:TagSize], h2.Tag) != 1 {
		return nil, nil, nil, ErrAuth
	}
	kI2R, kR2I = deriveKeys(shared, h1.Nonce, h2.Nonce)
	return shared, kI2R, kR2I, nil
}

// FinishHS1 应答方最终派生会话密钥（与 FinishHS2 对称）。
func FinishHS1(shared, nonceA, nonceB []byte) (kI2R, kR2I []byte) {
	return deriveKeys(shared, nonceA, nonceB)
}

func deriveKeys(shared, nonceA, nonceB []byte) (kI2R, kR2I []byte) {
	salt := append(append([]byte{}, nonceA...), nonceB...)
	kI2R = hkdf(salt, shared, []byte("i2r"), KeySize)
	kR2I = hkdf(salt, shared, []byte("r2i"), KeySize)
	return kI2R, kR2I
}

// ---------- 会话加密（AES-256-GCM，按方向独立计数器） ----------

// Cipher 是一个方向的加解密器。发送与接收各自独立实例。
// 线上 nonce = dir(1B) || ctr(8B LE)，ctr 随每包递增并随包传输。
type Cipher struct {
	aead    cipher.AEAD
	dir     byte
	sendCtr uint64

	recvMaxCtr uint64
	recvSeen   map[uint64]bool // 简单滑动窗口去重
}

const recvWindow = 4096

func NewCipher(key []byte, dir byte) (*Cipher, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead, dir: dir, recvSeen: make(map[uint64]bool)}, nil
}

func (c *Cipher) nonce(ctr uint64) []byte {
	var n [12]byte
	n[0] = c.dir
	binary.LittleEndian.PutUint64(n[4:], ctr)
	return n[:]
}

// sealRaw 内部：无分配加密。
func (c *Cipher) sealRaw(dst []byte, ctr uint64, plaintext, aad []byte) []byte {
	var n [12]byte
	n[0] = c.dir
	binary.LittleEndian.PutUint64(n[4:], ctr)
	return c.aead.Seal(dst[:0], n[:], plaintext, aad)
}

// BumpCtr 取下一个发送计数器（调用方需自行串行化，如持有发送锁）。
func (c *Cipher) BumpCtr() uint64 {
	c.sendCtr++
	return c.sendCtr
}

// SealInto 与 SealWith 等价，但把密文追加到 dst（原位加密，容量足够时零分配）。
func (c *Cipher) SealInto(dst []byte, ctr uint64, plaintext, aad []byte) []byte {
	return c.sealRaw(dst, ctr, plaintext, aad)
}

// Open 解密。拒绝计数器回退与窗口内重放。
func (c *Cipher) Open(ctr uint64, ciphertext, aad []byte) ([]byte, error) {
	if ctr == 0 {
		return nil, errors.New("p2p: zero cipher counter")
	}
	if ctr <= c.recvMaxCtr {
		if ctr+recvWindow <= c.recvMaxCtr {
			return nil, errors.New("p2p: cipher counter too old")
		}
		if c.recvSeen[ctr] {
			return nil, errors.New("p2p: replayed packet")
		}
	}
	pt, err := c.aead.Open(nil, c.nonce(ctr), ciphertext, aad)
	if err != nil {
		return nil, ErrAuth
	}
	if ctr > c.recvMaxCtr {
		// 水位推进时增量淘汰出窗计数器（此前超限整表清空，
		// 窗口内旧计数器记录全丢，重放包可绕过检查）。
		// 前跳距离以窗口倍数为上限：乱造的 ctr（如 2^60）会让循环空转
		// 天文数字次冻结会话——合法加密流的前跳绝不可能超过窗口数倍。
		if ctr-c.recvMaxCtr > recvWindow*4 {
			return nil, errors.New("p2p: cipher counter jump too large")
		}
		for old := c.recvMaxCtr + 1; old <= ctr; old++ {
			delete(c.recvSeen, old-recvWindow)
		}
		c.recvMaxCtr = ctr
	}
	c.recvSeen[ctr] = true
	return pt, nil
}

// ---------- X25519 辅助 ----------

func genX25519() (priv, pub []byte, err error) {
	priv = RandomBytes(32)
	pub, err = curve25519.X25519(priv, curve25519.Basepoint)
	if err != nil {
		return nil, nil, err
	}
	return priv, pub, nil
}

func x25519(priv, peerPub []byte) ([]byte, error) {
	shared, err := curve25519.X25519(priv, peerPub)
	if err != nil {
		return nil, fmt.Errorf("p2p: x25519: %w", err)
	}
	return shared, nil
}
