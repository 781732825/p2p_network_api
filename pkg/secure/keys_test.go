package secure

import (
	"bytes"
	"testing"
)

// GenerateKey：长度钳制在 4~8，字符集不含易混淆字符。
//
// 用户要口头/手抄这个 KEY，混淆字符（0/O、1/l/I）会造成大量
// "KEY 明明对却连不上"的误报。
func TestGenerateKeyLengthAndCharset(t *testing.T) {
	const charset = "abcdefghjkmnpqrstuvwxyz23456789"
	for _, n := range []int{-5, 0, 1, 3, 4, 6, 8, 12, 100} {
		k := GenerateKey(n)
		want := n
		if want < 4 {
			want = 4
		}
		if want > 8 {
			want = 8
		}
		if len(k) != want {
			t.Errorf("GenerateKey(%d) 长度应为 %d，实际 %d", n, want, len(k))
		}
		for _, c := range k {
			if !bytes.ContainsRune([]byte(charset), c) {
				t.Errorf("GenerateKey(%d)=%q 含字符集外字符 %q", n, k, c)
			}
		}
	}
}

// GenerateKey 必须真的随机（连续两次不能相同）。
func TestGenerateKeyRandomness(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 200; i++ {
		k := GenerateKey(8)
		if seen[k] {
			t.Fatalf("GenerateKey 重复：%q（熵不足？）", k)
		}
		seen[k] = true
	}
}

// 密钥派生：同一 KEY 稳定、不同 KEY 不同、各类派生互不相同。
func TestKeyDerivations(t *testing.T) {
	k := "testkey1"
	other := "testkey2"

	if !bytes.Equal(PunchKey(k), PunchKey(k)) {
		t.Error("PunchKey 对同一 KEY 必须稳定")
	}
	if bytes.Equal(PunchKey(k), PunchKey(other)) {
		t.Error("不同 KEY 必须派生不同打洞密钥")
	}

	// 四类派生必须彼此不同：否则某个用途的密钥能冒充另一用途
	variants := [][]byte{
		PunchKey(k), HandshakeKey(k),
		PunchKeyForChallenge(k, bytes.Repeat([]byte{1}, 16)),
		HandshakeKeyForChallenge(k, bytes.Repeat([]byte{1}, 16)),
	}
	for i := 0; i < len(variants); i++ {
		for j := i + 1; j < len(variants); j++ {
			if bytes.Equal(variants[i], variants[j]) {
				t.Errorf("派生 %d 与 %d 相同：用途隔离失效", i, j)
			}
		}
	}
	if len(PunchKey(k)) != KeySize {
		t.Errorf("派生密钥长度应为 %d", KeySize)
	}
}

// 按 challenge 派生的密钥必须随 challenge 变化（防同一 KEY 的并发连接串线）。
func TestChallengeDerivationIsolatesConcurrentConnections(t *testing.T) {
	k := "samekey"
	c1 := bytes.Repeat([]byte{1}, 16)
	c2 := bytes.Repeat([]byte{2}, 16)

	if bytes.Equal(PunchKeyForChallenge(k, c1), PunchKeyForChallenge(k, c2)) {
		t.Error("不同 challenge 必须派生不同打洞密钥")
	}
	if bytes.Equal(HandshakeKeyForChallenge(k, c1), HandshakeKeyForChallenge(k, c2)) {
		t.Error("不同 challenge 必须派生不同握手密钥")
	}
	// 与不带 challenge 的版本也必须不同
	if bytes.Equal(PunchKeyForChallenge(k, c1), PunchKey(k)) {
		t.Error("带 challenge 的派生不得等于不带 challenge 的派生")
	}
}

// 打洞标签：正确标签通过、篡改失败、恒时比较。
func TestPunchTagVerify(t *testing.T) {
	pk := PunchKey("k")
	nonce := RandomBytes(16)
	tag := PunchTag(pk, nonce)
	if len(tag) != TagSize {
		t.Errorf("Tag 长度应为 %d，实际 %d", TagSize, len(tag))
	}
	if !VerifyPunch(pk, nonce, tag) {
		t.Error("正确标签应通过")
	}

	// 篡改标签
	bad := append([]byte{}, tag...)
	bad[0] ^= 0xff
	if VerifyPunch(pk, nonce, bad) {
		t.Error("篡改标签必须失败")
	}
	// 篡改 nonce
	badNonce := append([]byte{}, nonce...)
	badNonce[0] ^= 0xff
	if VerifyPunch(pk, badNonce, tag) {
		t.Error("篡改 nonce 必须失败")
	}
	// 换密钥
	if VerifyPunch(PunchKey("other"), nonce, tag) {
		t.Error("错误密钥必须失败")
	}
	// 长度不符不得 panic
	if VerifyPunch(pk, nonce, nil) {
		t.Error("空标签必须失败")
	}
	if VerifyPunch(pk, nonce, []byte{1, 2, 3}) {
		t.Error("短标签必须失败")
	}
}

// KeyProof：证明值必须依赖 proofHash 与消息两者。
func TestKeyProof(t *testing.T) {
	salt := RandomBytes(16)
	ph1 := KeyProofHash("key1", salt)
	ph2 := KeyProofHash("key2", salt)
	if bytes.Equal(ph1, ph2) {
		t.Error("不同 KEY 的 proofHash 必须不同")
	}
	if len(ph1) != KeySize {
		t.Errorf("proofHash 长度应为 %d", KeySize)
	}

	msg := RandomBytes(36) // challenge(16)+id(4)+nonce(16)
	p1 := KeyProof(ph1, msg)
	if !bytes.Equal(p1, KeyProof(ph1, msg)) {
		t.Error("同一输入的证明必须稳定（否则对端无法验证）")
	}
	if bytes.Equal(p1, KeyProof(ph2, msg)) {
		t.Error("不同 proofHash 的证明必须不同")
	}
	otherMsg := append([]byte{}, msg...)
	otherMsg[0] ^= 0xff
	if bytes.Equal(p1, KeyProof(ph1, otherMsg)) {
		t.Error("不同消息的证明必须不同")
	}
}

// KeyProofHash 的盐必须生效（同一 KEY 不同盐 → 不同哈希）。
//
// 这让服务器无法通过对比哈希判断"两个设备是否用同一个 KEY"。
func TestKeyProofHashSaltMatters(t *testing.T) {
	a := KeyProofHash("samekey", RandomBytes(16))
	b := KeyProofHash("samekey", RandomBytes(16))
	if bytes.Equal(a, b) {
		t.Error("不同盐必须产生不同哈希")
	}
}

// 上传贡献签名：覆盖全部字段，任一字段被改都必须验签失败。
//
// 这是"刷上传量换奖励"的唯一防线——签名漏掉哪个字段，
// 那个字段就能被中间人篡改。
func TestCreditSigCoversAllFields(t *testing.T) {
	pub, priv := GenerateSigningKeypair()
	const (
		fileKey    = "abc123"
		group      = "g1"
		downloader = uint32(11)
		seeder     = uint32(22)
		nbytes     = uint64(4096)
		ts         = int64(1700000000)
		reqID      = "req-1"
	)
	sig := CreditSig(priv, fileKey, group, downloader, seeder, nbytes, ts, reqID)
	if !VerifyCreditSig(pub, fileKey, group, downloader, seeder, nbytes, ts, reqID, sig) {
		t.Fatal("正确签名应通过")
	}

	// 逐字段篡改
	cases := []struct {
		name string
		ok   bool
	}{
		{"fileKey", VerifyCreditSig(pub, "other", group, downloader, seeder, nbytes, ts, reqID, sig)},
		{"group", VerifyCreditSig(pub, fileKey, "g2", downloader, seeder, nbytes, ts, reqID, sig)},
		{"downloader", VerifyCreditSig(pub, fileKey, group, 99, seeder, nbytes, ts, reqID, sig)},
		{"seeder", VerifyCreditSig(pub, fileKey, group, downloader, 99, nbytes, ts, reqID, sig)},
		{"bytes", VerifyCreditSig(pub, fileKey, group, downloader, seeder, nbytes+1, ts, reqID, sig)},
		{"ts", VerifyCreditSig(pub, fileKey, group, downloader, seeder, nbytes, ts+1, reqID, sig)},
		{"requestID", VerifyCreditSig(pub, fileKey, group, downloader, seeder, nbytes, ts, "req-2", sig)},
	}
	for _, c := range cases {
		if c.ok {
			t.Errorf("篡改 %s 后签名必须失败", c.name)
		}
	}

	// 换公钥
	otherPub, _ := GenerateSigningKeypair()
	if VerifyCreditSig(otherPub, fileKey, group, downloader, seeder, nbytes, ts, reqID, sig) {
		t.Error("错误公钥必须失败")
	}
}

// CreditMessage 的字段拼接必须无歧义：
// ("ab","c") 与 ("a","bc") 不能产生相同字节（长度前缀的意义）。
func TestCreditMessageUnambiguous(t *testing.T) {
	m1 := CreditMessage("ab", "c", 1, 2, 3, 4, "r")
	m2 := CreditMessage("a", "bc", 1, 2, 3, 4, "r")
	if bytes.Equal(m1, m2) {
		t.Fatal("字段边界必须由长度前缀区分，否则可构造碰撞")
	}
}

// 连接结果报告签名同样必须覆盖所有字段。
func TestConnectReportSigCoversAllFields(t *testing.T) {
	pub, priv := GenerateSigningKeypair()
	ch := RandomBytes(16)
	const (
		reporter  = uint32(1)
		target    = uint32(2)
		duration  = uint64(1234)
		ts        = uint64(1700000000)
		requestID = "r1"
		transport = "udp"
	)
	sig := ConnectReportSig(priv, ch, reporter, target, true, true, true, false, true, true, false, true, transport, duration, ts, requestID)
	if !VerifyConnectReportSig(pub, ch, reporter, target, true, true, true, false, true, true, false, true, transport, duration, ts, requestID, sig) {
		t.Fatal("正确签名应通过")
	}

	// 翻转任一 flag
	if VerifyConnectReportSig(pub, ch, reporter, target, false, true, true, false, true, true, false, true, transport, duration, ts, requestID, sig) {
		t.Error("篡改 isSwarm 必须失败")
	}
	if VerifyConnectReportSig(pub, ch, reporter, target, true, false, true, false, true, true, false, true, transport, duration, ts, requestID, sig) {
		t.Error("篡改 udpAttempt 必须失败")
	}
	// 改 transport / duration / ts / requestID
	if VerifyConnectReportSig(pub, ch, reporter, target, true, true, true, false, true, true, false, true, "tcp", duration, ts, requestID, sig) {
		t.Error("篡改 transport 必须失败")
	}
	if VerifyConnectReportSig(pub, ch, reporter, target, true, true, true, false, true, true, false, true, transport, duration+1, ts, requestID, sig) {
		t.Error("篡改 duration 必须失败")
	}
	if VerifyConnectReportSig(pub, ch, reporter, target, true, true, true, false, true, true, false, true, transport, duration, ts+1, requestID, sig) {
		t.Error("篡改 ts 必须失败")
	}
	if VerifyConnectReportSig(pub, ch, reporter, target, true, true, true, false, true, true, false, true, transport, duration, ts, "r2", sig) {
		t.Error("篡改 requestID 必须失败")
	}
	// 改 challenge（防跨连接重放）
	ch2 := append([]byte{}, ch...)
	ch2[0] ^= 0xff
	if VerifyConnectReportSig(pub, ch2, reporter, target, true, true, true, false, true, true, false, true, transport, duration, ts, requestID, sig) {
		t.Error("篡改 challenge 必须失败（防跨连接重放）")
	}
}

// ConnectReportMessage 的 flag 区必须按固定顺序占位，不能因为 false 而省略。
//
// 若省略，不同 flag 组合会产生相同字节，签名可被替换。
func TestConnectReportFlagsArePositional(t *testing.T) {
	ch := RandomBytes(16)
	a := ConnectReportMessage(ch, 1, 2, true, false, false, false, false, false, false, false, "udp", 1, 2, "r")
	b := ConnectReportMessage(ch, 1, 2, false, true, false, false, false, false, false, false, "udp", 1, 2, "r")
	if bytes.Equal(a, b) {
		t.Fatal("不同 flag 组合必须产生不同消息（flag 必须占固定位置）")
	}
}

// LoginSig / VerifyLoginSig 往返。
func TestLoginSig(t *testing.T) {
	pub, priv := GenerateSigningKeypair()
	sig := LoginSig(priv, 12345, 1700000000)
	if !VerifyLoginSig(pub, 12345, 1700000000, sig) {
		t.Fatal("正确签名应通过")
	}
	if VerifyLoginSig(pub, 12346, 1700000000, sig) {
		t.Error("篡改 ID 必须失败")
	}
	if VerifyLoginSig(pub, 12345, 1700000001, sig) {
		t.Error("篡改时间戳必须失败")
	}
	otherPub, _ := GenerateSigningKeypair()
	if VerifyLoginSig(otherPub, 12345, 1700000000, sig) {
		t.Error("错误公钥必须失败")
	}
	// 空签名不得 panic
	if VerifyLoginSig(pub, 12345, 1700000000, nil) {
		t.Error("空签名必须失败")
	}
}

// 心跳签名往返：地址变化时靠它可信地迁移在线位置。
func TestBeatSig(t *testing.T) {
	pub, priv := GenerateSigningKeypair()
	sig := BeatSig(priv, 777, 1700000000)
	if !VerifyBeatSig(pub, 777, 1700000000, sig) {
		t.Fatal("正确心跳签名应通过")
	}
	if VerifyBeatSig(pub, 778, 1700000000, sig) {
		t.Error("篡改 ID 必须失败")
	}
	if VerifyBeatSig(pub, 777, 1700000001, sig) {
		t.Error("篡改时间戳必须失败")
	}
	otherPub, _ := GenerateSigningKeypair()
	if VerifyBeatSig(otherPub, 777, 1700000000, sig) {
		t.Error("错误公钥必须失败")
	}
	// login 签名不得冒充 heartbeat 签名（kind 前缀隔离）
	loginSig := LoginSig(priv, 777, 1700000000)
	if VerifyBeatSig(pub, 777, 1700000000, loginSig) {
		t.Error("login 签名不得被当作心跳签名接受（kind 隔离失效）")
	}
}
