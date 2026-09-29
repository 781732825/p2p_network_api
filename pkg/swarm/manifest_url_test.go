package swarm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// 回归：下载方只提供 SHA256（无 task.URL）时，此前 P2P 一失败就报
// "无可用源（对端未持有且未提供 HTTP 兜底 URL）"，清单里共享方登记的
// 源 URL 从未被使用。修复后下载方自动以 manifest.URL 作为自己的
// HTTP 兜底源——对端连不上/未持有/缺块时 A 直接从 HTTP 源补齐。
func TestDownloadUsesManifestURLAsHTTPFallback(t *testing.T) {
	data := bytes.Repeat([]byte("AB3xyz9"), 8) // 56 字节，4 字节一块共 14 块
	sum := sha256.Sum256(data)
	fk := hex.EncodeToString(sum[:])
	cs := 4
	var hashes []string
	for i := 0; i < len(data); i += cs {
		ch := sha256.Sum256(data[i : i+cs])
		hashes = append(hashes, hex.EncodeToString(ch[:]))
	}

	// HTTP 兜底源：标准 206 Range 语义
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s, e int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &s, &e); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[s : e+1])
	}))
	defer src.Close()

	// 假 tracker：只返回清单（URL 指向兜底源），不返回任何 peer——P2P 全程不可用
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := Manifest{FileKey: fk, URL: src.URL, Size: int64(len(data)),
			ChunkSize: int64(cs), ChunkHashes: hashes, SHA256: fk}
		_ = json.NewEncoder(w).Encode(m)
	}))
	defer tracker.Close()

	task := &DownloadTask{
		SHA256:     fk,
		OutputPath: filepath.Join(t.TempDir(), "out.bin"),
		Tracker:    NewTrackerClient(tracker.URL, ""),
	}
	// swarm 层不回写 task.progress（那是 API 层的接线），用回调捕获来源计数
	//（OnProgress 由多个 worker 并发调用，必须 atomic）
	var httpChunks atomic.Int64
	task.OnProgress = func(p DownloadProgress) { httpChunks.Store(int64(p.HTTPChunks)) }
	if err := DownloadFile(task, 99, nil); err != nil {
		t.Fatalf("manifest-URL fallback download failed: %v", err)
	}
	got, err := os.ReadFile(task.OutputPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("output mismatch: %v len=%d", err, len(got))
	}
	if httpChunks.Load() == 0 {
		t.Fatal("expected chunks fetched via HTTP fallback, got 0")
	}
}

// 反向验证：清单也没有（tracker 404）且任务未提供 URL 时，仍应明确报错
// 而非静默成功或 panic。
func TestDownloadNoManifestNoURLFailsClearly(t *testing.T) {
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer tracker.Close()

	task := &DownloadTask{
		SHA256:     strings.Repeat("0", 64),
		OutputPath: filepath.Join(t.TempDir(), "out.bin"),
		Tracker:    NewTrackerClient(tracker.URL, ""),
	}
	err := DownloadFile(task, 99, nil)
	if err == nil {
		t.Fatal("no manifest and no URL must fail")
	}
}
