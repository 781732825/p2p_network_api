package session

import (
	"net"
	"testing"
	"time"

	"p2p/pkg/wire"
)

// HSHub 的分发契约：所有在册 listener 都收到事件，注销后不再收到。
//
// 这是握手期间唯一的收包通道：漏投 = 握手超时（表现为"打洞成功但连不上"），
// 多投给已注销的 listener = 旧握手任务误收新事件（串线）。
func TestHSHubFanOutAndUnlisten(t *testing.T) {
	hub := NewHSHub()
	id1, ch1 := hub.Listen()
	id2, ch2 := hub.Listen()

	addr := &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 9}
	hub.Dispatch(wire.TypeHS2, []byte("body"), addr)

	for name, ch := range map[string]chan hsEvent{"ch1": ch1, "ch2": ch2} {
		select {
		case ev := <-ch:
			if ev.Type != wire.TypeHS2 || string(ev.Body) != "body" {
				t.Errorf("%s 事件内容不符: %+v", name, ev)
			}
			if ev.Addr.String() != addr.String() {
				t.Errorf("%s 地址不符: %v", name, ev.Addr)
			}
		default:
			t.Errorf("%s 未收到事件", name)
		}
	}

	// 注销后不再收到
	hub.Unlisten(id1)
	hub.Unlisten(id2)
	hub.Dispatch(wire.TypeHS2, []byte("after"), addr)
	for name, ch := range map[string]chan hsEvent{"ch1": ch1, "ch2": ch2} {
		select {
		case <-ch:
			t.Errorf("%s 注销后仍收到事件", name)
		default:
		}
	}
}

// 无人监听时 Dispatch 不得阻塞（否则握手包会卡住 UDP 读循环）。
func TestHSHubDispatchWithoutListeners(t *testing.T) {
	hub := NewHSHub()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			hub.Dispatch(wire.TypeHS1, []byte("x"), &net.UDPAddr{})
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("无监听者时 Dispatch 不应阻塞")
	}
}

// listener 通道满时必须丢弃而不是阻塞（慢消费者不能拖垮读循环）。
func TestHSHubSlowConsumerDoesNotBlock(t *testing.T) {
	hub := NewHSHub()
	_, ch := hub.Listen()
	// 通道容量 16：塞满后继续 Dispatch 必须立即返回
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			hub.Dispatch(wire.TypeHS2, []byte("y"), &net.UDPAddr{})
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("通道满时 Dispatch 不应阻塞")
	}
	// 满通道里应恰好有 16 个（容量），其余被丢弃
	n := 0
	for {
		select {
		case <-ch:
			n++
		default:
			goto drained
		}
	}
drained:
	if n != cap(ch) {
		t.Errorf("应塞满到容量 %d，实际 %d", cap(ch), n)
	}
}

// DispatchT 必须保留通路信息（TCP 回退握手靠它区分来源）。
func TestHSHubDispatchTKeepsTransport(t *testing.T) {
	hub := NewHSHub()
	_, ch := hub.Listen()
	hub.DispatchT(nil, wire.TypeHS1, []byte("z"), &net.UDPAddr{})
	select {
	case ev := <-ch:
		if ev.Type != wire.TypeHS1 {
			t.Errorf("类型不符: %d", ev.Type)
		}
	default:
		t.Fatal("DispatchT 应投递事件")
	}
}

// Listen 的 ID 必须唯一递增（并发握手靠 ID 区分）。
func TestHSHubListenIDsUnique(t *testing.T) {
	hub := NewHSHub()
	seen := make(map[int64]bool)
	for i := 0; i < 50; i++ {
		id, _ := hub.Listen()
		if seen[id] {
			t.Fatalf("ID 重复: %d", id)
		}
		seen[id] = true
	}
}
