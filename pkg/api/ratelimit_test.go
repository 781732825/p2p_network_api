package api

import (
	"os"
	"strings"
	"testing"
	"time"

	"p2p/pkg/session"
)

// TestE2EFileTransferRateLimited 会话文件传输的发送方向限速应生效：
// 2MB 文件、发送方上传限速 100KB/s（桶容量 1s 突发 100KB）→ 理论耗时 ≈19s。
// 不限速时本机回环传输远快于此；断言 ≥12s 证明限速钩子真正接管了文件发送。
func TestE2EFileTransferRateLimited(t *testing.T) {
	if testing.Short() {
		t.Skip("short 模式跳过限速计时测试")
	}
	srv := startServer(t)
	initiator := newNode(t, srv, "lim-init") // 主动连接并发送文件
	defer initiator.Close()
	responder := newNode(t, srv, "lim-resp") // 被动连入并接收文件
	defer responder.Close()

	// 发送方向限速 100KB/s（此前会话文件传输完全未接限速器）
	initiator.SetUploadLimit(100 * 1024)

	sessCh := make(chan *session.Session, 4)
	responder.OnSession(func(s *session.Session) { sessCh <- s })

	src := randFile(t, t.TempDir(), 2<<20) // 2MB

	sI, _, err := initiator.Connect(responder.ID(), responder.Key())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	waitSession(t, sessCh, 10*time.Second)

	if _, err := sI.SendFile(src); err != nil {
		t.Fatalf("SendFile: %v", err)
	}

	start := time.Now()
	deadline := start.Add(120 * time.Second)
	var last int64 = -1
	for {
		if time.Now().After(deadline) {
			t.Fatalf("限速传输 120s 未完成")
		}
		cur := dirSize(t, responder, ".part")
		if cur != last {
			t.Logf("t=%-6v part=%-8d done=%d", time.Since(start).Round(time.Millisecond), cur, dirSize(t, responder, ""))
			last = cur
		}
		if dirSize(t, responder, "") >= 2<<20 {
			elapsed := time.Since(start)
			t.Logf("2MB @100KB/s 传输完成，耗时 %v", elapsed)
			if elapsed < 12*time.Second {
				t.Fatalf("限速未生效：2MB @100KB/s 仅耗时 %v（应 ≥12s）", elapsed)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// dirSize 节点下载目录中匹配后缀（"" = 全部完成文件）的文件总大小。
func dirSize(t *testing.T, n *Node, suffix string) int64 {
	t.Helper()
	entries, err := os.ReadDir(n.cfg.DownloadDir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if suffix == "" && (strings.HasSuffix(e.Name(), ".part") || strings.HasSuffix(e.Name(), ".meta")) {
			continue
		}
		if suffix != "" && !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}
