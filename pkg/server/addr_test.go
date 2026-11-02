package server

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"p2p/pkg/wire"
)

// sameUDPAddr 必须按 IP+端口语义比较，不能按字符串。
//
// 这是 PUNCH_ACK 匹配的唯一依据：IPv6 有多种等价呈现
// （::ffff:1.2.3.4 与 1.2.3.4、压缩形式与展开形式），
// 字符串比较会误判不一致 → ACK 被静默丢弃 → 打洞空跑至超时。
// 表现是"能连上但要多等十几秒"，非常难定位。
func TestSameUDPAddrSemantic(t *testing.T) {
	cases := []struct {
		name  string
		addr  *net.UDPAddr
		s     string
		match bool
	}{
		{"IPv4 完全相同", &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}, "1.2.3.4:80", true},
		{"端口不同", &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}, "1.2.3.4:81", false},
		{"IP 不同", &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}, "1.2.3.5:80", false},
		// IPv4-mapped IPv6 与纯 IPv4 必须等价
		{"v4-mapped vs v4", &net.UDPAddr{IP: net.ParseIP("::ffff:1.2.3.4"), Port: 80}, "1.2.3.4:80", true},
		// IPv6 压缩 vs 展开
		{"v6 压缩 vs 展开", &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 443}, "[2001:db8:0:0:0:0:0:1]:443", true},
		// 链路本地带 zone
		{"带 zone", &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 9}, "[fe80::1%eth0]:9", true},
		{"非法端口", &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}, "1.2.3.4:abc", false},
		{"无端口", &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}, "1.2.3.4", false},
		{"非法 IP", &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}, "not-an-ip:80", false},
	}
	for _, c := range cases {
		if got := sameUDPAddr(c.addr, c.s); got != c.match {
			t.Errorf("%s: sameUDPAddr=%v want %v", c.name, got, c.match)
		}
	}

	// nil 地址与空串必须安全返回 false
	if sameUDPAddr(nil, "1.2.3.4:80") {
		t.Error("nil 地址应返回 false")
	}
	if sameUDPAddr(&net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}, "") {
		t.Error("空串应返回 false")
	}
}

// addrKey 必须稳定且能区分不同地址。
func TestAddrKey(t *testing.T) {
	a := &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}
	b := &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 81}
	if addrKey(a) == addrKey(b) {
		t.Error("不同端口必须产生不同键")
	}
	if addrKey(a) != addrKey(&net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 80}) {
		t.Error("相同地址必须产生相同键")
	}
}

// setAddrIdx 在设备迁移地址时必须清理旧键，否则旧地址会指向该设备，
// 从旧地址来的包被误认成"这是该设备的当前地址"。
func TestSetAddrIdxCleansOldKey(t *testing.T) {
	s := &Server{addrIdx: make(map[string]uint32)}
	d := &device{addr: &net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 1}}

	s.setAddrIdx(d, 7, d.addr)
	if s.addrIdx[addrKey(d.addr)] != 7 {
		t.Fatal("首次设置应建立索引")
	}

	// 迁移到新地址
	newAddr := &net.UDPAddr{IP: net.ParseIP("2.2.2.2"), Port: 2}
	oldKey := addrKey(d.addr)
	s.setAddrIdx(d, 7, newAddr)
	d.addr = newAddr

	if got := s.addrIdx[addrKey(newAddr)]; got != 7 {
		t.Errorf("新地址应指向设备 7，实际 %d", got)
	}
	if _, ok := s.addrIdx[oldKey]; ok {
		t.Error("旧地址键必须被清理，否则旧地址会被误认")
	}
}

// setAddrIdx 不得删除其他设备的索引。
func TestSetAddrIdxKeepsOthers(t *testing.T) {
	s := &Server{addrIdx: make(map[string]uint32)}
	addrOther := &net.UDPAddr{IP: net.ParseIP("9.9.9.9"), Port: 9}
	s.addrIdx[addrKey(addrOther)] = 99 // 另一个设备

	d := &device{addr: &net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 1}}
	s.setAddrIdx(d, 7, d.addr)

	if s.addrIdx[addrKey(addrOther)] != 99 {
		t.Error("不得影响其他设备的索引")
	}
}

// 首次设置（d.addr 为 nil）必须可用。
func TestSetAddrIdxFirstTime(t *testing.T) {
	s := &Server{addrIdx: make(map[string]uint32)}
	d := &device{} // addr == nil
	addr := &net.UDPAddr{IP: net.ParseIP("3.3.3.3"), Port: 3}
	s.setAddrIdx(d, 5, addr)
	if s.addrIdx[addrKey(addr)] != 5 {
		t.Error("首次设置应建立索引")
	}
}

// secErrPayload 必须包含密钥、窗口、服务器时间三段，
// 客户端靠它自动校时并重试（否则时钟偏差会让所有请求被拒）。
func TestSecErrPayloadFormat(t *testing.T) {
	fc := defaultConfig()
	fc.APISecret = "test-secret"
	fc.SigReplayMin = 30
	s := newOpsTestServer(fc)

	p := s.secErrPayload()
	if len(p) == 0 {
		t.Fatal("secErrPayload 不应为空")
	}
	// errPayload 是 str 编码，先用 Rd 解出字符串
	msg := decodeErrPayload(t, p)
	if msg == "" {
		t.Fatal("载荷应含错误消息")
	}
	if !strings.HasPrefix(msg, "SEC:test-secret|30|") {
		t.Errorf("格式应为 SEC:<secret>|<window>|<now>，实际 %q", msg)
	}
	// 第三段必须是当前时间附近（客户端靠它校时）
	parts := strings.Split(msg, "|")
	if len(parts) != 3 {
		t.Fatalf("应有 3 段，实际 %d: %q", len(parts), msg)
	}
	ts, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		t.Fatalf("第三段应是 Unix 秒，实际 %q", parts[2])
	}
	if d := time.Now().Unix() - ts; d < -5 || d > 5 {
		t.Errorf("服务器时间偏差过大: %d 秒", d)
	}
}

// decodeErrPayload 解出 errPayload 里的字符串（str 编码：u16 长度 + 字节）。
func decodeErrPayload(t *testing.T, p []byte) string {
	t.Helper()
	r := wire.NewRd(p)
	s := r.Str()
	if r.Err() != nil {
		t.Fatalf("解载荷失败: %v", r.Err())
	}
	return s
}
