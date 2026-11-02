package secure

import (
	"bytes"
	"testing"
)

// hsKey 构造一次握手用的共享 KEY（模拟双方约定的群组/设备密钥）。
func hsKey() []byte { return HandshakeKey("test-key-0123456789") }

// 完整握手：双方必须派生出相同且方向正确的会话密钥。
//
// 这是整个加密层的根基：两侧密钥不一致 → 之后每个包都解不开，
// 而表现形式只是"连不上"，极难定位。
func TestHandshakeFullFlow(t *testing.T) {
	key := hsKey()

	// 发起方 A
	h1, privA, err := NewHS1(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	wireHS1 := MarshalHS1(h1)

	// 应答方 B 解包并回包
	h1b, err := UnmarshalHS1(wireHS1)
	if err != nil {
		t.Fatal(err)
	}
	h2, sharedB, err := RespondHS2(key, h1b, h1b.Tag, 1)
	if err != nil {
		t.Fatalf("RespondHS2: %v", err)
	}
	wireHS2 := MarshalHS2(h2)

	// 发起方 A 校验 HS2 并派生
	h2a, err := UnmarshalHS2(wireHS2)
	if err != nil {
		t.Fatal(err)
	}
	sharedA, aI2R, aR2I, err := FinishHS2(key, h1, h2a, privA)
	if err != nil {
		t.Fatalf("FinishHS2: %v", err)
	}

	// 应答方 B 派生
	bI2R, bR2I := FinishHS1(sharedB, h1.Nonce, h2.Nonce)

	// 共享密钥必须一致
	if !bytes.Equal(sharedA, sharedB) {
		t.Fatal("X25519 共享密钥不一致")
	}
	// 方向必须对应：A 的 i2r == B 的 i2r，A 的 r2i == B 的 r2i
	if !bytes.Equal(aI2R, bI2R) {
		t.Error("i2r 方向密钥不一致")
	}
	if !bytes.Equal(aR2I, bR2I) {
		t.Error("r2i 方向密钥不一致")
	}
	// 两个方向必须是不同密钥（否则同一 nonce 下加解密会互相污染）
	if bytes.Equal(aI2R, aR2I) {
		t.Error("i2r 与 r2i 不得相同")
	}
	if len(aI2R) != KeySize {
		t.Errorf("会话密钥长度应为 %d，实际 %d", KeySize, len(aI2R))
	}
}

// 用派生出的会话密钥真正加解密一轮（端到端证明握手可用）。
func TestHandshakeDerivedKeysWork(t *testing.T) {
	key := hsKey()
	h1, privA, _ := NewHS1(key, 1)
	h2, sharedB, err := RespondHS2(key, h1, h1.Tag, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, aI2R, aR2I, err := FinishHS2(key, h1, h2, privA)
	if err != nil {
		t.Fatal(err)
	}
	bI2R, bR2I := FinishHS1(sharedB, h1.Nonce, h2.Nonce)

	// A 用 i2r 发，B 用 i2r 收
	sendA, err := NewCipher(aI2R, 0)
	if err != nil {
		t.Fatal(err)
	}
	recvB, err := NewCipher(bI2R, 0)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("hello over the session")
	// 计数器从 1 开始（0 被保留为"非法"）
	sealed := sendA.SealInto(nil, 1, plain, nil)
	got, err := recvB.Open(1, sealed, nil)
	if err != nil {
		t.Fatalf("会话解密失败: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("明文不一致: %q", got)
	}

	// 反方向：B 用 r2i 发，A 用 r2i 收
	sendB, _ := NewCipher(bR2I, 1)
	recvA, _ := NewCipher(aR2I, 1)
	plain2 := []byte("reply direction")
	sealed2 := sendB.SealInto(nil, 1, plain2, nil)
	got2, err := recvA.Open(1, sealed2, nil)
	if err != nil {
		t.Fatalf("反方向解密失败: %v", err)
	}
	if !bytes.Equal(got2, plain2) {
		t.Fatalf("反方向明文不一致: %q", got2)
	}
}

// 持有错误 KEY 的一方必须被 HS1 的 Tag 拦下。
//
// 这是"KEY 验证"的唯一防线：若 Tag 校验有漏洞，
// 任何人都能对任意节点发起握手。
func TestHS1RejectsWrongKey(t *testing.T) {
	h1, _, err := NewHS1(hsKey(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := RespondHS2(HandshakeKey("wrong-key"), h1, h1.Tag, 1); err == nil {
		t.Fatal("错误 KEY 的 HS1 必须被拒绝")
	}
}

// HS1 的 Tag 被篡改必须被拒绝。
func TestHS1RejectsTamperedTag(t *testing.T) {
	key := hsKey()
	h1, _, _ := NewHS1(key, 1)
	tampered := *h1
	tampered.Tag = append([]byte{}, h1.Tag...)
	tampered.Tag[0] ^= 0xff
	if _, _, err := RespondHS2(key, &tampered, tampered.Tag, 1); err == nil {
		t.Fatal("篡改 Tag 的 HS1 必须被拒绝")
	}
}

// HS1 的公钥被替换必须被拒绝（Tag 覆盖了 Pub，替换后 MAC 不符）。
//
// 这防的是中间人：攻击者换掉发起方公钥想让自己成为对端，
// 但没有 hsKey 就算不出新 Tag。
func TestHS1RejectsTamperedPub(t *testing.T) {
	key := hsKey()
	h1, _, _ := NewHS1(key, 1)
	otherPriv, otherPub, _ := genX25519()
	_ = otherPriv
	tampered := &HS1{Pub: otherPub, Nonce: h1.Nonce, Tag: h1.Tag} // 沿用旧 Tag
	if _, _, err := RespondHS2(key, tampered, tampered.Tag, 1); err == nil {
		t.Fatal("替换公钥后 Tag 应失效，但被接受了")
	}
}

// HS2 的 Tag 被篡改必须被发起方拒绝。
//
// HS2 的 Tag 同时证明"持有 KEY"与"能算出共享密钥"，
// 伪造它需要同时具备两者。
func TestHS2RejectsTamperedTag(t *testing.T) {
	key := hsKey()
	h1, privA, _ := NewHS1(key, 1)
	h2, _, err := RespondHS2(key, h1, h1.Tag, 1)
	if err != nil {
		t.Fatal(err)
	}
	tampered := &HS2{Pub: h2.Pub, Nonce: h2.Nonce, Tag: append([]byte{}, h2.Tag...)}
	tampered.Tag[0] ^= 0xff
	if _, _, _, err := FinishHS2(key, h1, tampered, privA); err == nil {
		t.Fatal("篡改 Tag 的 HS2 必须被拒绝")
	}
}

// HS2 的公钥被替换（中间人把自己的公钥塞进来）必须被拒绝：
// 换公钥后共享密钥变了，Tag 就算不对。
func TestHS2RejectsTamperedPub(t *testing.T) {
	key := hsKey()
	h1, privA, _ := NewHS1(key, 1)
	h2, _, err := RespondHS2(key, h1, h1.Tag, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, mitmPub, _ := genX25519()
	tampered := &HS2{Pub: mitmPub, Nonce: h2.Nonce, Tag: h2.Tag}
	if _, _, _, err := FinishHS2(key, h1, tampered, privA); err == nil {
		t.Fatal("替换公钥的 HS2 必须被拒绝（防中间人）")
	}
}

// 反方向：用别人的 hsKey 校验 HS2 也必须失败。
func TestHS2RejectsWrongKey(t *testing.T) {
	key := hsKey()
	h1, privA, _ := NewHS1(key, 1)
	h2, _, err := RespondHS2(key, h1, h1.Tag, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := FinishHS2(HandshakeKey("another-key"), h1, h2, privA); err == nil {
		t.Fatal("错误 KEY 校验 HS2 必须失败")
	}
}

// 双方 nonce 都参与派生：换掉任一 nonce 得到的密钥必须不同。
func TestDeriveKeysDependsOnBothNonces(t *testing.T) {
	shared := RandomBytes(32)
	nA, nB := RandomBytes(NonceSize), RandomBytes(NonceSize)

	k1, r1 := deriveKeys(shared, nA, nB)
	k2, r2 := deriveKeys(shared, nA, RandomBytes(NonceSize))
	if bytes.Equal(k1, k2) || bytes.Equal(r1, r2) {
		t.Error("换掉 nonceB 应得到不同密钥")
	}

	k3, _ := deriveKeys(shared, RandomBytes(NonceSize), nB)
	if bytes.Equal(k1, k3) {
		t.Error("换掉 nonceA 应得到不同密钥")
	}

	// 顺序敏感：交换 nonce 必须得到不同结果
	k4, _ := deriveKeys(shared, nB, nA)
	if bytes.Equal(k1, k4) {
		t.Error("nonce 顺序必须影响结果")
	}
}

// 共享密钥不同 → 派生的会话密钥必须不同。
func TestDeriveKeysDependsOnSharedSecret(t *testing.T) {
	nA, nB := RandomBytes(NonceSize), RandomBytes(NonceSize)
	k1, _ := deriveKeys(RandomBytes(32), nA, nB)
	k2, _ := deriveKeys(RandomBytes(32), nA, nB)
	if bytes.Equal(k1, k2) {
		t.Error("不同共享密钥必须派生不同会话密钥")
	}
}

// 序列化/反序列化的长度校验：任何长度不符都必须报错而不是 panic 或截断。
//
// 截断是危险的：把畸形包当成合法包处理，等于把解析器变成攻击面。
func TestHandshakeUnmarshalLengthChecks(t *testing.T) {
	good := make([]byte, HS1Size)
	for _, n := range []int{0, 1, 31, 32, 48, 63, 64, 66, 128} {
		if _, err := UnmarshalHS1(make([]byte, n)); err == nil {
			t.Errorf("HS1 长度 %d 应报错", n)
		}
		if _, err := UnmarshalHS2(make([]byte, n)); err == nil {
			t.Errorf("HS2 长度 %d 应报错", n)
		}
	}
	if _, err := UnmarshalHS1(good); err != nil {
		t.Errorf("合法长度 %d 应通过: %v", HS1Size, err)
	}
	if _, err := UnmarshalHS2(good); err != nil {
		t.Errorf("合法长度 %d 应通过: %v", HS2Size, err)
	}
}

// Marshal/Unmarshal 往返必须保真。
func TestHandshakeRoundTrip(t *testing.T) {
	key := hsKey()
	h1, _, _ := NewHS1(key, 1)
	got, err := UnmarshalHS1(MarshalHS1(h1))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Pub, h1.Pub) {
		t.Error("HS1 Pub 往返丢失")
	}
	if !bytes.Equal(got.Nonce, h1.Nonce) {
		t.Error("HS1 Nonce 往返丢失")
	}
	if !got.Verify(key) {
		t.Error("往返后 Tag 应仍然有效")
	}

	h2, _, err := RespondHS2(key, h1, h1.Tag, 1)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := UnmarshalHS2(MarshalHS2(h2))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got2.Pub, h2.Pub) || !bytes.Equal(got2.Nonce, h2.Nonce) || !bytes.Equal(got2.Tag, h2.Tag) {
		t.Error("HS2 往返丢失字段")
	}
}

// 每次握手必须用新的临时密钥：两次握手的 HS1 公钥不能相同。
//
// 复用临时密钥会破坏前向保密——一旦长期私钥泄漏，历史会话可被解密。
func TestHandshakeUsesFreshEphemeralKeys(t *testing.T) {
	key := hsKey()
	h1a, privA, _ := NewHS1(key, 1)
	h1b, privB, _ := NewHS1(key, 1)
	if bytes.Equal(h1a.Pub, h1b.Pub) {
		t.Error("两次握手不得复用同一临时公钥")
	}
	if bytes.Equal(privA, privB) {
		t.Error("两次握手不得复用同一临时私钥")
	}
	if bytes.Equal(h1a.Nonce, h1b.Nonce) {
		t.Error("两次握手不得复用同一 nonce")
	}
	_ = privB
}

// TagSize 截断到 16 字节：验证实现没有返回完整 HMAC（那会浪费带宽并暴露长度）。
func TestHSTagLength(t *testing.T) {
	h1, _, _ := NewHS1(hsKey(), 1)
	if len(h1.Tag) != TagSize {
		t.Errorf("HS1 Tag 长度应为 %d，实际 %d", TagSize, len(h1.Tag))
	}
	wireB := MarshalHS1(h1)
	if len(wireB) != HS1Size {
		t.Errorf("HS1 线上长度应为 %d，实际 %d", HS1Size, len(wireB))
	}
	if HS1Size != 32+NonceSize+TagSize+1 {
		t.Errorf("HS1Size 常量与实际布局不符：%d", HS1Size)
	}
	// 末字节必须是 Proto，且不参与 Tag（改它不应导致 Verify 失败）
	if wireB[len(wireB)-1] != 1 {
		t.Errorf("末字节应为 Proto=1，实际 %d", wireB[len(wireB)-1])
	}
	h1b, err := UnmarshalHS1(wireB)
	if err != nil {
		t.Fatalf("UnmarshalHS1: %v", err)
	}
	if h1b.Proto != 1 || !h1b.Verify(hsKey()) {
		t.Errorf("Proto 解析=%d，Verify=%v", h1b.Proto, h1b.Verify(hsKey()))
	}
}

// 旧的 64 字节格式必须被拒绝：不是静默当作 Proto=0 处理。
//
// 静默兼容会让"握手包被中间设备截断一个字节"与"对端很旧"无法区分，
// 排障时极难定位。首个正式发布前无已部署客户端，直接拒绝更清晰。
func TestHS1Rejects64ByteLegacyFormat(t *testing.T) {
	h1, _, _ := NewHS1(hsKey(), 1)
	full := MarshalHS1(h1)
	if _, err := UnmarshalHS1(full[:64]); err == nil {
		t.Error("64 字节旧格式必须被拒绝")
	}
	if _, err := UnmarshalHS1(append(full, 0)); err == nil {
		t.Error("66 字节必须被拒绝")
	}
}

// Proto 字节不参与认证：篡改它不应使 Tag 校验失败，
// 而应由上层的版本门槛拒绝（职责分离）。
func TestProtoByteNotCoveredByTag(t *testing.T) {
	h1, _, _ := NewHS1(hsKey(), 1)
	b := MarshalHS1(h1)
	b[len(b)-1] = 99
	h1b, err := UnmarshalHS1(b)
	if err != nil {
		t.Fatalf("UnmarshalHS1: %v", err)
	}
	if h1b.Proto != 99 {
		t.Errorf("Proto 应为 99，实际 %d", h1b.Proto)
	}
	if !h1b.Verify(hsKey()) {
		t.Error("Proto 不参与 Tag 计算，篡改它不应导致 Tag 校验失败")
	}
}
