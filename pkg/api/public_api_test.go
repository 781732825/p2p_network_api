package api

import (
	"strings"
	"testing"
	"time"

	"p2p/pkg/natdisco"
	"p2p/pkg/tcpunch"
)

// PunchError.Error 是用户看到打洞失败时唯一的解释。
//
// 它必须包含 UDP 报告，有 TCP 报告时还要一并附上——
// 否则用户只知道"失败了"，不知道是 NAT 类型问题还是端口被封。
func TestPunchErrorIncludesReports(t *testing.T) {
	r := &natdisco.Report{}
	e := &PunchError{Report: r}
	s := e.Error()
	if !strings.Contains(s, "打洞失败") {
		t.Errorf("应说明失败: %q", s)
	}
	if !strings.Contains(s, "UDP") {
		t.Errorf("应含 UDP 诊断: %q", s)
	}
	// 标题本身写了"UDP 与 TCP 均未成功"（说明最终结论），
	// 这里要验证的是**没有附 TCP 详细报告**（那部分以 "TCP打洞" 开头）。
	if strings.Contains(s, "TCP打洞") {
		t.Errorf("无 TCP 报告时不应附 TCP 详情: %q", s)
	}

	// 加 TCP 报告
	e.TCPReport = &tcpunch.Report{
		Start: time.Now(), End: time.Now(), Success: false, Outcome: "no pair",
	}
	s2 := e.Error()
	if !strings.Contains(s2, "TCP打洞") {
		t.Errorf("有 TCP 报告时应附上详情: %q", s2)
	}
	if !strings.Contains(s2, "no pair") {
		t.Errorf("应含 TCP 失败原因: %q", s2)
	}
}

// SetDefaultAPISecret / getDefaultAPISecret 往返，空串表示未设置。
func TestDefaultAPISecretRoundTrip(t *testing.T) {
	prev := getDefaultAPISecret()
	t.Cleanup(func() { SetDefaultAPISecret(prev) })

	SetDefaultAPISecret("s3cret")
	if got := getDefaultAPISecret(); got != "s3cret" {
		t.Errorf("读回 %q want s3cret", got)
	}
	SetDefaultAPISecret("")
	if got := getDefaultAPISecret(); got != "" {
		t.Errorf("清空后应为空串，实际 %q", got)
	}
}

// SessionCount 与 Sessions 必须自洽：一个是原子计数，一个是枚举，
// 两者不一致说明会话注册/注销路径有泄漏。
func TestSessionCountMatchesSessions(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "cnt-a")
	defer a.Close()
	b := newNode(t, srv, "cnt-b")
	defer b.Close()

	if got := a.SessionCount(); got != 0 {
		t.Fatalf("初始应为 0，实际 %d", got)
	}
	if _, _, err := b.Connect(a.ID(), a.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "session count 1", func() bool {
		return a.SessionCount() == 1 && b.SessionCount() == 1
	})
	if got, want := a.SessionCount(), len(a.Sessions()); got != want {
		t.Errorf("SessionCount=%d 与 Sessions()=%d 不一致（有泄漏）", got, want)
	}
}

// DisconnectPeer 必须关闭该对端的全部会话，且不影响其他对端。
func TestDisconnectPeerClosesOnlyTarget(t *testing.T) {
	srv := startServer(t)
	hub := newNode(t, srv, "dp-hub")
	defer hub.Close()
	x := newNode(t, srv, "dp-x")
	defer x.Close()
	y := newNode(t, srv, "dp-y")
	defer y.Close()

	// 建立 hub<->x 与 hub<->y 两条会话
	if _, _, err := x.Connect(hub.ID(), hub.Key()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := y.Connect(hub.ID(), hub.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 8*time.Second, "两条会话建立", func() bool {
		return hub.SessionCount() == 2
	})

	// 只断开 x
	n := hub.DisconnectPeer(x.ID())
	if n != 1 {
		t.Errorf("应关闭 1 条会话，实际 %d", n)
	}
	waitFor(t, 5*time.Second, "只剩 y 的会话", func() bool {
		if hub.SessionCount() != 1 {
			return false
		}
		// 剩下的必须是 y
		for _, s := range hub.Sessions() {
			if s.PeerID != y.ID() {
				return false
			}
		}
		return true
	})

	// 断开不存在的对端必须返回 0 而不是 panic
	if n := hub.DisconnectPeer(999999); n != 0 {
		t.Errorf("不存在的对端应返回 0，实际 %d", n)
	}
}

// SessionCount 的原子计数必须随关闭递减（否则长期运行会单调增长）。
func TestSessionCountDecrementsOnClose(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "dec-a")
	defer a.Close()
	b := newNode(t, srv, "dec-b")
	defer b.Close()

	if _, _, err := b.Connect(a.ID(), a.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "会话建立", func() bool { return a.SessionCount() == 1 })

	// 注意：b.Connect 是主动方，会话在两端各注册一份；a 作为应答方
	// 也持有该会话。断开必须两端都归零。
	a.DisconnectPeer(b.ID())
	waitFor(t, 8*time.Second, "两端计数归零", func() bool {
		return a.SessionCount() == 0 && b.SessionCount() == 0
	})
}

// PeerOf 必须返回对端设备 ID，且对群组会话/未知会话安全返回 0。
//
// 这是集成方在 UI 里展示"这条会话对端是谁"、以及让用户选择断开目标的
// 唯一依据。返回随机会话 ID 会让所有后续操作落空。
func TestPeerOfReturnsDeviceID(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "po-a")
	defer a.Close()
	b := newNode(t, srv, "po-b")
	defer b.Close()

	if _, _, err := b.Connect(a.ID(), a.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "会话建立", func() bool {
		return len(a.Sessions()) == 1 && len(b.Sessions()) == 1
	})

	// b 侧看到自己是发起方，对端是 a
	if got := b.Sessions()[0].PeerID; got != a.ID() {
		t.Errorf("b 侧 PeerID=%d want a.ID()=%d", got, a.ID())
	}
	// a 侧看到对端是 b（这条正是此前 sendPunchReq 载荷错位导致失败的地方）
	if got := a.Sessions()[0].PeerID; got != b.ID() {
		t.Errorf("a 侧 PeerID=%d want b.ID()=%d（入站方向对端 ID 错位）", got, b.ID())
	}

	// nil 与未知会话必须安全返回 0
	if got := a.PeerOf(nil); got != 0 {
		t.Errorf("nil 会话应返回 0，实际 %d", got)
	}
}

// Sessions() 返回的 PeerID 必须可用：拿它去 DisconnectPeer 必须生效。
//
// 这条把"返回值语义正确"与"下游能用"连起来——此前 PeerID 是随机数，
// 整条链路静默失效。
func TestSessionsPeerIDUsableForDisconnect(t *testing.T) {
	srv := startServer(t)
	hub := newNode(t, srv, "sp-hub")
	defer hub.Close()
	x := newNode(t, srv, "sp-x")
	defer x.Close()

	if _, _, err := x.Connect(hub.ID(), hub.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "会话建立", func() bool { return len(hub.Sessions()) == 1 })

	peerID := hub.Sessions()[0].PeerID
	if n := hub.DisconnectPeer(peerID); n != 1 {
		t.Fatalf("用 Sessions() 给出的 PeerID 断开应成功，实际断开 %d 条", n)
	}
	waitFor(t, 5*time.Second, "会话已清理", func() bool { return len(hub.Sessions()) == 0 })
}
