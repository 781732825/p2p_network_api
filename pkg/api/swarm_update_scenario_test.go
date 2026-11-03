package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
)

// 场景说明：A（早期用户）从作者 HTTP 源下载安装包 → 哈希校验通过 → 自动做种；
// B（后续用户）只凭 群组标识 + SHA256 从 A 拉块，**不需要 A 的设备 KEY**。
// 群组标识对更新场景是"公开常量"（随客户端分发），安全边界由 SHA256 内容锚定。
// TestUpdateScenarioP2PSeedAndPull 验证上述链路在真实节点间成立。
func TestUpdateScenarioP2PSeedAndPull(t *testing.T) {
	srv := startServer(t)
	dir := t.TempDir()

	// 作者发布的更新包
	data := make([]byte, 3*1024*1024)
	for i := range data {
		data[i] = byte(i * 31)
	}
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])

	// 作者的 HTTP 源（模拟"软件作者提供的更新地址"）
	srcURL := startRangeServer(t, data)

	// A：早期用户，从 HTTP 首次下载 → 自动做种
	a := newNode(t, srv, "userA")
	defer a.Close()
	outA := filepath.Join(dir, "a.bin")
	taskA := &DownloadTask{URL: srcURL, GroupKey: "update-cs-v2", SHA256: sumHex, OutputPath: outA}
	if err := a.DownloadFile(taskA); err != nil {
		t.Fatalf("A 首次下载失败: %v", err)
	}
	if !a.SharedHas(outA) {
		t.Fatal("A 下载后应自动做种")
	}

	// B：后续用户，只知道 群组标识 + SHA256（没有 A 的设备 KEY）
	b := newNode(t, srv, "userB")
	defer b.Close()
	outB := filepath.Join(dir, "b.bin")
	// 进度回调可能在下载协程里触发（不止一次），与主 goroutine 读 p2p/http
	// 构成数据竞争。用 atomic 记录最后一次值即可——断言只需要最终计数。
	var p2p, httpCnt atomic.Int64
	taskB := &DownloadTask{
		URL: "", GroupKey: "update-cs-v2", SHA256: sumHex, OutputPath: outB,
		OnProgress: func(p DownloadProgress) {
			p2p.Store(int64(p.P2PChunks))
			httpCnt.Store(int64(p.HTTPChunks))
		},
	}
	if err := b.DownloadFile(taskB); err != nil {
		t.Fatalf("B 下载失败: %v", err)
	}
	p2pN, httpN := taskB.Progress().P2PChunks, taskB.Progress().HTTPChunks
	t.Logf("B 实际来源: P2P=%d HTTP=%d", p2pN, httpN)
	// 断言 P2P 必须占主导：更新场景的全部意义是"后来者不再打作者服务器"。
	// 当前实现（Workers=4、单 peer、块级 inflight 独占）只有 ~8% 的块走 P2P，
	// 其余全部退化为 HTTP —— 这里用比例断言把这个退化钉死，防止它再悄悄发生。
	if p2pN == 0 {
		t.Fatalf("B 应从 A 拉到 P2P 块，实际 P2P=0（退化为纯 HTTP，更新加速未生效）")
	}
	total := p2pN + httpN
	if total > 0 && float64(p2pN)/float64(total) < 0.8 {
		t.Errorf("P2P 占比 %.0f%%（%d/%d），更新加速实质失效：应 ≥80%%",
			100*float64(p2pN)/float64(total), p2pN, total)
	}

	got, err := os.ReadFile(outB)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(data) {
		t.Fatalf("B 文件大小 %d, want %d", len(got), len(data))
	}
	gotSum := sha256.Sum256(got)
	if hex.EncodeToString(gotSum[:]) != sumHex {
		t.Fatal("B 收到内容哈希不符")
	}
}

// startRangeServer 支持 Range 的静态文件源（模拟作者更新服务器）。
func startRangeServer(t *testing.T, data []byte) string {
	t.Helper()
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rg := r.Header.Get("Range")
		if rg == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
			return
		}
		var s, e int
		if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &s, &e); err != nil {
			http.Error(w, "bad range", 400)
			return
		}
		if e >= len(data) {
			e = len(data) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[s : e+1])
	}))
	t.Cleanup(hs.Close)
	return hs.URL + "/pkg.bin"
}
