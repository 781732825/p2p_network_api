package wire

import (
	"bytes"
	"errors"
	"testing"
)

// 信令安全信封的往返：盖章后能解回原载荷 + 时间戳 + nonce。
func TestSignRoundTrip(t *testing.T) {
	secret := "api-secret"
	payload := []byte("hello signaling")
	nonce := testNonce()
	ts := int64(1700000000)

	sealed := SealSign(payload, secret, ts, nonce)
	if len(sealed) != len(payload)+SecTailSize {
		t.Fatalf("长度应为 payload+%d，实际 %d", SecTailSize, len(sealed))
	}

	clean, gotTs, gotNonce, err := OpenSign(sealed, secret)
	if err != nil {
		t.Fatalf("OpenSign: %v", err)
	}
	if !bytes.Equal(clean, payload) {
		t.Errorf("载荷=%q want %q", clean, payload)
	}
	if gotTs != ts {
		t.Errorf("时间戳=%d want %d", gotTs, ts)
	}
	if !bytes.Equal(gotNonce, nonce) {
		t.Errorf("nonce 不符")
	}
}

// secret 为空 = 未启用：原样返回，不做任何校验。
//
// 这条语义很重要：服务器关闭 sig_secure 时，客户端不应因为
// 载荷里恰好有 56 字节尾巴而被误判。
func TestSignDisabledWhenSecretEmpty(t *testing.T) {
	payload := []byte("plain")
	clean, ts, nonce, err := OpenSign(payload, "")
	if err != nil {
		t.Fatalf("未启用时不应报错: %v", err)
	}
	if !bytes.Equal(clean, payload) {
		t.Errorf("应原样返回，实际 %q", clean)
	}
	if ts != 0 || nonce != nil {
		t.Errorf("未启用时 ts/nonce 应为零值")
	}
}

// 篡改载荷必须被 HMAC 拦下。
//
// 这是"防盲改"的核心：攻击者能改包但算不出新 MAC。
func TestSignRejectsTamperedPayload(t *testing.T) {
	secret := "s"
	sealed := SealSign([]byte("original"), secret, 1700000000, testNonce())

	// 改第一个字节（载荷区）
	bad := append([]byte{}, sealed...)
	bad[0] ^= 0xff
	if _, _, _, err := OpenSign(bad, secret); !errors.Is(err, ErrAuth) {
		t.Errorf("篡改载荷应 ErrAuth，实际 %v", err)
	}

	// 改时间戳
	bad2 := append([]byte{}, sealed...)
	bad2[len(bad2)-SecTailSize] ^= 0xff
	if _, _, _, err := OpenSign(bad2, secret); !errors.Is(err, ErrAuth) {
		t.Errorf("篡改时间戳应 ErrAuth，实际 %v", err)
	}

	// 改 nonce
	bad3 := append([]byte{}, sealed...)
	bad3[len(bad3)-SecTailSize+8] ^= 0xff
	if _, _, _, err := OpenSign(bad3, secret); !errors.Is(err, ErrAuth) {
		t.Errorf("篡改 nonce 应 ErrAuth，实际 %v", err)
	}

	// 改 MAC
	bad4 := append([]byte{}, sealed...)
	bad4[len(bad4)-1] ^= 0xff
	if _, _, _, err := OpenSign(bad4, secret); !errors.Is(err, ErrAuth) {
		t.Errorf("篡改 MAC 应 ErrAuth，实际 %v", err)
	}
}

// 错误 secret 必须失败。
func TestSignRejectsWrongSecret(t *testing.T) {
	sealed := SealSign([]byte("x"), "secret-a", 1700000000, testNonce())
	if _, _, _, err := OpenSign(sealed, "secret-b"); !errors.Is(err, ErrAuth) {
		t.Errorf("错误 secret 应 ErrAuth，实际 %v", err)
	}
}

// 载荷短于尾巴时必须报 ErrShortPacket 而不是越界。
func TestSignRejectsShortPayload(t *testing.T) {
	for _, n := range []int{0, 1, SecTailSize - 1} {
		_, _, _, err := OpenSign(make([]byte, n), "s")
		if !errors.Is(err, ErrShortPacket) {
			t.Errorf("长度 %d 应 ErrShortPacket，实际 %v", n, err)
		}
	}
}

// 空载荷也能盖章/验章（部分通知帧没有载荷）。
func TestSignEmptyPayload(t *testing.T) {
	sealed := SealSign(nil, "s", 123, testNonce())
	clean, ts, _, err := OpenSign(sealed, "s")
	if err != nil {
		t.Fatalf("空载荷应可验证: %v", err)
	}
	if len(clean) != 0 {
		t.Errorf("清理后应为空，实际 %q", clean)
	}
	if ts != 123 {
		t.Errorf("ts=%d want 123", ts)
	}
}

// 每次盖章必须用不同 nonce 才能防重放（同 nonce 同载荷 → 同 MAC → 可重放）。
func TestSignNoncePreventsReplay(t *testing.T) {
	secret := "s"
	p := []byte("same")
	a := SealSign(p, secret, 1000, bytes.Repeat([]byte{1}, SecNonceSize))
	b := SealSign(p, secret, 1000, bytes.Repeat([]byte{2}, SecNonceSize))
	if bytes.Equal(a, b) {
		t.Fatal("不同 nonce 必须产生不同信封（否则可重放）")
	}
}

// 包头编解码：PutHeader / ParseHeader 往返，且拒绝非法魔数与版本。
func TestHeaderRoundTrip(t *testing.T) {
	b := make([]byte, HeaderSz)
	PutHeader(b, TypeData)
	typ, err := ParseHeader(b)
	if err != nil {
		t.Fatalf("ParseHeader: %v", err)
	}
	if typ != TypeData {
		t.Errorf("type=%#x want %#x", typ, TypeData)
	}
	if b[0] != Magic0 || b[1] != Magic1 || b[2] != Version {
		t.Errorf("包头字节不符: %v", b)
	}
}

func TestParseHeaderRejects(t *testing.T) {
	cases := []struct {
		name string
		b    []byte
	}{
		{"空", nil},
		{"过短", []byte{'P', '2', Version}},
		{"魔数错", []byte{'X', '2', Version, TypeData}},
		{"魔数错2", []byte{'P', '9', Version, TypeData}},
		{"版本错", []byte{'P', '2', Version + 1, TypeData}},
	}
	for _, c := range cases {
		if _, err := ParseHeader(c.b); err == nil {
			t.Errorf("%s 应被拒绝", c.name)
		}
	}
}

// NATName 对全部枚举都要有可读名字：日志与自检报告靠它。
func TestNATNameCoversAll(t *testing.T) {
	types := []uint8{
		NATUnknown, NATNone, NATFullCone, NATRestrictedCone,
		NATPortRestricted, NATSymmetric, NATRestrictedOrFull,
	}
	seen := make(map[string]bool)
	for _, ty := range types {
		n := NATName(ty)
		if n == "" {
			t.Errorf("NAT 类型 %d 没有名字", ty)
		}
		if seen[n] {
			t.Errorf("NAT 类型 %d 的名字 %q 与之前重复", ty, n)
		}
		seen[n] = true
	}
	// 未知值不得 panic
	if NATName(200) == "" {
		t.Error("未知 NAT 值也应返回可读文本")
	}
}

// 编解码缓冲区：U32/U64/U16/U8/Str/Raw 往返。
func TestBufRdRoundTrip(t *testing.T) {
	b := NewBuf(64)
	b.U8(7)
	b.U16(1000)
	b.U32(100000)
	b.U64(1 << 40)
	b.Str("hello")
	b.Raw([]byte{1, 2, 3})
	b.Raw(nil)

	r := NewRd(b.Bytes())
	if got := r.U8(); got != 7 {
		t.Errorf("U8=%d want 7", got)
	}
	if got := r.U16(); got != 1000 {
		t.Errorf("U16=%d want 1000", got)
	}
	if got := r.U32(); got != 100000 {
		t.Errorf("U32=%d want 100000", got)
	}
	if got := r.U64(); got != 1<<40 {
		t.Errorf("U64=%d want %d", got, uint64(1)<<40)
	}
	if got := r.Str(); got != "hello" {
		t.Errorf("Str=%q want hello", got)
	}
	if got := r.Raw(3); !bytes.Equal(got, []byte{1, 2, 3}) {
		t.Errorf("Raw=%v", got)
	}
	if r.Err() != nil {
		t.Errorf("不应有错误: %v", r.Err())
	}
	if r.Remaining() != 0 {
		t.Errorf("应读完，剩余 %d", r.Remaining())
	}
}

// 读取越界必须置错而不是 panic 或返回垃圾。
func TestRdOutOfBoundsSetsError(t *testing.T) {
	r := NewRd([]byte{1, 2})
	_ = r.U32() // 需要 4 字节，只有 2
	if r.Err() == nil {
		t.Error("越界读取应置错")
	}
	// 置错后继续读也必须安全
	_ = r.U64()
	_ = r.Str()
	_ = r.Raw(100)
	if r.Err() == nil {
		t.Error("置错后应保持错误态")
	}
}

// Str 的长度字段被篡改成超大值时不得分配巨量内存或越界。
func TestRdStrWithHugeLengthIsSafe(t *testing.T) {
	b := NewBuf(8).U16(0xffff).Bytes() // 声称 65535 字节
	r := NewRd(b)
	got := r.Str()
	if r.Err() == nil {
		t.Error("长度超出剩余数据应置错")
	}
	if got != "" {
		t.Errorf("越界时应返回空串，实际长度 %d", len(got))
	}
}

// testNonce 生成 16 字节测试用 nonce。
func testNonce() []byte {
	b := make([]byte, SecNonceSize)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}
