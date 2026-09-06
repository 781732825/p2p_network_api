package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSwarmP2PDownload 端到端：覆盖下载分流规则（fileKey = 文件 SHA256，内容即身份）。
//   - 提供 SHA256 + 服务器有共享 → P2P 优先（HTTP 源不可达也成功）+ 自动做种
//   - 不提供 SHA256 → 纯 HTTP 下载，完成后自动计算 SHA256 并登记为 swarm
//   - 提供 SHA256 但服务器无匹配 → 回退 HTTP 且内容校验通过
//   - 提供 SHA256 但内容不符 → 报错
func TestSwarmP2PDownload(t *testing.T) {
	srv := startServer(t)
	dir := t.TempDir()

	data := make([]byte, 600*1024)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])

	// HTTP 源：默认不可达（断言纯 P2P），按需启用
	var httpDown atomic.Bool
	httpDown.Store(true)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if httpDown.Load() {
			w.WriteHeader(404)
			return
		}
		// ServeContent 支持 Range 断点分块（模拟真实 HTTP 源）；
		// 此前恒回 200 全量，swarm 兜底按块 offset 写入会静默写坏 chunk>0
		http.ServeContent(w, r, "big.bin", time.Now(), bytes.NewReader(data))
	}))
	defer hs.Close()
	srcURL := hs.URL + "/big.bin"

	a := newNode(t, srv, "seed")
	defer a.Close()

	src := filepath.Join(dir, "src.bin")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(src); err != nil || st.Size() != int64(len(data)) {
		t.Fatalf("src.bin 大小异常: %v size=%d 期望=%d", err, st.Size(), len(data))
	}
	if fb, err := os.ReadFile(src); err != nil || !bytes.Equal(fb, data) {
		t.Fatal("src.bin 内容在写入后即不一致")
	}
	if err := a.ShareFile(srcURL, "grp1", src); err != nil {
		t.Fatalf("share: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if fb, err := os.ReadFile(src); err != nil || !bytes.Equal(fb, data) {
		t.Fatalf("ShareFile 后 src.bin 内容不一致: %d vs %d", len(fb), len(data))
	}

	var aKey string
	for _, sh := range a.SharedFiles() {
		if sh.Path == src {
			aKey = sh.FileKey
		}
	}
	if aKey == "" {
		t.Fatal("share 未登记到本机注册表")
	}

	b := newNode(t, srv, "leech")
	defer b.Close()

	// ── 用例 1：提供 SHA256 → P2P 加速（HTTP 源不可达，全部块必须来自 P2P）
	out1 := filepath.Join(dir, "out1.bin")
	task := &DownloadTask{URL: srcURL, GroupKey: "grp1", SHA256: aKey, OutputPath: out1}
	// 进度回调由多个下载 worker 并发触发：读取需持锁（race 安全）
	var progMu sync.Mutex
	var lastProg DownloadProgress
	task.OnProgress = func(p DownloadProgress) {
		progMu.Lock()
		lastProg = p
		progMu.Unlock()
		t.Logf("进度: %d/%d 块 P2P=%d HTTP=%d", p.ChunkDone, p.ChunkTotal, p.P2PChunks, p.HTTPChunks)
	}
	if err := b.DownloadFile(task); err != nil {
		t.Fatalf("P2P 下载: %v", err)
	}
	progMu.Lock()
	gotP2P, gotHTTP := lastProg.P2PChunks, lastProg.HTTPChunks
	progMu.Unlock()
	t.Logf("最终: P2P=%d HTTP=%d", gotP2P, gotHTTP)
	if gotP2P == 0 || gotHTTP != 0 {
		t.Fatalf("应全 P2P: P2P=%d HTTP=%d", gotP2P, gotHTTP)
	}
	mustContent(t, out1, data)
	// 分块哈希对照（诊断）
	got1, _ := os.ReadFile(out1)
	if m, err := task.Tracker.QueryManifest(aKey); err == nil {
		for i, h := range m.ChunkHashes {
			off := int64(i) * 262144
			end := off + 262144
			if end > int64(len(got1)) {
				end = int64(len(got1))
			}
			ch := sha256.Sum256(got1[off:end])
			t.Logf("块%d manifest=%s got=%s", i, h[:12], hex.EncodeToString(ch[:])[:12])
		}
	}
	if !b.SharedHas(out1) {
		t.Fatal("下载后未自动做种")
	}
	// ── 用例 2：不提供 SHA256 → 纯 HTTP 下载，完成后自动登记
	httpDown.Store(false)
	out2 := filepath.Join(dir, "out2.bin")
	task2 := &DownloadTask{URL: srcURL, GroupKey: "grp1", OutputPath: out2}
	if err := b.DownloadFile(task2); err != nil {
		t.Fatalf("HTTP 下载: %v", err)
	}
	mustContent(t, out2, data)
	if task2.SHA256 != sumHex {
		t.Fatalf("HTTP 下载后应回填 SHA256: %s", task2.SHA256[:12])
	}
	if !b.SharedHas(out2) {
		t.Fatal("HTTP 下载后未自动登记做种")
	}

	// ── 用例 3：提供 SHA256 + 服务器有匹配 → P2P（B 自己也是源）
	out3 := filepath.Join(dir, "out3.bin")
	task3 := &DownloadTask{URL: srcURL, GroupKey: "grp1", SHA256: sumHex, OutputPath: out3}
	if err := b.DownloadFile(task3); err != nil {
		if fb, ferr := os.ReadFile(out3); ferr == nil {
			h := sha256.Sum256(fb)
			t.Logf("out3 实际: %d 字节 SHA256=%s 期望=%s", len(fb), hex.EncodeToString(h[:])[:16], sumHex[:16])
		}
		t.Fatalf("重复下载: %v", err)
	}
	mustContent(t, out3, data)

	// ── 用例 4：毒源（HTTP 内容与 SHA256 不符）绝不能产出错误内容。
	// 服务器已有该 SHA256 的清单：走 P2P 拉到正确内容 → 成功且内容必须一致；
	// P2P 不可用而回退毒源 → 哈希不符必须报错（两种结果都算通过）。
	poison := make([]byte, 600*1024)
	rand.Read(poison)
	hs2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(poison)
	}))
	defer hs2.Close()
	out4 := filepath.Join(dir, "out4.bin")
	task4 := &DownloadTask{URL: hs2.URL + "/x.bin", GroupKey: "grp1", SHA256: sumHex, OutputPath: out4}
	if err := b.DownloadFile(task4); err != nil {
		t.Logf("毒源回退被拒（符合预期）: %v", err)
	} else {
		mustContent(t, out4, data) // 成功则内容必须是原始数据，绝不能是毒内容
	}
}

func mustContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err == nil {
		t.Logf("[读文件] %s = %d 字节", path, len(got))
	}
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		// 定位第一个差异
		n := len(got)
		if len(want) < n {
			n = len(want)
		}
		diff := -1
		for i := 0; i < n; i++ {
			if got[i] != want[i] {
				diff = i
				break
			}
		}
		hexs := func(b []byte, off, n int) string {
			if off+n > len(b) {
				n = len(b) - off
			}
			if n <= 0 {
				return "<eof>"
			}
			return hex.EncodeToString(b[off : off+n])
		}
		t.Fatalf("内容不一致 [%s]: got=%d want=%d 差异@%d | got@diff=%s want@diff=%s | got尾=%s want尾=%s", path,
			len(got), len(want), diff,
			hexs(got, diff, 16), hexs(want, diff, 16),
			hexs(got, len(got)-16, 16), hexs(want, len(want)-16, 16))
	}
}

// SharedHas 检查本机是否注册了指定路径的共享。
func (n *Node) SharedHas(path string) bool {
	for _, sh := range n.SharedFiles() {
		if sh.Path == path {
			return true
		}
	}
	return false
}

// TestDeviceIdentityStable 设备标识派生身份：同文本 → 同 ID/KEY，
// 且服务器重启（内存清空）后重新注册仍取回同一 ID。
func TestDeviceIdentityStable(t *testing.T) {
	srv := startServer(t)

	cfg := func() Config {
		return Config{Server: srv, DeviceKey: "MAC=AA-BB-CC-DD-EE-FF|SN=XYZ789", LocalPort: nextNodePort(), Logf: func(string, ...any) {}}
	}

	n1, err := StartNode(cfg())
	if err != nil {
		t.Fatal(err)
	}
	id1, key1 := n1.ID(), n1.Key()
	n1.Close()

	// 同文本再次启动（服务器未重启）：ID/KEY 应完全一致
	n2, err := StartNode(cfg())
	if err != nil {
		t.Fatal(err)
	}
	if n2.ID() != id1 || n2.Key() != key1 {
		t.Fatalf("identity drifted: %d/%s -> %d/%s", id1, key1, n2.ID(), n2.Key())
	}
	n2.Close()

	// 不同文本 → 不同身份
	cfgB := cfg()
	cfgB.DeviceKey = "another-device"
	n3, err := StartNode(cfgB)
	if err != nil {
		t.Fatal(err)
	}
	defer n3.Close()
	if n3.ID() == id1 {
		t.Fatal("different DeviceKey should yield different ID")
	}

	// 模拟服务器重启：直接清空服务器内存设备表后重新注册，ID 应恢复
	// （通过重新启动同一 srv 实例不可行，改为：起第二个全新 server 验证同文本同 ID 的确定性派生）
	srv2 := startServer(t)
	n4, err := StartNode(Config{Server: srv2, DeviceKey: cfg().DeviceKey, LocalPort: nextNodePort(), Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer n4.Close()
	if n4.Key() != key1 {
		t.Fatalf("KEY should be deterministic across servers: %s vs %s", key1, n4.Key())
	}
	// ID 由服务器从公钥确定性派生：全新服务器实例上同公钥应得同 ID
	if n4.ID() != id1 {
		t.Fatalf("ID should be deterministic from pubkey across server instances: %d vs %d", id1, n4.ID())
	}
}
