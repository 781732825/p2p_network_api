package secure

import (
	"bytes"
	"testing"
)

// TestCipherReplayWindow 会话加密的防重放窗口：窗口内重放拒绝、
// 窗口外（计数器过旧）拒绝、水位推进后出窗条目增量淘汰（此前超限整表
// 清空会丢失窗口内记录，重放包可绕过检查）。
func TestCipherReplayWindow(t *testing.T) {
	key := make([]byte, 32)
	snd, err := NewCipher(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	rcv, err := NewCipher(key, 1) // 与发送方同 dir（nonce 构造一致）
	if err != nil {
		t.Fatal(err)
	}

	seal := func(ctr uint64, payload string) []byte {
		return snd.SealInto(nil, ctr, []byte(payload), nil)
	}

	// 正常收发 ctr 1..3
	cts := make(map[uint64][]byte)
	for i := uint64(1); i <= 3; i++ {
		ct := seal(i, "hello")
		cts[i] = ct
		pt, err := rcv.Open(i, ct, nil)
		if err != nil || !bytes.Equal(pt, []byte("hello")) {
			t.Fatalf("ctr %d 正常收发失败: %v", i, err)
		}
	}

	// 计数器跳到 6000（水位大幅推进）
	ct6000 := seal(6000, "jump")
	if _, err := rcv.Open(6000, ct6000, nil); err != nil {
		t.Fatalf("ctr 6000 应被接受: %v", err)
	}

	// 窗口外重放 ctr 2（6000-4096 < 2）→ 计数器过旧拒绝
	if _, err := rcv.Open(2, cts[2], nil); err == nil {
		t.Fatal("窗口外重放应被拒绝")
	}

	// 窗口内重放 ctr 6000 → 已见拒绝
	if _, err := rcv.Open(6000, ct6000, nil); err == nil {
		t.Fatal("窗口内重放应被拒绝")
	}

	// 大水位跳跃后，窗口内"未收到的计数器"对应的真实重放仍被拒绝：
	// 再发 ctr 5999，然后重放 ctr 6000（已收过）
	ct5999 := seal(5999, "near")
	if _, err := rcv.Open(5999, ct5999, nil); err != nil {
		t.Fatalf("ctr 5999 应被接受: %v", err)
	}
	if _, err := rcv.Open(6000, ct6000, nil); err == nil {
		t.Fatal("水位跳跃后窗口内重放应被拒绝")
	}
}

// TestRegisterSig 注册载荷签名：合法签名通过；任一字段被篡改
// （keyHash/keyPlain/name）后签名失配——覆盖授权 DoS 的攻击面。
func TestRegisterSig(t *testing.T) {
	pub, priv := GenerateSigningKeypair()
	salt := RandomBytes(16)
	keyHash := KeyProofHash("key-one", salt)

	sig := RegisterSig(priv, pub, salt, keyHash, "dev", "key-one")
	if !VerifyRegisterSig(pub, salt, keyHash, "dev", "key-one", sig) {
		t.Fatal("valid signature should verify")
	}

	// 篡改 keyHash（冒用公钥换 KEY）
	if VerifyRegisterSig(pub, salt, KeyProofHash("attacker", salt), "dev", "key-one", sig) {
		t.Fatal("tampered keyHash must fail")
	}
	// 热改 keyPlain / name
	if VerifyRegisterSig(pub, salt, keyHash, "dev", "attacker-key", sig) {
		t.Fatal("tampered keyPlain must fail")
	}
	if VerifyRegisterSig(pub, salt, keyHash, "renamed", "key-one", sig) {
		t.Fatal("tampered name must fail")
	}
	// 其他公钥验签
	otherPub, _ := GenerateSigningKeypair()
	if VerifyRegisterSig(otherPub, salt, keyHash, "dev", "key-one", sig) {
		t.Fatal("signature must not verify under a different pub")
	}
}
