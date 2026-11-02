package api

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"
)

// 设计边界：群组内免 KEY 建连（swarm 会话）**只用于文件共享/拉块**，
// 不得成为发消息或传文件的通道——否则设备 KEY 这层鉴权就被绕过了。
//
// 本测试固定这条边界：P2P 拉块完成后，节点上的会话数不应把 swarm 会话
// 当成普通用户会话暴露给应用（Sessions()/BroadcastMessage 的可见范围）。
func TestSwarmSessionNotExposedAsUserSession(t *testing.T) {
	srv := startServer(t)
	dir := t.TempDir()

	data := make([]byte, 600*1024)
	for i := range data {
		data[i] = byte(i * 13)
	}
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	srcURL := startRangeServer(t, data)

	seeder := newNode(t, srv, "seeder")
	defer seeder.Close()
	if err := seeder.DownloadFile(&DownloadTask{
		URL: srcURL, GroupKey: "grp-iso", SHA256: sumHex,
		OutputPath: filepath.Join(dir, "s.bin"),
	}); err != nil {
		t.Fatal(err)
	}

	leech := newNode(t, srv, "leech")
	defer leech.Close()

	// leech 拉块期间会与 seeder 建立 swarm 会话（免 KEY）
	done := make(chan error, 1)
	go func() {
		done <- leech.DownloadFile(&DownloadTask{
			URL: "", GroupKey: "grp-iso", SHA256: sumHex,
			OutputPath: filepath.Join(dir, "l.bin"),
		})
	}()

	// 下载进行中检查会话可见性
	deadline := time.Now().Add(10 * time.Second)
	var maxSeen int
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("下载失败: %v", err)
			}
			goto finished
		default:
		}
		if c := len(leech.Sessions()); c > maxSeen {
			maxSeen = c
			t.Logf("下载进行中: Sessions()=%d 条", c)
		}
		time.Sleep(5 * time.Millisecond)
	}
finished:

	t.Logf("下载期间 Sessions() 峰值 = %d", maxSeen)
	t.Logf("下载后 leech.Sessions() = %d 条", len(leech.Sessions()))

	// 关键断言：swarm 会话不应出现在面向应用的会话列表里。
	// 若为 1，说明免 KEY 建立的会话被当成了普通会话暴露给应用，
	// 应用可以对其调用 SendMessage/SendFile —— 绕过了设备 KEY 鉴权。
	for _, ps := range leech.Sessions() {
		t.Logf("  会话: peer=%d initiate=%v", ps.PeerID, ps.Initiate)
	}
	// 关键断言用**峰值**而非下载结束后的快照：swarm 会话在下载期间存在，
	// 下载结束即关闭，只看结束时快照会漏掉它。
	if maxSeen > 0 {
		t.Errorf("swarm 会话被暴露为应用可见会话（峰值 %d 条）：免 KEY 建连的会话"+
			"不应出现在 Sessions() 中，否则应用可对其发消息/传文件，绕过设备 KEY 鉴权", maxSeen)
	}
}
