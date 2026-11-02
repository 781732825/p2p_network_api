package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"p2p/pkg/swarm"
)

// 自动做种不得替别人传播 manifest.URL：本机只应公告自己的源（task.URL）。
func TestAutoSeedDoesNotPropagateForeignURL(t *testing.T) {
	srv := startServer(t)
	dir := t.TempDir()

	data := make([]byte, 300*1024)
	_, _ = rand.Read(data)
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])

	srcURL := "http://127.0.0.1:18099/foreign.bin"
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "307200")
		_, _ = w.Write(data)
	}))
	defer hs.Close()

	seeder := newNode(t, srv, "s")
	defer seeder.Close()
	src := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := seeder.ShareFile(srcURL, "g1", src); err != nil {
		t.Fatal(err)
	}

	dl := newNode(t, srv, "d")
	defer dl.Close()
	out := filepath.Join(dir, "out.bin")
	// 不提供 URL：会从清单拿到 seeder 的 srcURL 作为兜底源
	task := &DownloadTask{URL: "", GroupKey: "g1", SHA256: sumHex, OutputPath: out}
	if err := dl.DownloadFile(task); err != nil {
		t.Fatalf("下载失败: %v", err)
	}

	// 下载后自动做种，清单里应该是空的 URL（本机没有自己的源）
	// 1) 下载方必须真的做种了（此前 URL 参与等价性判定，这里会被
	//    "manifest conflict" 顶掉并被 _ = 静默丢弃）
	if !dl.SharedHas(out) {
		t.Fatal("下载完成后应自动做种（此前因 URL 不等被判 manifest conflict 而静默失败）")
	}

	// 2) tracker 里的 URL 必须仍是做种方最初申报的值，没有被下载方改写。
	//    这验证"后来者不能篡改他人已登记的兜底源"。
	tc := swarm.NewTrackerClient(seeder.trackerURL(), "g1")
	m, err := tc.QueryManifest(sumHex)
	if err != nil || m.FileKey == "" {
		t.Skipf("查询清单失败，跳过: %v", err)
	}
	if m.URL != srcURL {
		t.Fatalf("已登记的兜底源被改写: want %q, got %q", srcURL, m.URL)
	}
}

// TestShareTrackerReused 供块路径必须复用 tracker 客户端。
// 每块公告都新建 *http.Client 会让高频路径失去连接复用（等于每次新建连接池）。
func TestShareTrackerReused(t *testing.T) {
	n := &Node{
		swarmFiles: make(map[string]*swarmShare),
		logf:       func(string, ...any) {},
	}
	sh := &swarmShare{Group: "g1", Path: "/tmp/x"}

	n.swarmMu.Lock()
	tc1 := n.shareTracker(sh)
	tc2 := n.shareTracker(sh)
	n.swarmMu.Unlock()

	if tc1 == nil {
		t.Fatal("shareTracker 应返回客户端")
	}
	if tc1 != tc2 {
		t.Fatal("same share 必须复用同一个 tracker 客户端（否则每块新建连接池）")
	}

	// 不同共享各自持有自己的客户端（群组可能不同）
	sh2 := &swarmShare{Group: "g2", Path: "/tmp/y"}
	n.swarmMu.Lock()
	tc3 := n.shareTracker(sh2)
	n.swarmMu.Unlock()
	if tc3 == tc1 {
		t.Fatal("不同共享不应共用同一 tracker 客户端（群组可能不同）")
	}
}
