package swarm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestHTTPFallbackGateIsSharedAcrossWorkers 兜底失败后的退避必须是
// downloader 级的：per-worker 限频时实际速率是 Workers × 1/间隔。
func TestHTTPFallbackGateIsSharedAcrossWorkers(t *testing.T) {
	d := NewSwarmDownloader(DownloadConfig{}, nil)

	if !d.httpFallbackAllowed() {
		t.Fatal("初始状态应允许请求")
	}
	// 成功不应限频
	d.httpFallbackSucceeded()
	if !d.httpFallbackAllowed() {
		t.Fatal("成功后退避必须清除（唯一源场景不能被限速）")
	}

	d.httpFallbackFailed()
	if d.httpFallbackAllowed() {
		t.Fatal("失败后应进入退避")
	}

	// 并发检查：所有 goroutine 看到同一个退避状态
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d.httpFallbackAllowed() {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 0 {
		t.Fatalf("退避期内不应有任何 worker 被允许，实际 %d 个", allowed.Load())
	}
}

// TestHTTPFallbackBackoffDoesNotShorten 并发失败时后到者不得把退避时间改小
// （否则退避会在高并发下被"刷新"成更早的时刻）。
func TestHTTPFallbackBackoffDoesNotShorten(t *testing.T) {
	d := NewSwarmDownloader(DownloadConfig{}, nil)
	d.httpFallbackFailed()
	d.httpGateMu.Lock()
	first := d.httpNextAt
	d.httpGateMu.Unlock()

	time.Sleep(5 * time.Millisecond)
	d.httpFallbackFailed()
	d.httpGateMu.Lock()
	second := d.httpNextAt
	d.httpGateMu.Unlock()

	if second.Before(first) {
		t.Fatalf("退避时间被缩短: %v -> %v", first, second)
	}
}

// TestHTTPFallbackSuccessUnlimited 当 HTTP 是唯一源时，下载速度不应被限频拖慢。
// 这是早期 per-worker "距上次 5s" 实现的真实退化场景。
func TestHTTPFallbackSuccessUnlimited(t *testing.T) {
	const chunkSize = 4096
	data := make([]byte, chunkSize*8) // 8 块
	for i := range data {
		data[i] = byte(i * 7)
	}
	sum := sha256.Sum256(data)
	fk := hex.EncodeToString(sum[:])

	var hashes []string
	for i := 0; i < 8; i++ {
		h := sha256.Sum256(data[i*chunkSize : (i+1)*chunkSize])
		hashes = append(hashes, hex.EncodeToString(h[:]))
	}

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

	out := filepath.Join(t.TempDir(), "o.bin")
	d := NewSwarmDownloader(DownloadConfig{
		URL: src.URL, FileKey: fk, OutputPath: out,
		ChunkSize: chunkSize, SHA256: fk,
		ManifestSize: int64(len(data)), ManifestHashes: hashes,
		Workers: 1,
	}, nil)

	start := time.Now()
	if err := d.Run(); err != nil {
		t.Fatalf("HTTP-only 下载失败: %v", err)
	}
	elapsed := time.Since(start)

	// 8 块 × 5s 退避 = 40s+。修复后应远快于此。
	if elapsed > 10*time.Second {
		t.Fatalf("HTTP 唯一源下载耗时 %v，疑似仍被限频（8 块在 5s 退避下需 40s+）", elapsed)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(data) {
		t.Fatalf("大小 %d, want %d", len(got), len(data))
	}
	t.Logf("HTTP 唯一源 8 块耗时 %v", elapsed.Round(time.Millisecond))
}

// TestHTTPFallbackBackoffOnDeadSource 死源场景仍必须退避（不能退化成狂打）。
func TestHTTPFallbackBackoffOnDeadSource(t *testing.T) {
	const chunkSize = 4096
	data := make([]byte, chunkSize*4)
	for i := range data {
		data[i] = byte(i)
	}
	sum := sha256.Sum256(data)
	fk := hex.EncodeToString(sum[:])
	var hashes []string
	for i := 0; i < 4; i++ {
		h := sha256.Sum256(data[i*chunkSize : (i+1)*chunkSize])
		hashes = append(hashes, hex.EncodeToString(h[:]))
	}

	var hits atomic.Int64
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer src.Close()

	d := NewSwarmDownloader(DownloadConfig{
		URL: src.URL, FileKey: fk, OutputPath: filepath.Join(t.TempDir(), "o.bin"),
		ChunkSize: chunkSize, SHA256: fk,
		ManifestSize: int64(len(data)), ManifestHashes: hashes,
		Workers: 4,
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d.cfg.Context = ctx
	_ = d.Run()

	// 4s 内 4 个 worker 若不退避会打出上千次；退避后应是个位数。
	// 放宽到 100 以免 CI 抖动误报。
	if n := hits.Load(); n > 100 {
		t.Fatalf("死源被打了 %d 次（应受全局退避限制）", n)
	} else {
		t.Logf("死源在 3s 内被请求 %d 次（受退避限制）", n)
	}
}
