package session

import (
	"net"
	"testing"
	"time"

	"p2p/pkg/endpoint"
)

// TestSessionOverTCP 在 net.Pipe（内存 TCP 语义）上完成握手与消息往返，
// 验证 TCP 回退路径的会话逻辑与 UDP 完全一致。
func TestSessionOverTCP(t *testing.T) {
	c1, c2 := net.Pipe()
	ep1 := endpoint.NewStreamEndpoint(c1)
	ep2 := endpoint.NewStreamEndpoint(c2)
	defer ep1.Close()
	defer ep2.Close()

	hub := NewHSHub()
	ep1.SetHSHandler(hub.Dispatch)
	ep2.SetHSHandler(hub.Dispatch)

	const key = "testkey12"
	params := Params{DownloadDir: t.TempDir()}

	// 应答端：后台等 HS1
	sessCh := make(chan *Session, 1)
	go func() {
		// 等待 HS1 到达 ep2（通过 hub 监听）
		id, ch := hub.Listen()
		defer hub.Unlisten(id)
		t.Log("responder: waiting HS1")
		select {
		case ev := <-ch:
			t.Log("responder: got HS1")
			if ev.Type != 0x02 { // HS1
				return
			}
			s, err := Respond(hub, ep2, ev.Body, ev.Addr, key, params)
			if err != nil {
				t.Errorf("respond: %v", err)
				return
			}
			sessCh <- s
		case <-time.After(10 * time.Second):
			t.Error("timeout waiting HS1")
		}
	}()

	sessA, err := Initiate(hub, ep1, ep2.Remote(), key, params)
	if err != nil {
		t.Fatalf("initiate: %v", err)
	}
	var sessB *Session
	select {
	case sessB = <-sessCh:
	case <-time.After(10 * time.Second):
		t.Fatal("responder session timeout")
	}

	// 消息往返
	got := make(chan []byte, 1)
	sessB.OnMessage(func(m []byte) { got <- append([]byte(nil), m...) })
	if err := sessA.SendMessage([]byte("hello-tcp")); err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case m := <-got:
		if string(m) != "hello-tcp" {
			t.Fatalf("got %q", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("message timeout over TCP")
	}

	// 应用级确认
	if err := sessA.SendMessageWithAck([]byte("ack-me"), 5*time.Second); err != nil {
		t.Fatalf("with ack: %v", err)
	}

	st := sessA.Stats()
	if st.BytesSent == 0 || len(st.Channels) == 0 {
		t.Fatal("stats should record traffic")
	}
	// 必须显式关闭：会话持有 dispatchLoop/controlLoop/tickLoop/controlWriter
	// 四个协程与一个 ticker，不关就一直挂着（goleak 会报泄漏）。
	// 这段此前缺失——测试"通过"只是因为没人检查协程。
	sessA.Close()
	sessB.Close()
	t.Logf("TCP 会话消息/确认/统计全部通过: %s", st.String())
}
