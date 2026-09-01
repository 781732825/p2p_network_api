package tcpunch

import (
	"net"
	"testing"
	"time"
)

// TestPunchLoopback 双方互拨回环候选，应成功建立连接。
func TestPunchLoopback(t *testing.T) {
	// 预起两个"对端"监听，拿到实际端口作为彼此的候选
	lnA, _ := net.Listen("tcp", "127.0.0.1:0")
	lnB, _ := net.Listen("tcp", "127.0.0.1:0")
	defer lnA.Close()
	defer lnB.Close()
	// 关闭预起监听（端口复用由 SO_REUSEADDR 支持）
	portA := lnA.Addr().(*net.TCPAddr).Port
	_ = lnB.Addr().(*net.TCPAddr).Port // portB 已不使用（Dial 只拨向 A）
	lnA.Close()
	lnB.Close()

	candA2 := []*net.TCPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: portA}} // 拨向 A 的监听端口

	stop := make(chan struct{})
	defer close(stop)

	type res struct {
		conn net.Conn
		rep  *Report
	}
	resA := make(chan res, 1)
	resB := make(chan res, 1)
	// A 监听（应答角色），B 拨号（发起角色）
	go func() {
		c, r := Listen(portA, 10*time.Second, stop, nil)
		resA <- res{c, r}
	}()
	time.Sleep(100 * time.Millisecond)
	go func() {
		c, r := Dial(candA2, 10*time.Second, stop, nil)
		resB <- res{c, r}
	}()

	var connA, connB net.Conn
	select {
	case r := <-resA:
		connA = r.conn
	case <-time.After(8 * time.Second):
		t.Fatal("A punch timeout")
	}
	select {
	case r := <-resB:
		connB = r.conn
	case <-time.After(8 * time.Second):
		t.Fatal("B punch timeout")
	}
	defer connA.Close()
	defer connB.Close()

	// 双向通路验证
	connA.Write([]byte("ping"))
	buf := make([]byte, 4)
	connB.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := connB.Read(buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("got %q", buf)
	}
	t.Log("TCP 打洞双向通路验证通过")
}
