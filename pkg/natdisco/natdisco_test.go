package natdisco

import (
	"net"
	"sync"
	"testing"
	"time"

	"p2p/pkg/secure"
)

type fakePunchEndpoint struct {
	mu       sync.Mutex
	handler  func([]byte, []byte, net.Addr)
	writes   int
	lastAddr net.Addr
}

func (e *fakePunchEndpoint) WriteTo(_ []byte, addr net.Addr) error {
	e.mu.Lock()
	e.writes++
	e.lastAddr = addr
	e.mu.Unlock()
	return nil
}
func (e *fakePunchEndpoint) AddPunchHandler(fn func([]byte, []byte, net.Addr)) int {
	e.mu.Lock()
	e.handler = fn
	e.mu.Unlock()
	return 1
}
func (e *fakePunchEndpoint) RemovePunchHandler(int) {}
func (e *fakePunchEndpoint) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000}
}

func (e *fakePunchEndpoint) deliver(key []byte, addr net.Addr) {
	nonce := secure.RandomBytes(secure.PunchNonce)
	tag := secure.PunchTag(key, nonce)
	e.mu.Lock()
	h := e.handler
	e.mu.Unlock()
	if h != nil {
		h(nonce, tag, addr)
	}
}

func TestPuncherEmptyRemoteFailsImmediately(t *testing.T) {
	ep := &fakePunchEndpoint{}
	p := Start(ep, secure.PunchKey("key"), nil, 0, 0, time.Second)
	start := time.Now()
	addr, rep := p.Wait()
	if addr != nil || rep.Success || rep.Verified {
		t.Fatalf("empty remote result = addr %v success %v verified %v", addr, rep.Success, rep.Verified)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("empty remote waited too long: %s", time.Since(start))
	}
}

func TestPuncherAuthenticatedReplyAndMigration(t *testing.T) {
	ep := &fakePunchEndpoint{}
	key := secure.PunchKey("key")
	candidate := net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
	p := Start(ep, key, []net.UDPAddr{candidate}, 0, 0, time.Second)
	mapped := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 2), Port: 4321}
	ep.deliver(key, mapped)
	addr, rep := p.Wait()
	p.Stop()
	if addr == nil || addr.String() != mapped.String() {
		t.Fatalf("confirmed address = %v, want %v", addr, mapped)
	}
	if !rep.Success || !rep.Verified || rep.Recv == 0 {
		t.Fatalf("bad report: success=%v verified=%v recv=%d", rep.Success, rep.Verified, rep.Recv)
	}
	ep.mu.Lock()
	writes := ep.writes
	ep.mu.Unlock()
	if writes == 0 {
		t.Fatal("authenticated punch did not send a reply")
	}
}

func TestPuncherRejectsInvalidTag(t *testing.T) {
	ep := &fakePunchEndpoint{}
	key := secure.PunchKey("key")
	p := Start(ep, key, []net.UDPAddr{{IP: net.IPv4(192, 0, 2, 1), Port: 1234}}, 0, 0, 80*time.Millisecond)
	ep.mu.Lock()
	h := ep.handler
	ep.mu.Unlock()
	h([]byte("12345678"), []byte("bad-tag"), &net.UDPAddr{IP: net.IPv4(198, 51, 100, 2), Port: 4321})
	_, rep := p.Wait()
	p.Stop()
	if rep.Verified || rep.Success || rep.Recv != 0 {
		t.Fatalf("invalid tag accepted: success=%v verified=%v recv=%d", rep.Success, rep.Verified, rep.Recv)
	}
}
