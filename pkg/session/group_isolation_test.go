package session

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"p2p/pkg/endpoint"
)

// 设计边界：群组会话（Group != ""）是"免设备 KEY"连接，只用于 swarm 块共享。
// 它绝不能承载用户消息或文件——否则设备 KEY 这层身份鉴权就被绕过了。
//
// 本文件固定这道闸的**收发两端**行为：
//   - 发端：SendMessage / SendMessageWithAck / SendFile 直接报错
//   - 收端：即使对端（恶意/旧版本）强行发了 CtrlUser，本端也必须静默丢弃

func newGroupSessionPair(t *testing.T, group string) (a, b *Session) {
	t.Helper()
	c1, c2 := net.Pipe()
	ep1 := endpoint.NewStreamEndpoint(c1)
	ep2 := endpoint.NewStreamEndpoint(c2)
	hub := NewHSHub()
	ep1.SetHSHandler(hub.Dispatch)
	ep2.SetHSHandler(hub.Dispatch)
	params := func() Params {
		return Params{Group: group, DownloadDir: t.TempDir(), Logf: func(string, ...any) {}}
	}

	sessCh := make(chan *Session, 1)
	errCh := make(chan error, 1)
	go func() {
		id, ch := hub.Listen()
		defer hub.Unlisten(id)
		select {
		case ev := <-ch:
			s, err := Respond(hub, ep2, ev.Body, ev.Addr, "k", params())
			if err != nil {
				errCh <- err
				return
			}
			sessCh <- s
		case <-time.After(10 * time.Second):
			errCh <- errors.New("timeout waiting HS1")
		}
	}()

	sa, err := Initiate(hub, ep1, ep2.Remote(), "k", params())
	if err != nil {
		t.Fatalf("initiate: %v", err)
	}
	var sb *Session
	select {
	case sb = <-sessCh:
	case err := <-errCh:
		t.Fatalf("respond: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("responder session timeout")
	}
	t.Cleanup(func() { sa.Close(); sb.Close(); ep1.Close(); ep2.Close() })
	return sa, sb
}

// TestGroupSessionRejectsSendMessage 群组会话不得发送用户消息。
func TestGroupSessionRejectsSendMessage(t *testing.T) {
	a, _ := newGroupSessionPair(t, "grp-a")
	err := a.SendMessage([]byte("hi"))
	if err == nil {
		t.Fatal("群组会话 SendMessage 应被拒绝（免 KEY 会话不能当用户通道）")
	}
	if !errors.Is(err, errGroupSessionNotForUser) {
		t.Fatalf("错误应可识别，实际: %v", err)
	}
}

// TestGroupSessionRejectsSendMessageWithAck 同上（带确认版本）。
func TestGroupSessionRejectsSendMessageWithAck(t *testing.T) {
	a, _ := newGroupSessionPair(t, "grp-a")
	if err := a.SendMessageWithAck([]byte("hi"), time.Second); !errors.Is(err, errGroupSessionNotForUser) {
		t.Fatalf("群组会话 SendMessageWithAck 应被拒绝，实际: %v", err)
	}
}

// TestGroupSessionRejectsSendFile 群组会话不得传文件。
func TestGroupSessionRejectsSendFile(t *testing.T) {
	a, _ := newGroupSessionPair(t, "grp-a")
	dir := t.TempDir()
	f := filepath.Join(dir, "x.bin")
	if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SendFile(f); !errors.Is(err, errGroupSessionNotForUser) {
		t.Fatalf("群组会话 SendFile 应被拒绝，实际: %v", err)
	}
}

// TestUserSessionStillAllowsMessaging 设备 KEY 会话（Group == ""）不受影响：
// 这是修复必须保住的既有能力。
func TestUserSessionStillAllowsMessaging(t *testing.T) {
	a, b := newGroupSessionPair(t, "") // 空群组 = 设备 KEY 会话
	got := make(chan []byte, 1)
	b.OnMessage(func(m []byte) { got <- m })
	if err := a.SendMessage([]byte("hello")); err != nil {
		t.Fatalf("设备 KEY 会话必须能发消息: %v", err)
	}
	select {
	case m := <-got:
		if string(m) != "hello" {
			t.Fatalf("收到 %q", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("设备 KEY 会话消息未送达")
	}
}

// TestGroupSessionDropsInboundCtrlUser 收端防线：对端强行发 CtrlUser 时必须静默丢弃。
// 这条防的是"不守规矩的实现"——发送侧校验只能约束自己，收端校验才是边界。
func TestGroupSessionDropsInboundCtrlUser(t *testing.T) {
	a, b := newGroupSessionPair(t, "grp-b")

	delivered := make(chan []byte, 1)
	b.OnMessage(func(m []byte) { delivered <- m })

	// 绕过 a.SendMessage 的发送侧拦截，直接往控制通道写一帧 CtrlUser
	f := FrameCtrl{Type: CtrlUser, Payload: []byte("bypass")}
	if c := a.getConn(ChanControl); c != nil {
		c.WriteFlush(marshalCtrl(&f), nil)
	}

	select {
	case m := <-delivered:
		t.Fatalf("群组会话不应投递用户消息，实际收到 %q（收端闸失效，存在绕过设备 KEY 鉴权）", m)
	case <-time.After(500 * time.Millisecond):
		// 期望：静默丢弃
	}
}
