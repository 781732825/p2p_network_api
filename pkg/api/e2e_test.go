package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"p2p/pkg/server"
	"p2p/pkg/session"
	"p2p/pkg/wire"
)

var testPortCounter int32
var testTrackerURLs sync.Map // server UDP address -> unique tracker URL

// nextNodePort 为测试节点分配确定性本地 UDP 端口（30000+seq*2，低于 Linux
// 临时端口范围 32768-60999）。CI 上 go test 并行跑多个包进程，节点若用系统
// 随机临时端口，其 TCP 回退监听（与 UDP 同号的打洞约定）会与其他包测试的
// 随机端口撞号 → EADDRINUSE（TestE2ETCPFallback 曾因此在 CI 失败）。
func nextNodePort() int {
	return int(30000 + atomic.AddInt32(&testPortCounter, 1)*2)
}

// startServer 启动唯一端口的信令服务器，返回 "127.0.0.1:port"。
func startServer(t *testing.T) string {
	t.Helper()
	seq := atomic.AddInt32(&testPortCounter, 1)
	udpPort := int(21000 + seq*4)
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgData, _ := json.Marshal(map[string]any{"port": udpPort, "web_port": webPort, "web_enabled": false, "enforce_group_exist": false})
	if err := os.WriteFile(cfgPath, cfgData, 0o644); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int, 1)
	inst := make(chan *server.Server, 1)
	go func() {
		_ = server.Run(server.Config{
			Instance:    func(s *server.Server) { inst <- s },
			Port:        udpPort,
			WebDisabled: true,
			ConfigPath:  cfgPath,
			Logf:        func(string, ...any) {},
			Ready:       func(p int) { ready <- p },
		})
	}()
	select {
	case p := <-ready:
		srv := fmt.Sprintf("127.0.0.1:%d", p)
		testTrackerURLs.Store(srv, fmt.Sprintf("http://127.0.0.1:%d", webPort))
		// 必须关闭服务器：群组数据库句柄不释放时 Windows 上 TempDir 清理失败
		t.Cleanup(func() {
			select {
			case s := <-inst:
				s.Close()
			case <-time.After(time.Second):
			}
		})
		return srv
	case <-time.After(5 * time.Second):
		t.Fatal("server start timeout")
	}
	return ""
}

func newNode(t *testing.T, srv, name string) *Node {
	t.Helper()
	dir := t.TempDir()
	logf := func(f string, a ...any) { t.Logf("[%-6s] "+f, append([]any{name}, a...)...) }
	cfg := Config{
		Server:      srv,
		Name:        name,
		DownloadDir: filepath.Join(dir, "dl"),
		LocalPort:   nextNodePort(),
		// 所有 HTTP 源都是 httptest（监听 127.0.0.1），必须显式放行私有地址，
		// 否则 SSRF 策略会把测试用的兜底源全部拦下。
		AllowPrivateHTTPFallback: true,
		Logf:                     logf,
	}
	if tracker, ok := testTrackerURLs.Load(srv); ok {
		cfg.TrackerURL = tracker.(string)
	}
	n, err := StartNode(cfg)
	if err != nil {
		t.Fatalf("start node %s: %v", name, err)
	}
	return n
}

func newNodeCfg(t *testing.T, srv, name string, mutate func(*Config)) *Node {
	t.Helper()
	n := newNode(t, srv, name)
	mutate(&n.cfg)
	return n
}

func natTypeName(t uint8) string { return wire.NATName(t) }

func waitFor(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timeout waiting: %s", what)
}

func randFile(t *testing.T, dir string, size int) string {
	t.Helper()
	data := make([]byte, size)
	rand.Read(data)
	p := filepath.Join(dir, fmt.Sprintf("testfile-%d.bin", time.Now().UnixNano()))
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	t.Logf("测试文件: %s (%d字节, sha=%s...)", p, size, hex.EncodeToString(sum[:])[:12])
	return p
}

func fileSHA(p string) (string, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// waitSession 等待 OnSession 触发。
func waitSession(t *testing.T, ch <-chan *session.Session, timeout time.Duration) *session.Session {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(timeout):
		t.Fatal("timeout waiting incoming session")
	}
	return nil
}

// TestE2EConnectAndMessages 全流程：注册→NAT检测→打洞→双向消息→应用级确认→关闭传播。
func TestE2EConnectAndMessages(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "alice")
	defer a.Close()
	b := newNode(t, srv, "bob")
	defer b.Close()

	if a.ID() == 0 || b.ID() == 0 || a.Key() == "" || b.Key() == "" {
		t.Fatalf("bad identity: a=%d/%q b=%d/%q", a.ID(), a.Key(), b.ID(), b.Key())
	}
	t.Logf("alice ID=%d NAT=%s", a.ID(), natTypeName(a.NATType()))
	t.Logf("bob   ID=%d NAT=%s", b.ID(), natTypeName(b.NATType()))

	sessChA := make(chan *session.Session, 4)
	a.OnSession(func(s *session.Session) {
		sessChA <- s
		s.OnMessage(func(msg []byte) {
			if string(msg) == "ping" {
				s.SendMessage([]byte("pong"))
			}
		})
	})

	sB, report, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		if report != nil {
			t.Log(report.String())
		}
		t.Fatalf("connect: %v", err)
	}
	if report == nil || !report.Success {
		t.Fatalf("report should record success")
	}

	sA := waitSession(t, sessChA, 10*time.Second)
	t.Logf("会话建立: A<-%s->B (sessID=%d)", sA.Remote(), sB.ID())

	// 应用级确认（A 收到消息后自动回执，覆盖 双向消息 + 确认机制）
	err = sB.SendMessageWithAck([]byte("need-ack"), 5*time.Second)
	if err != nil {
		t.Fatalf("SendMessageWithAck: %v", err)
	}

	// A -> B 方向
	msgCh := make(chan []byte, 4)
	sB.OnMessage(func(m []byte) { msgCh <- m })
	if err := sA.SendMessage([]byte("hello bob")); err != nil {
		t.Fatalf("A send: %v", err)
	}
	select {
	case m := <-msgCh:
		if string(m) != "hello bob" {
			t.Fatalf("unexpected msg %q", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting A->B message")
	}

	// 关闭传播
	sB.Close()
	select {
	case <-sA.Done():
	case <-time.After(20*time.Second + 3*time.Second):
		t.Fatal("session close not propagated to peer in time")
	}
}

// TestE2EFileTransfer 4MB 文件传输 + SHA-256 校验 + 进度回调。
func TestE2EFileTransfer(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "alice2")
	defer a.Close()
	b := newNode(t, srv, "bob2")
	defer b.Close()

	sessCh := make(chan *session.Session, 4)
	a.OnSession(func(s *session.Session) { sessCh <- s })

	src := randFile(t, t.TempDir(), 4<<20)
	wantSum, _ := fileSHA(src)

	sB, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sA := waitSession(t, sessCh, 10*time.Second)

	// 事件用非阻塞收集：会话关闭后的迟到回调不会阻塞/panic
	resCh := make(chan string, 16)
	collect := func(tag string) func(session.FileResult) {
		return func(r session.FileResult) {
			select {
			case resCh <- fmt.Sprintf("%s:%v:%s", tag, r.OK, r.Err):
			default:
			}
		}
	}
	sB.OnFileDone(collect("send"))
	sA.OnFileDone(collect("recv"))

	if _, err := sB.SendFile(src); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	var sendOK, recvOK bool
	waitFor(t, 60*time.Second, "file done on both sides", func() bool {
		for {
			select {
			case ev := <-resCh:
				t.Logf("[file] %s", ev)
				if strings.HasPrefix(ev, "send:true") {
					sendOK = true
				}
				if strings.HasPrefix(ev, "recv:true") {
					recvOK = true
				}
			default:
				return sendOK && recvOK
			}
		}
	})
	if !sendOK || !recvOK {
		t.Fatalf("transfer not ok: send=%v recv=%v", sendOK, recvOK)
	}
	gotPath := filepath.Join(a.cfg.DownloadDir, filepath.Base(src))
	gotSum, err := fileSHA(gotPath)
	if err != nil {
		t.Fatalf("received file missing: %v", err)
	}
	if gotSum != wantSum {
		t.Fatalf("sha mismatch: want %s got %s", wantSum[:12], gotSum[:12])
	}
}

// TestE2EResume 传输中断 → 重连 → 断点续传完成。
func TestE2EResume(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "alice3")
	defer a.Close()
	b := newNode(t, srv, "bob3")
	defer b.Close()

	sessCh := make(chan *session.Session, 4)
	a.OnSession(func(s *session.Session) { sessCh <- s })

	src := randFile(t, t.TempDir(), 6<<20)
	wantSum, _ := fileSHA(src)
	base := filepath.Base(src)

	sB, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sA := waitSession(t, sessCh, 10*time.Second)

	// 中途关闭会话
	var progOnce sync.Once
	progCh := make(chan int64, 1)
	sA.OnFileProgress(func(p session.FileProgress) {
		progOnce.Do(func() { progCh <- p.Done })
	})
	if _, err := sB.SendFile(src); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	var receivedBefore int64
	select {
	case n := <-progCh:
		receivedBefore = n
		t.Logf("已接收 %d 字节后中断", n)
	case <-time.After(15 * time.Second):
		t.Fatal("no progress before interruption")
	}
	sB.Close() // 模拟断网
	time.Sleep(300 * time.Millisecond)

	partial := filepath.Join(a.cfg.DownloadDir, base+".p2ppart")
	fi, err := os.Stat(partial)
	if err != nil {
		t.Fatalf("partial file missing: %v", err)
	}
	if fi.Size() == 0 {
		t.Fatal("partial file empty, resume test invalid")
	}

	// 重连并重发 → 应从断点继续
	sB2, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	sA2 := waitSession(t, sessCh, 10*time.Second)
	resCh2 := make(chan string, 16)
	sA2.OnFileProgress(func(p2 session.FileProgress) {
		t.Logf("[recv2] progress %d/%d", p2.Done, p2.Total)
	})
	sA2.OnFileDone(func(r session.FileResult) {
		t.Logf("[recv2] done %v %s", r.OK, r.Err)
		select {
		case resCh2 <- fmt.Sprintf("recv:%v:%s", r.OK, r.Err):
		default:
		}
	})
	sB2.OnFileDone(func(r session.FileResult) {
		t.Logf("[send2] done %v %s", r.OK, r.Err)
	})
	if _, err := sB2.SendFile(src); err != nil {
		t.Fatalf("resend: %v", err)
	}
	var resumed bool
	waitFor(t, 20*time.Second, "resumed file done", func() bool {
		select {
		case ev := <-resCh2:
			t.Logf("[file] %s", ev)
			if strings.HasPrefix(ev, "recv:true") {
				resumed = true
			}
		default:
		}
		return resumed
	})
	if fi, err := os.Stat(partial); err == nil {
		t.Logf("[debug] partial on disk after failure: %d bytes", fi.Size())
	}
	if !resumed {
		t.Fatal("resumed transfer failed")
	}
	gotSum, err := fileSHA(filepath.Join(a.cfg.DownloadDir, base))
	if err != nil {
		t.Fatal(err)
	}
	if gotSum != wantSum {
		t.Fatal("sha mismatch after resume")
	}
	t.Logf("断点续传成功: 中断于 %d 字节，最终校验通过", receivedBefore)
}

// TestE2ENegative 错误 KEY / 未注册 ID / 打洞失败报告。
func TestE2ENegative(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "alice4")
	defer a.Close()
	b := newNode(t, srv, "bob4")
	defer b.Close()
	b.cfg.PunchTimeout = 2 * time.Second // 缩短打洞等待

	// 错误 KEY：服务器验证失败
	_, _, err := b.Connect(a.ID(), "wrong-key-!!")
	if err == nil || !strings.Contains(err.Error(), "key verification failed") {
		t.Fatalf("expect key verification failure, got %v", err)
	}

	// 未注册 ID
	_, _, err = b.Connect(999999999, a.Key())
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expect target not found, got %v", err)
	}

	// 已注册但无法打洞（节点离线但未超时标记）：应有详细失败报告
	dead := newNode(t, srv, "ghost")
	deadID, deadKey := dead.ID(), dead.Key()
	dead.Close()
	time.Sleep(200 * time.Millisecond)

	sess, report, err := b.Connect(deadID, deadKey)
	if err == nil {
		sess.Close()
		t.Fatal("expect punch failure against dead node")
	}
	pe, ok := err.(*PunchError)
	if !ok {
		t.Fatalf("expect *PunchError, got %T: %v", err, err)
	}
	if report == nil || pe.Report.Sent == 0 {
		t.Fatalf("report should record sent probes")
	}
	t.Logf("打洞失败报告样例:\n%s", pe.Report.String())
}

// TestE2EAutoReconnect 传输中断（对端关闭）→ 自动重连 → 未完成文件自动续传。
func TestE2EAutoReconnect(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "alice5")
	defer a.Close()
	b := newNodeCfg(t, srv, "bob5", func(c *Config) {
		c.AutoReconnect = true
		c.ReconnectAttempts = 5
		c.ReconnectBackoff = 300 * time.Millisecond
	})
	defer b.Close()

	type doneEv struct {
		ok   bool
		name string
	}
	sessCh := make(chan *session.Session, 8)
	recvDone := make(chan doneEv, 8)
	a.OnSession(func(s *session.Session) {
		s.OnFileDone(func(r session.FileResult) {
			select {
			case recvDone <- doneEv{r.OK, r.Name}:
			default:
			}
		})
		sessCh <- s
	})

	src := randFile(t, t.TempDir(), 3<<20)
	wantSum, _ := fileSHA(src)
	base := filepath.Base(src)

	sB, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sA := waitSession(t, sessCh, 10*time.Second)

	// 收到一点数据后，由接收方( alice )关闭会话 → bob 应自动重连
	progCh := make(chan int64, 1)
	var once sync.Once
	sA.OnFileProgress(func(p session.FileProgress) {
		once.Do(func() { progCh <- p.Done })
	})
	if _, err := sB.SendFile(src); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	select {
	case n := <-progCh:
		t.Logf("传输 %d 字节后中断", n)
	case <-time.After(10 * time.Second):
		t.Fatal("no progress")
	}
	sA.Close()

	// 等待 bob 自动重连产生的新会话（alice 侧 OnSession 第 2 次触发）
	var sessA2 *session.Session
	waitFor(t, 30*time.Second, "auto reconnected session", func() bool {
		select {
		case s := <-sessCh:
			sessA2 = s
			return true
		default:
			return false
		}
	})
	_ = sessA2

	// 等待文件经自动续传完成
	waitFor(t, 60*time.Second, "resumed file done after auto-reconnect", func() bool {
		select {
		case ev := <-recvDone:
			t.Logf("[file] ok=%v name=%s", ev.ok, ev.name)
			return ev.ok
		default:
			return false
		}
	})
	gotSum, err := fileSHA(filepath.Join(a.cfg.DownloadDir, base))
	if err != nil {
		t.Fatal(err)
	}
	if gotSum != wantSum {
		t.Fatal("sha mismatch after auto-reconnect resume")
	}
	t.Log("断线自动重连 + 自动续传验证通过")
}

// TestE2EFileNameCollision 同名文件二次接收自动改名，不覆盖已有文件。
func TestE2EFileNameCollision(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "alice6")
	defer a.Close()
	b := newNode(t, srv, "bob6")
	defer b.Close()

	sessCh := make(chan *session.Session, 8)
	a.OnSession(func(s *session.Session) { sessCh <- s })

	src := randFile(t, t.TempDir(), 256<<10)
	wantSum, _ := fileSHA(src)
	base := filepath.Base(src)

	sB, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sA := waitSession(t, sessCh, 10*time.Second)

	doneCh := make(chan bool, 16)
	sA.OnFileDone(func(r session.FileResult) {
		select {
		case doneCh <- r.OK:
		default:
		}
	})
	waitRecv := func() {
		waitFor(t, 30*time.Second, "file done", func() bool {
			select {
			case ok := <-doneCh:
				return ok
			default:
				return false
			}
		})
	}

	// 第一次传输
	if _, err := sB.SendFile(src); err != nil {
		t.Fatal(err)
	}
	waitRecv()
	first := filepath.Join(a.cfg.DownloadDir, base)
	if _, err := os.Stat(first); err != nil {
		t.Fatalf("first file missing: %v", err)
	}

	// 再传两次 same.bin → 第二份应自动改名 "same (1).bin"
	fixed := filepath.Join(t.TempDir(), "same.bin")
	if err := os.WriteFile(fixed, mustRead(src), 0o644); err != nil {
		t.Fatal(err)
	}
	base2 := "same.bin"
	if _, err := sB.SendFile(fixed); err != nil {
		t.Fatal(err)
	}
	waitRecv()
	if _, err := sB.SendFile(fixed); err != nil {
		t.Fatal(err)
	}
	waitRecv()
	c1 := filepath.Join(a.cfg.DownloadDir, base2)
	c2 := filepath.Join(a.cfg.DownloadDir, "same (1).bin")
	if _, err := os.Stat(c1); err != nil {
		t.Fatalf("first same.bin missing: %v", err)
	}
	s2, err := os.Stat(c2)
	if err != nil {
		t.Fatalf("renamed copy missing: %v", err)
	}
	if s2.Size() != 256<<10 {
		t.Fatal("renamed copy wrong size")
	}
	_ = wantSum
	t.Log("重名自动改名验证通过")
}

func mustRead(p string) []byte {
	data, _ := os.ReadFile(p)
	return data
}

// TestE2ETCPFallback 强制跳过 UDP 打洞 → 全程走 TCP 回退 → 消息/文件完整。
func TestE2ETCPFallback(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "alice-t")
	defer a.Close()
	b := newNodeCfg(t, srv, "bob-t", func(c *Config) {
		c.DisableUDPPunch = true // 强制走 TCP 回退路径
	})
	defer b.Close()

	sessCh := make(chan *session.Session, 4)
	a.OnSession(func(s *session.Session) { sessCh <- s })

	src := randFile(t, t.TempDir(), 1<<20)
	wantSum, _ := fileSHA(src)
	base := filepath.Base(src)

	sB, report, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// 报告应注明走了 TCP 回退
	if report == nil || !strings.Contains(report.Outcome, "TCP") {
		t.Fatalf("report should mention TCP fallback: %q", report.Outcome)
	}
	if sB.Transport() != "tcp" {
		t.Fatalf("expected tcp transport, got %q", sB.Transport())
	}
	sA := waitSession(t, sessCh, 10*time.Second)
	if sA.Transport() != "tcp" {
		t.Fatalf("responder transport = %q, want tcp", sA.Transport())
	}
	t.Logf("TCP 回退会话建立: %s <-%s-> %s", sA.Remote(), sA.Transport(), sB.Remote())

	// 消息 + 应用级确认
	doneCh := make(chan bool, 8)
	sA.OnFileDone(func(r session.FileResult) {
		select {
		case doneCh <- r.OK:
		default:
		}
	})
	gotPlain := make(chan []byte, 1)
	sA.OnMessage(func(m []byte) { gotPlain <- append([]byte(nil), m...) })
	if err := sB.SendMessage([]byte("tcp-plain")); err != nil {
		t.Fatalf("SendMessage over TCP: %v", err)
	}
	select {
	case m := <-gotPlain:
		if string(m) != "tcp-plain" {
			t.Fatalf("unexpected plain message over TCP: %q", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("plain message timeout over TCP")
	}
	if err = sB.SendMessageWithAck([]byte("tcp-ack-test"), 10*time.Second); err != nil {
		t.Fatalf("SendMessageWithAck over TCP: %v", err)
	}

	// 文件传输 + 校验
	if _, err := sB.SendFile(src); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	waitFor(t, 30*time.Second, "file done over TCP", func() bool {
		select {
		case ok := <-doneCh:
			return ok
		default:
			return false
		}
	})
	gotSum, err := fileSHA(filepath.Join(a.cfg.DownloadDir, base))
	if err != nil {
		t.Fatal(err)
	}
	if gotSum != wantSum {
		t.Fatal("sha mismatch over TCP")
	}
	st := sB.Stats()
	if st.Transport != "tcp" {
		t.Fatal("stats should report tcp transport")
	}
	t.Logf("TCP 回退全链路验证通过: %s", strings.ReplaceAll(st.String(), "\n", " | "))
}

// TestE2ERotateKey 在线更换 KEY：ID 不变、旧 KEY 立即失效、新 KEY 可连接、
// 已建立会话不受影响。服务器按公钥幂等注册更新 KEY 记录。
func TestE2ERotateKey(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "rotA")
	defer a.Close()
	b := newNode(t, srv, "rotB")
	defer b.Close()

	oldKey := a.Key()
	oldID := a.ID()

	newKey, err := a.RotateKey()
	if err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	if newKey == oldKey {
		t.Fatal("new key equals old key")
	}
	if a.Key() != newKey || a.ID() != oldID {
		t.Fatalf("identity drift after rotate: id %d->%d key changed=%v", oldID, a.ID(), a.Key() != newKey)
	}

	// 旧 KEY 连接必须失败（KEY 不匹配）
	if _, _, err := b.Connect(a.ID(), oldKey); err == nil {
		t.Fatal("connect with old key should fail")
	}

	// 新 KEY 连接成功，且双向消息可用
	sessCh := make(chan *session.Session, 4)
	a.OnSession(func(s *session.Session) { sessCh <- s })
	sB, _, err := b.Connect(a.ID(), newKey)
	if err != nil {
		t.Fatalf("connect with new key: %v", err)
	}
	sA := waitSession(t, sessCh, 10*time.Second)
	msgCh := make(chan []byte, 4)
	sA.OnMessage(func(m []byte) { msgCh <- m })
	if err := sB.SendMessage([]byte("post-rotate")); err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case m := <-msgCh:
		if string(m) != "post-rotate" {
			t.Fatalf("unexpected msg %q", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting message after rotate")
	}
	t.Logf("KEY 轮换验证通过: %s -> %s (ID %d 不变)", oldKey, newKey, oldID)
}

// TestE2EDisconnectStopsReconnect 主动断开后自动重连必须终止：
// 开启 AutoReconnect 的节点被 DisconnectPeer/DisconnectAll 断开后，
// 不得再出现任何新会话（含断开瞬间正在打洞的在途重连）。
func TestE2EDisconnectStopsReconnect(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "discA")
	defer a.Close()
	b := newNodeCfg(t, srv, "discB", func(c *Config) {
		c.AutoReconnect = true
		c.ReconnectAttempts = 10
		c.ReconnectBackoff = 200 * time.Millisecond
	})
	defer b.Close()

	// a 侧收集会话：初始连接 1 次，之后不允许再出现
	sessCh := make(chan *session.Session, 8)
	a.OnSession(func(s *session.Session) { sessCh <- s })

	sB, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	waitSession(t, sessCh, 10*time.Second)

	// 主动断开（b 发起），此后 a 侧不得再收到任何会话
	if n := b.DisconnectAll(); n < 1 {
		t.Fatalf("disconnect closed %d sessions, want >=1", n)
	}
	// 等 4 秒（覆盖多次重连退避周期 + 在途打洞窗口）
	select {
	case s := <-sessCh:
		t.Fatalf("session reappeared after explicit disconnect: %v", s.Remote())
	case <-time.After(4 * time.Second):
	}
	// 断开确认传播到 a
	select {
	case <-sB.Done():
	case <-time.After(20*time.Second + 3*time.Second):
		t.Fatal("session close not propagated")
	}
	select {
	case s := <-sessCh:
		t.Fatalf("session reappeared after close propagation: %v", s.Remote())
	case <-time.After(3 * time.Second):
	}
	t.Log("主动断开后自动重连已终止验证通过")
}

// TestE2EKickedErrorSemantics 关闭语义可区分：
// 对端调用 Close/Disconnect 后，本端 Session.Err() 应为 session.ErrKicked
// （此前所有关闭原因都混在普通错误文本里，宿主无法判断是否被对端拒绝）。
func TestE2EKickedErrorSemantics(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "kickA")
	defer a.Close()
	b := newNode(t, srv, "kickB")
	defer b.Close()

	sessCh := make(chan *session.Session, 4)
	a.OnSession(func(s *session.Session) { sessCh <- s })

	sB, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sA := waitSession(t, sessCh, 10*time.Second)

	// a 主动关闭 → b 侧应收到 ErrKicked
	sA.Close()
	waitFor(t, 20*time.Second, "BYE propagation", func() bool { return sB.Err() != nil })
	if !errors.Is(sB.Err(), session.ErrKicked) {
		t.Fatalf("expect ErrKicked, got %v", sB.Err())
	}
	t.Logf("被踢语义验证通过: %v", sB.Err())
}

// TestE2EBroadcastMessage 群发：无活动会话返回 (0, nil)；建立会话后
// 每个连接各收到一份并返回成功数。
func TestE2EBroadcastMessage(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "bc-hub")
	defer a.Close()
	b := newNode(t, srv, "bc-bob")
	defer b.Close()
	c := newNode(t, srv, "bc-carol")
	defer c.Close()

	if sent, err := a.BroadcastMessage([]byte("no-session")); err != nil || sent != 0 {
		t.Fatalf("无会话群发 = (%d, %v)，应为 (0, nil)", sent, err)
	}

	sessCh := make(chan *session.Session, 4)
	a.OnSession(func(s *session.Session) { sessCh <- s })

	msgB := make(chan []byte, 4)
	sB, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("b connect: %v", err)
	}
	sB.OnMessage(func(m []byte) { msgB <- m })
	waitSession(t, sessCh, 10*time.Second)

	msgC := make(chan []byte, 4)
	sC, _, err := c.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("c connect: %v", err)
	}
	sC.OnMessage(func(m []byte) { msgC <- m })
	waitSession(t, sessCh, 10*time.Second)

	sent, err := a.BroadcastMessage([]byte("notice-all"))
	if err != nil {
		t.Fatalf("BroadcastMessage: %v", err)
	}
	if sent != 2 {
		t.Fatalf("群发成功数=%d，应为 2", sent)
	}
	for name, ch := range map[string]chan []byte{"b": msgB, "c": msgC} {
		select {
		case m := <-ch:
			if string(m) != "notice-all" {
				t.Fatalf("%s 收到 %q", name, m)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s 未收到群发消息", name)
		}
	}
}

// TestE2EFileReject 接收方 OnFileRequest 明确拒绝 → 发送方收到失败结果，
// 接收方不落任何文件。回归：确认钩子的拒绝/超时语义此前未覆盖。
func TestE2EFileReject(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "alice-rej")
	defer a.Close()
	b := newNode(t, srv, "bob-rej")
	defer b.Close()

	sessCh := make(chan *session.Session, 4)
	a.OnSession(func(s *session.Session) { sessCh <- s })

	src := randFile(t, t.TempDir(), 1<<20)

	sB, _, err := b.Connect(a.ID(), a.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sA := waitSession(t, sessCh, 10*time.Second)

	resCh := make(chan string, 8)
	sB.OnFileDone(func(r session.FileResult) {
		select {
		case resCh <- fmt.Sprintf("send:%v:%s", r.OK, r.Err):
		default:
		}
	})
	sA.OnFileRequest(func(req session.FileRequest) bool { return false })

	if _, err := sB.SendFile(src); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	waitFor(t, 30*time.Second, "sender notified of rejection", func() bool {
		select {
		case ev := <-resCh:
			t.Logf("[file] %s", ev)
			return strings.HasPrefix(ev, "send:false")
		default:
			return false
		}
	})
	// 接收方不得产生最终文件或断点 partial
	if entries, err := os.ReadDir(a.cfg.DownloadDir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".p2ppart") {
				t.Fatalf("rejected transfer must not leave partial: %s", e.Name())
			}
		}
	}
}
