package swarm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// failingFetcher 按预设脚本逐个请求返回：成功若干块后开始失败。
// 用它模拟"下载到一半对端消失"，这是断点续传唯一真正需要防的场景。
type failingFetcher struct {
	data       []byte
	chunkSize  int64
	failAfter  int // 前 N 个请求成功，之后全部失败
	requests   int
	seenChunks []int
}

// RequestChunk 实现 ChunkFetcher：前 failAfter 个请求返回数据，之后返回错误，
// 模拟"下载中途对端失联"。
func (f *failingFetcher) RequestChunk(fileKey string, idx int, timeout time.Duration) ([]byte, error) {
	f.requests++
	if f.failAfter >= 0 && f.requests > f.failAfter {
		return nil, fmt.Errorf("模拟失败: peer 在第 %d 个请求后失联", f.failAfter)
	}
	f.seenChunks = append(f.seenChunks, idx)
	off := int64(idx) * f.chunkSize
	end := off + f.chunkSize
	if end > int64(len(f.data)) {
		end = int64(len(f.data))
	}
	out := make([]byte, end-off)
	copy(out, f.data[off:end])
	return out, nil
}

// buildManifest 由内容算出 size/chunkSize/块哈希，供 DownloadConfig 直接使用
// （绕过 HTTP HEAD 与 tracker 查询，把测试聚焦在断点逻辑上）。
func buildManifest(t *testing.T, data []byte, chunkSize int64) (size int64, hashes []string, sha string) {
	t.Helper()
	sum := sha256.Sum256(data)
	sha = hex.EncodeToString(sum[:])
	total := TotalChunks(int64(len(data)), chunkSize)
	for i := 0; i < total; i++ {
		off := int64(i) * chunkSize
		end := off + chunkSize
		if end > int64(len(data)) {
			end = int64(len(data))
		}
		h := sha256.Sum256(data[off:end])
		hashes = append(hashes, hex.EncodeToString(h[:]))
	}
	return int64(len(data)), hashes, sha
}

// TestDownloadFailureThenResume 端到端断点续传：
//  1. 第一次运行在拉到部分块后失败 → 必须留下 .p2ppart 与 meta，正式文件不存在
//  2. 第二次运行必须从断点继续（而不是从 0 开始），且最终内容正确
//
// 这是前一轮只有单元测试、缺集成覆盖的关键路径。
func TestDownloadFailureThenResume(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "resume.bin")

	const chunkSize = int64(64 * 1024)
	data := make([]byte, 8*chunkSize) // 8 块
	for i := range data {
		data[i] = byte(i*31 + 7)
	}
	size, hashes, sha := buildManifest(t, data, chunkSize)

	part, metaPath := partPaths(out)

	// ---- 第 1 次：只允许 3 个请求成功，然后失败 ----
	f1 := &failingFetcher{data: data, chunkSize: chunkSize, failAfter: 3}
	d1 := NewSwarmDownloader(DownloadConfig{
		FileKey:        sha,
		OutputPath:     out,
		ChunkSize:      chunkSize,
		SHA256:         sha,
		ManifestSize:   size,
		ManifestHashes: hashes,
		Workers:        1, // 单 worker：保证前 3 个请求就是块 0,1,2
		Dialer: func(nodeID uint32, group string) (ChunkFetcher, error) {
			return f1, nil
		},
		PeerInfos: []PeerInfo{{NodeID: 1}},
	}, nil)

	err1 := d1.Run()
	if err1 == nil {
		t.Fatal("第 1 次运行应失败（fetcher 已失联）")
	}

	// 失败后：正式文件必须不存在（否则就是"看起来完整、内容残缺"）
	if _, err := os.Stat(out); err == nil {
		t.Fatal("失败的下载不应产生正式文件")
	}
	// 断点文件与 meta 必须存在（否则无法续传）
	if _, err := os.Stat(part); err != nil {
		t.Fatalf(".p2ppart 应保留以支持续传: %v", err)
	}
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf(".p2ppart.meta 应保留以支持续传: %v", err)
	}

	// meta 里必须记录了已完成块
	m := loadPartMeta(metaPath, partMeta{FileKey: sha, Size: size, ChunkSize: chunkSize, Total: len(hashes)})
	if m == nil {
		t.Fatal("meta 应可读回（内容参数匹配）")
	}
	doneBefore := CountBitmapBits(m.Bitmap)
	if doneBefore == 0 {
		t.Fatal("meta 位图应记录至少 1 个已完成块")
	}
	t.Logf("第 1 次失败后已完成 %d/%d 块", doneBefore, len(hashes))

	// ---- 第 2 次：fetcher 正常，必须只请求剩余块 ----
	f2 := &failingFetcher{data: data, chunkSize: chunkSize, failAfter: -1}
	d2 := NewSwarmDownloader(DownloadConfig{
		FileKey:        sha,
		OutputPath:     out,
		ChunkSize:      chunkSize,
		SHA256:         sha,
		ManifestSize:   size,
		ManifestHashes: hashes,
		Workers:        1,
		Dialer: func(nodeID uint32, group string) (ChunkFetcher, error) {
			return f2, nil
		},
		PeerInfos: []PeerInfo{{NodeID: 1}},
	}, nil)

	if err := d2.Run(); err != nil {
		t.Fatalf("续传运行失败: %v", err)
	}

	// 续传必须真的跳过已完成块：请求数应少于总块数
	if f2.requests >= len(hashes) {
		t.Fatalf("续传请求了 %d 块（总 %d），说明没有跳过已完成块、从头重下了",
			f2.requests, len(hashes))
	}
	t.Logf("续传只请求了 %d/%d 块", f2.requests, len(hashes))

	// 最终内容必须与源一致
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("正式文件不存在: %v", err)
	}
	if len(got) != len(data) {
		t.Fatalf("大小 = %d, want %d", len(got), len(data))
	}
	wantSum := sha256.Sum256(data)
	gotSum := sha256.Sum256(got)
	if wantSum != gotSum {
		t.Fatal("续传后内容与源不一致（断点拼接错位）")
	}

	// 成功后断点必须清理干净
	if _, err := os.Stat(part); err == nil {
		t.Error(".p2ppart 成功后应已改名为正式文件")
	}
	if _, err := os.Stat(metaPath); err == nil {
		t.Error(".p2ppart.meta 成功后应已删除")
	}
}

// TestDownloadResumeParamMismatchRestarts 内容参数变化时必须从头开始，
// 不能把旧文件的数据当成新文件的块。
func TestDownloadResumeParamMismatchRestarts(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "mismatch.bin")

	const chunkSize = int64(32 * 1024)
	dataOld := make([]byte, 4*chunkSize)
	dataNew := make([]byte, 4*chunkSize)
	for i := range dataOld {
		dataOld[i] = 0xAA
		dataNew[i] = 0x55
	}
	sizeOld, hashesOld, shaOld := buildManifest(t, dataOld, chunkSize)
	_, hashesNew, shaNew := buildManifest(t, dataNew, chunkSize)

	// 用旧内容跑一次（失败，留下断点）
	f1 := &failingFetcher{data: dataOld, chunkSize: chunkSize, failAfter: 2}
	NewSwarmDownloader(DownloadConfig{
		FileKey: shaOld, OutputPath: out, ChunkSize: chunkSize, SHA256: shaOld,
		ManifestSize: sizeOld, ManifestHashes: hashesOld, Workers: 1,
		Dialer:    func(uint32, string) (ChunkFetcher, error) { return f1, nil },
		PeerInfos: []PeerInfo{{NodeID: 1}},
	}, nil).Run()

	// 用**不同内容**（不同 fileKey/chunkHash）续传同一路径
	f2 := &failingFetcher{data: dataNew, chunkSize: chunkSize, failAfter: -1}
	d2 := NewSwarmDownloader(DownloadConfig{
		FileKey: shaNew, OutputPath: out, ChunkSize: chunkSize, SHA256: shaNew,
		ManifestSize: int64(len(dataNew)), ManifestHashes: hashesNew, Workers: 1,
		Dialer:    func(uint32, string) (ChunkFetcher, error) { return f2, nil },
		PeerInfos: []PeerInfo{{NodeID: 1}},
	}, nil)

	if err := d2.Run(); err != nil {
		t.Fatalf("内容变化后的下载失败: %v", err)
	}

	// 必须请求全部块（没有误用旧断点）
	if f2.requests < len(hashesNew) {
		t.Fatalf("内容变化后只请求了 %d/%d 块，可能误用了旧断点",
			f2.requests, len(hashesNew))
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := sha256.Sum256(dataNew); sha256.Sum256(got) != want {
		t.Fatal("内容变化后下载结果错误（旧数据污染）")
	}
}

// TestDownloadCancelKeepsResume 取消（而非错误）也必须保留断点：
// 用户主动取消大文件下载后，不应丢掉已下载的部分。
func TestDownloadCancelKeepsResume(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "cancel.bin")

	const chunkSize = int64(32 * 1024)
	data := make([]byte, 6*chunkSize)
	for i := range data {
		data[i] = byte(i)
	}
	size, hashes, sha := buildManifest(t, data, chunkSize)

	cancelled := false
	var mutated bool
	d := NewSwarmDownloader(DownloadConfig{
		FileKey: sha, OutputPath: out, ChunkSize: chunkSize, SHA256: sha,
		ManifestSize: size, ManifestHashes: hashes, Workers: 1,
		Cancelled: func() bool { return cancelled },
		OnProgress: func(p DownloadProgress) {
			// 完成第 2 块后请求取消
			if !mutated && p.ChunkDone >= 2 {
				mutated = true
				cancelled = true
			}
		},
		Dialer: func(uint32, string) (ChunkFetcher, error) {
			return &failingFetcher{data: data, chunkSize: chunkSize, failAfter: -1}, nil
		},
		PeerInfos: []PeerInfo{{NodeID: 1}},
	}, nil)

	err := d.Run()
	if err == nil {
		t.Fatal("取消后应返回错误")
	}

	part, metaPath := partPaths(out)
	if _, err := os.Stat(part); err != nil {
		t.Fatal("取消后应保留 .p2ppart（用户不应丢失已下载部分）")
	}
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatal("取消后应保留 meta 以便续传")
	}
}

func (f *failingFetcher) Close()         {}
func (f *failingFetcher) ReportBad()     {}
func (f *failingFetcher) ReportGood(int) {}
