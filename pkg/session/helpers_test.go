package session

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"p2p/pkg/endpoint"
)

// newTestPair 在 net.Pipe 上建一对已完成握手的会话。
//
// 为什么不复用 stream_test.go 的写法：那段代码在测试体内联了握手流程，
// 只能用于单个测试。文件传输/心跳/续传这些用例都需要"一对活会话"，
// 抽成助手后每个用例只需关心自己验证的行为。
//
// 用 net.Pipe 而不是 UDP：session 层不关心底层语义，StreamEndpoint 会
// 自动把心跳降频、死链超时放宽（见 newSession 的 tcp 分支），对短测试
// 反而更稳定；TCP 保活由内核保证，不会因 CI 抖动误判为死链。
func newTestPair(t *testing.T, params Params) (*Session, *Session) {
	t.Helper()

	c1, c2 := net.Pipe()
	ep1 := endpoint.NewStreamEndpoint(c1)
	ep2 := endpoint.NewStreamEndpoint(c2)
	t.Cleanup(func() {
		ep1.Close()
		ep2.Close()
	})

	hub := NewHSHub()
	ep1.SetHSHandler(hub.Dispatch)
	ep2.SetHSHandler(hub.Dispatch)

	const key = "testkey12"

	type respondRes struct {
		s   *Session
		err error
	}
	resCh := make(chan respondRes, 1)
	go func() {
		id, ch := hub.Listen()
		defer hub.Unlisten(id)
		select {
		case ev := <-ch:
			if ev.Type != 0x02 { // TypeHS1
				resCh <- respondRes{err: errNotHS1}
				return
			}
			s, err := Respond(hub, ep2, ev.Body, ev.Addr, key, params)
			resCh <- respondRes{s: s, err: err}
		case <-time.After(HandshakeTimeout):
			resCh <- respondRes{err: errHandshakeTimeout}
		}
	}()

	sessA, err := Initiate(hub, ep1, ep2.Remote(), key, params)
	if err != nil {
		t.Fatalf("initiate: %v", err)
	}
	var sessB *Session
	select {
	case r := <-resCh:
		if r.err != nil {
			t.Fatalf("respond: %v", r.err)
		}
		sessB = r.s
	case <-time.After(HandshakeTimeout):
		t.Fatal("responder timeout")
	}
	t.Cleanup(func() {
		sessA.Close()
		sessB.Close()
		if sessA.mode != "tcp" {
			t.Fatalf("test pair expected tcp transport, got %q", sessA.mode)
		}
	})
	return sessA, sessB
}

type testErr string

func (e testErr) Error() string { return string(e) }

const (
	errNotHS1           = testErr("expected HS1")
	errHandshakeTimeout = testErr("handshake timeout")
)

// waitFileDone 等待接收方 OnFileDone 回调，超时即失败。
func waitFileDone(t *testing.T, ch <-chan FileResult, d time.Duration) FileResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(d):
		t.Fatalf("file done timeout after %v", d)
		return FileResult{}
	}
}

// mustWriteFile 写一个内容已知的临时文件，返回路径与内容。
func mustWriteFile(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return p
}

// chunkedPayload 生成指定大小的非平凡内容（避免全零让哈希碰撞测试失去意义）。
func chunkedPayload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + 7)
	}
	return b
}

// defaultTestParams 文件测试的常用参数。
func defaultTestParams(t *testing.T) Params {
	return Params{DownloadDir: t.TempDir()}
}

// requireChannelCap 确认通道上限常量符合测试预期（避免常量改动后测试静默失效）。
func requireChannelCap(t *testing.T, s *Session, want int) {
	t.Helper()
	if got := maxConnsPerSession(); got != want {
		t.Fatalf("maxConnsPerSession = %d, want %d", got, want)
	}
}

// waitTransferStarted 等到接收端真的收到第一个数据块。
//
// 为什么需要：sendFileSession 的顺序是
//
//	哈希 → 发 header → 等接收方 RESUME_AT → 才把 fileSend 注册进 sendFiles
//
// 如果在这之前关闭会话，走的是 prepFail 路径，根本没有记录可留——
// UnfinishedFiles() 为空是**正确行为**，但测试会把它当成"续传失效"。
// 等第一个分块到达，说明协商已完成、sf 已登记，此时关闭才有可比对的语义。
func waitTransferStarted(t *testing.T, recv *Session) {
	t.Helper()
	started := make(chan struct{}, 1)
	recv.OnFileProgress(func(FileProgress) {
		select {
		case started <- struct{}{}:
		default:
		}
	})
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("接收端在 20s 内没有收到任何数据块")
	}
}
