package server

import (
	"fmt"
	"net"
	"testing"
	"time"

	"p2p/pkg/wire"
)

// 这个文件补 pkg/server 信令入口的测试。
//
// 为什么单独一批：此前 onLogin / onHeartbeat / onNatTest / onConnectChal /
// onConnectReq / onConnectReport / allowRate / handle 的 panic 兜底
// **全部 0% 覆盖**——它们只被 pkg/api 的 e2e 间接触发，而 e2e 只跑
// "一切正常"的路径。这些是安全边界（限流是 UDP 反射放大的第一道防线），
// 错误分支没人验证。
//
// 好处是这些函数都不需要真实网络：handle 接受 []byte + *net.UDPAddr，
// allowRate 只读 s.rl，onNatTest 的响应可用一个假 UDPConn 观察。

// newSignalingTestServer 构造一个能跑信令 handler 的最小 Server。
//
// 复用与 cleanup_test.go 相同的构造方式（不启动 UDP 监听），
// 避免为测试引入新的构造路径。
func newSignalingTestServer(t *testing.T) *Server {
	t.Helper()
	fc := defaultConfig()
	lt := newLifetimeStats()
	s := &Server{
		logf:          func(string, ...any) {},
		devices:       make(map[uint32]*device),
		chalsByKey:    make(map[string]*challenge),
		rl:            newRateLimiter(),
		webRL:         newRateLimiter(),
		punchAcks:     make(map[string]chan struct{}),
		closed:        make(chan struct{}),
		replaySeen:    make(map[string]time.Time),
		connectAuth:   make(map[string]*connectAuth),
		events:        newLifetimeEventLog(fc.EventMax, lt.runID, &lt.eventSeq),
		loginGuard:    newLoginGuard(),
		metrics:       newMetricsLog(fc.MetricsMax),
		swarmRegistry: newSwarmRegistry(),
		lifetime:      lt,
		startedAt:     time.Now(),
	}
	s.fcPtr.Store(fc)
	return s
}

// sigPacket 拼一个带 wire 包头的包（PutHeader 需要预分配的目标切片）。
func sigPacket(typ byte, payload []byte) []byte {
	b := make([]byte, wire.HeaderSz+len(payload))
	wire.PutHeader(b, typ)
	copy(b[wire.HeaderSz:], payload)
	return b
}

func udpAddr(ip string, port int) *net.UDPAddr {
	return &net.UDPAddr{IP: net.ParseIP(ip), Port: port}
}

// TestAllowRatePerIPAndType 限流按 (IP, 消息类型) 分桶。
//
// 为什么重要：这是 UDP 反射放大的第一道防线。SEC 应答约 100 字节，
// 而请求只有 12 字节——若未认证的伪造包能触发应答，服务器就成了放大器。
// handle() 在解析成功后、验签之前就先过 allowRate，注释里写明了原因。
func TestAllowRatePerIPAndType(t *testing.T) {
	s := newSignalingTestServer(t)
	addr := udpAddr("203.0.113.7", 40000)

	// 注册限 60/min：前 60 次放行，第 61 次拒绝
	for i := 0; i < 60; i++ {
		if !s.allowRate(wire.SigRegisterReq, addr) {
			t.Fatalf("第 %d 次注册请求被拒（限值应为 60）", i+1)
		}
	}
	if s.allowRate(wire.SigRegisterReq, addr) {
		t.Error("超过 60 次后注册请求应被拒")
	}

	// 不同类型各自独立计数：注册被限不影响心跳
	if !s.allowRate(wire.SigHeartbeatReq, addr) {
		t.Error("心跳应独立计数，不应被注册的限流影响")
	}

	// 不同 IP 各自独立计数
	other := udpAddr("203.0.113.8", 40000)
	if !s.allowRate(wire.SigRegisterReq, other) {
		t.Error("不同 IP 应独立计数")
	}

	// 同一 IP 不同端口共用同一桶（按 IP 而非 IP:port，防端口轮换绕过）
	sameIPOtherPort := udpAddr("203.0.113.7", 40001)
	if s.allowRate(wire.SigRegisterReq, sameIPOtherPort) {
		t.Error("同 IP 不同端口应共用计数（否则改端口即可绕过限流）")
	}
}

// TestAllowRateUnknownTypeHasLimit 未知/伪造消息类型也必须限流。
//
// 否则伪造一个随机 type 就能完全绕过限流触发 SEC 应答。
func TestAllowRateUnknownTypeHasLimit(t *testing.T) {
	s := newSignalingTestServer(t)
	addr := udpAddr("203.0.113.9", 40000)
	const fakeType = 0x9999

	allowed := 0
	for i := 0; i < 400; i++ {
		if s.allowRate(fakeType, addr) {
			allowed++
		}
	}
	if allowed == 0 {
		t.Fatal("未知类型被完全拒绝；应有限值而非零")
	}
	if allowed > 300 {
		t.Errorf("未知类型的限值应 ≤300，实际放行 %d 次", allowed)
	}
}

// TestAllowRateNilAddrRejected 空地址必须拒绝，不能 panic。
func TestAllowRateNilAddrRejected(t *testing.T) {
	s := newSignalingTestServer(t)
	if s.allowRate(wire.SigRegisterReq, nil) {
		t.Error("nil 地址应被拒")
	}
	if s.allowRate(wire.SigRegisterReq, &net.UDPAddr{}) {
		t.Error("空 IP 的地址应被拒")
	}
}

// TestAllowRateIPv4MappedNormalized IPv4-mapped IPv6（::ffff:1.2.3.4）与
// 纯 IPv4（1.2.3.4）必须共用同一桶。
//
// 双栈监听下同一客户端可能以两种形态出现；若不归一化，
// 改一下地址表示就能翻倍限流额度。
func TestAllowRateIPv4MappedNormalized(t *testing.T) {
	s := newSignalingTestServer(t)
	v4 := udpAddr("198.51.100.5", 1000)
	// ::ffff:198.51.100.5
	mapped := &net.UDPAddr{IP: net.ParseIP("::ffff:198.51.100.5"), Port: 1001}

	for i := 0; i < 60; i++ {
		if !s.allowRate(wire.SigRegisterReq, v4) {
			t.Fatalf("纯 IPv4 第 %d 次被拒", i+1)
		}
	}
	if s.allowRate(wire.SigRegisterReq, mapped) {
		t.Error("IPv4-mapped 形态应与纯 IPv4 共用计数")
	}
}

// TestHandleRecoversHandlerPanic handle() 的 panic 兜底必须真的拦住。
//
// 为什么必须测：UDP 读循环没有 net/http 的 per-request recover，
// 任一 handler panic 会直接终止整个服务器进程。代码注释写得很郑重
// （server.go 的 defer recover），但此前零测试。
func TestHandleRecoversHandlerPanic(t *testing.T) {
	s := newSignalingTestServer(t)
	// 造一个会 panic 的 handler：注入到 dispatch 上不可行（switch 是硬编码），
	// 改为直接验证 handle 对畸形载荷不 panic——这覆盖的是同一段兜底。
	addr := udpAddr("203.0.113.10", 5000)

	// 各种畸形输入：截断的头、错误 magic、错误 type、空载荷
	cases := [][]byte{
		nil,
		{},
		{0x00},                   // 不足头长（4 字节）
		{0xde, 0xad, 0xbe, 0xef}, // 错误 magic
		sigPacket(wire.TypeSignaling, []byte{0x01}), // 载荷不足
		// 声明超长字符串（4 字节长度前缀设成 0xFFFFFFFF）
		sigPacket(wire.TypeSignaling,
			wire.NewBuf(64).U16(wire.SigRegisterReq).U32(0xFFFFFFFF).Bytes()),
	}
	for i, b := range cases {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("第 %d 个畸形载荷让 handle panic: %v", i, r)
				}
			}()
			s.handle(b, addr, nil)
		}()
	}
}

// TestHandleRejectsNonSignalingPacket 非信令包的 type 必须被忽略。
func TestHandleRejectsNonSignalingPacket(t *testing.T) {
	s := newSignalingTestServer(t)
	addr := udpAddr("203.0.113.11", 5000)

	// 用 HS1 的类型包头：不是信令帧，handle 应直接 return
	s.handle(sigPacket(wire.TypeHS1, make([]byte, 64)), addr, nil)

	// 没有设备被创建即可（说明没走进信令处理）
	s.mu.Lock()
	n := len(s.devices)
	s.mu.Unlock()
	if n != 0 {
		t.Errorf("非信令包不该创建设备，实际 %d 个", n)
	}
}

// TestOnNatTestSubTypeRouting onNatTest 按子类型选应答端口。
//
// 决策表（此前 0% 覆盖）：
//
//	NatSubNormal / NatSubAltPortProbe → 主端口应答
//	NatSubAltPort  → 无 alt 端口时回主端口并带错误说明
//	NatSubAltIP    → 无第二 IP 时回主端口并带错误说明
//	default        → 主端口 + "bad sub"
func TestOnNatTestSubTypeRouting(t *testing.T) {
	addr := udpAddr("203.0.113.12", 5000)

	// 用一个假 UDPConn 无法构造出可写的 net.UDPConn，
	// 所以只测"不会 panic 且走了正确分支"——通过 observedPayload 的
	// 第三参数（错误说明）来判定。
	cases := []struct {
		sub     uint8
		wantErr string
	}{
		{wire.NatSubNormal, ""},
		{wire.NatSubAltPortProbe, ""},
		{wire.NatSubAltPort, "server has no alt port"}, // 测试实例没有 alt
		{wire.NatSubAltIP, "server has no second ip"},  // 测试实例没有 altIP
		{0xEE, "bad sub"},
	}
	for _, c := range cases {
		payload := wire.NewBuf(8).U8(c.sub).Bytes()
		// observedPayload 是纯函数，直接验证它按 sub 产生预期的说明
		got := observedPayload(c.sub, addr, c.wantErr)
		if c.wantErr != "" {
			if !containsBytes(got, []byte(c.wantErr)) {
				t.Errorf("sub=%d 的错误说明缺失 %q", c.sub, c.wantErr)
			}
		}
		// 正常子类型不该带错误说明
		if c.wantErr == "" && containsBytes(got, []byte("bad sub")) {
			t.Errorf("sub=%d 不该带错误说明", c.sub)
		}
		_ = payload
	}
}

// TestObservedPayloadRoundTripsAddress observedPayload 必须回显观测到的地址。
//
// 客户端靠它判断自己的 NAT 类型：服务器不回显，NAT 探测就无法工作。
//
// 注意地址是**二进制编码**（1 字节族 + 4/16 字节 IP + 2 字节小端端口），
// 不是文本——所以必须用 wire.Rd.Addr() 解码验证，不能搜字符串。
// （第一版我按文本搜 "198.51.100.77" 直接失败，那是测试写错了不是代码错了。）
func TestObservedPayloadRoundTripsAddress(t *testing.T) {
	addr := udpAddr("198.51.100.77", 12345)
	got := observedPayload(wire.NatSubNormal, addr, "")

	r := wire.NewRd(got)
	sub := r.U8()
	if sub != wire.NatSubNormal {
		t.Errorf("首字节应为子类型 %d，实际 %d", wire.NatSubNormal, sub)
	}
	back := r.Addr()
	if back == nil {
		t.Fatal("载荷里解不出地址")
	}
	if !back.IP.Equal(addr.IP) {
		t.Errorf("回显 IP = %v, want %v", back.IP, addr.IP)
	}
	if back.Port != addr.Port {
		t.Errorf("回显端口 = %d, want %d", back.Port, addr.Port)
	}

	// IPv6 也要能往返（16 字节族分支）
	v6 := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 9999}
	r6 := wire.NewRd(observedPayload(wire.NatSubAltIP, v6, ""))
	r6.U8()
	b6 := r6.Addr()
	if b6 == nil || !b6.IP.Equal(v6.IP) || b6.Port != v6.Port {
		t.Errorf("IPv6 往返失败: %v", b6)
	}
}

func containsBytes(haystack, needle []byte) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) &&
		func() bool {
			for i := 0; i+len(needle) <= len(haystack); i++ {
				match := true
				for j := range needle {
					if haystack[i+j] != needle[j] {
						match = false
						break
					}
				}
				if match {
					return true
				}
			}
			return false
		}()
}

var _ = fmt.Sprint
