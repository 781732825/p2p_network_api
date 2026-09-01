package tcpunch

import (
	"net"
	"testing"
	"time"
)

func TestDialEmptyCandidatesReturns(t *testing.T) {
	start := time.Now()
	conn, rep := Dial(nil, 5*time.Second, nil, nil)
	if conn != nil || rep == nil || rep.Success {
		t.Fatalf("empty dial result: conn=%v report=%+v", conn, rep)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("empty dial took too long: %s", time.Since(start))
	}
}

func TestDialCancellation(t *testing.T) {
	stop := make(chan struct{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(stop)
	}()
	remote := []*net.TCPAddr{{IP: net.IPv4(192, 0, 2, 1), Port: 9}}
	start := time.Now()
	conn, rep := Dial(remote, 5*time.Second, stop, nil)
	if conn != nil || rep == nil || rep.Outcome != "已取消" {
		t.Fatalf("cancel result: conn=%v outcome=%q", conn, rep.Outcome)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cancellation took too long: %s", time.Since(start))
	}
}

func TestListenPortConflictFailsInsteadOfRandomPort(t *testing.T) {
	block, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer block.Close()
	port := block.Addr().(*net.TCPAddr).Port
	conn, rep := Listen(port, 100*time.Millisecond, nil, nil)
	if conn != nil || rep == nil || rep.Success {
		t.Fatalf("conflicting listen result: conn=%v report=%+v", conn, rep)
	}
}
