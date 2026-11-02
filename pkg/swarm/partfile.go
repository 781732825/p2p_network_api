package swarm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 下载断点文件命名：正式文件名 + 这两个后缀。
// 用独立后缀而不是直接写 OutputPath，是为了让"未完成的下载"永远不伪装成
// 完整文件——此前的实现直接 O_TRUNC 写正式名，下载一半失败就留下一个
// 看起来完整、内容残缺的文件，且失败路径完全不清理。
const (
	partSuffix     = ".p2ppart"
	partMetaSuffix = ".p2ppart.meta"

	// partMetaSaveEvery 每完成多少个块落盘一次位图。
	// 太小 → 频繁小写放大；太大 → 崩溃时丢进度。8 块 ≈ 2MB（默认块大小）。
	partMetaSaveEvery = 8
)

// partMeta 断点元数据。仅当 fileKey/size/chunkSize/total 全部匹配时才允许续传，
// 否则说明目标内容或切块方式变了，旧数据必须丢弃。
type partMeta struct {
	FileKey   string    `json:"file_key"`
	Size      int64     `json:"size"`
	ChunkSize int64     `json:"chunk_size"`
	Total     int       `json:"total"`
	Bitmap    []byte    `json:"bitmap"`
	SHA256    string    `json:"sha256,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// partBusy 同一输出路径的下载互斥（包级，跨任务/跨会话可见）。
// 两个任务同时 WriteAt 同一文件会互相覆盖并双双哈希失败。
// 跨进程互斥不在本层职责内：调用方应避免多进程写同一输出路径。
var partBusy = struct {
	mu sync.Mutex
	m  map[string]int
}{m: make(map[string]int)}

// acquirePart 占用输出路径；已被其它下载占用时返回 false。
func acquirePart(outputPath string) bool {
	key := filepath.Clean(outputPath)
	partBusy.mu.Lock()
	defer partBusy.mu.Unlock()
	if partBusy.m[key] > 0 {
		return false
	}
	partBusy.m[key]++
	return true
}

func releasePart(outputPath string) {
	key := filepath.Clean(outputPath)
	partBusy.mu.Lock()
	defer partBusy.mu.Unlock()
	partBusy.m[key]--
	if partBusy.m[key] <= 0 {
		delete(partBusy.m, key)
	}
}

func partPaths(outputPath string) (part, meta string) {
	return outputPath + partSuffix, outputPath + partMetaSuffix
}

// loadPartMeta 读取断点元数据并按内容参数校验是否可用于续传。
// 不匹配返回 nil（调用方据此从头开始），且不在此处删除文件——
// 删除由 preparePartFile 在确认要重来后显式执行。
func loadPartMeta(metaPath string, fm partMeta) *partMeta {
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return nil
	}
	var got partMeta
	if err := json.Unmarshal(data, &got); err != nil {
		return nil
	}
	if got.FileKey != fm.FileKey || got.Size != fm.Size ||
		got.ChunkSize != fm.ChunkSize || got.Total != fm.Total {
		return nil
	}
	if len(got.Bitmap) != (fm.Total+7)/8 {
		return nil
	}
	return &got
}

// savePartMeta 原子写入断点元数据（临时文件 + rename）。
// 失败不致命：最坏是续传时少认几个已完成块，多下几块而已。
func savePartMeta(metaPath string, m partMeta) {
	m.UpdatedAt = time.Now()
	data, err := json.Marshal(&m)
	if err != nil {
		return
	}
	tmp := metaPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, metaPath); err != nil {
		_ = os.Remove(tmp)
	}
}

// removePartMeta 只删除元数据（保留 .p2ppart 数据残片）。
// 用于不使用断点续传的路径：数据留给用户，meta 必须清掉以防误判可续传。
func removePartMeta(outputPath string) {
	_, meta := partPaths(outputPath)
	_ = os.Remove(meta)
	_ = os.Remove(meta + ".tmp")
}

// removePart 删除断点文件、元数据与临时文件。
func removePart(outputPath string) {
	part, meta := partPaths(outputPath)
	_ = os.Remove(part)
	_ = os.Remove(meta)
	_ = os.Remove(meta + ".tmp")
}

// preparePartFile 打开断点文件（必要时创建并预分配到目标大小），返回可续传位图
// 与 resumed 标志。
//
// 预分配到目标大小的意义：并发 worker 用 WriteAt 写任意偏移；不预分配则
// 文件长度无法直观判断完成度，且部分文件系统上稀疏写的行为不一致。
func preparePartFile(outputPath string, fm partMeta) (f *os.File, bitmap []byte, resumed bool, err error) {
	part, metaPath := partPaths(outputPath)
	if dir := filepath.Dir(part); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, nil, false, fmt.Errorf("mkdir output dir: %w", err)
		}
	}

	bitmap = make([]byte, (fm.Total+7)/8)

	if prev := loadPartMeta(metaPath, fm); prev != nil {
		if fi, statErr := os.Stat(part); statErr == nil && fi.Size() == fm.Size {
			copy(bitmap, prev.Bitmap)
			resumed = true
		}
	}
	if !resumed {
		// 元数据缺失/不匹配/文件长度不符：无法安全续传的残留，清理重来。
		removePart(outputPath)
	}

	// 关键：不带 O_TRUNC。续传时绝不能截断已有数据。
	f, err = os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, nil, false, fmt.Errorf("open part: %w", err)
	}
	if !resumed {
		if terr := f.Truncate(fm.Size); terr != nil {
			_ = f.Close()
			return nil, nil, false, fmt.Errorf("preallocate part: %w", terr)
		}
	}
	return f, bitmap, resumed, nil
}

// finishPart 校验并落定结果：SHA-256 匹配则把断点文件改名为正式文件，
// 不匹配则丢弃断点（内容已坏，保留只会让下次续传的"已完成块"全是错的）。
func finishPart(outputPath string, f *os.File, wantSHA string) error {
	part, metaPath := partPaths(outputPath)

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync part: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close part: %w", err)
	}

	if wantSHA != "" {
		got, err := hashFile(part)
		if err != nil {
			return fmt.Errorf("final sha256 verify: %w", err)
		}
		if got != wantSHA {
			removePart(outputPath)
			return fmt.Errorf("sha256 mismatch: got %s want %s（残片已丢弃，重下将从头开始）",
				short(got), short(wantSHA))
		}
	}

	// 先删 meta 再改名：若改名后崩溃，残留 meta 会在下次 preparePartFile 时
	// 因"文件长度不匹配"被判为不可续传而清理，不会误认为可续传。
	_ = os.Remove(metaPath)
	if err := os.Rename(part, outputPath); err != nil {
		return fmt.Errorf("rename part: %w", err)
	}
	return nil
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// hashFile 流式计算文件 SHA-256（十六进制小写）。
func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// partExists 报告是否存在可用于续传的断点（仅用于日志与进度展示）。
func partExists(outputPath string) bool {
	part, meta := partPaths(outputPath)
	if _, err := os.Stat(part); err != nil {
		return false
	}
	_, err := os.Stat(meta)
	return err == nil
}

// errPartBusy 同一输出路径已有下载在途。
var errPartBusy = errors.New("swarm: 同一输出路径已有下载在途")
