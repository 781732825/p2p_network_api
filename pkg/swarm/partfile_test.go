package swarm

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestPartFileResume 验证断点续传的核心不变量：
//   - 未完成的下载落在 .p2ppart，正式文件不存在（不会"假装完整"）
//   - 位图能落盘并在下次打开时恢复
//   - 内容参数（fileKey/size/chunkSize/total）不匹配时拒绝续传并清理
func TestPartFileResume(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "big.bin")

	content := make([]byte, 1024*1024)
	for i := range content {
		content[i] = byte(i * 7)
	}
	sum := sha256.Sum256(content)
	fk := hex.EncodeToString(sum[:])

	meta := partMeta{
		FileKey: fk, Size: int64(len(content)), ChunkSize: 256 * 1024,
		Total: 4, SHA256: fk,
	}

	// 1) 初次打开：从头开始，预分配到目标大小
	f, bitmap, resumed, err := preparePartFile(out, meta)
	if err != nil {
		t.Fatalf("preparePartFile: %v", err)
	}
	if resumed {
		t.Fatal("首次下载不应报告 resumed=true")
	}
	if got := CountBitmapBits(bitmap); got != 0 {
		t.Fatalf("初始位图应为空，实际已置位 %d 块", got)
	}
	if fi, err := f.Stat(); err != nil || fi.Size() != int64(len(content)) {
		t.Fatalf("预分配大小 = %v (err=%v)，want %d", fi.Size(), err, len(content))
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("下载未完成时正式文件不应存在（会伪装成完整文件）")
	}

	// 2) 写入前两个块并落盘位图（模拟下载中途退出）
	if _, err := f.WriteAt(content[0:256*1024], 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(content[256*1024:512*1024], 256*1024); err != nil {
		t.Fatal(err)
	}
	bitmap = SetBitmapBit(bitmap, 0)
	bitmap = SetBitmapBit(bitmap, 1)
	meta.Bitmap = append([]byte(nil), bitmap...)
	_, metaPath := partPaths(out)
	savePartMeta(metaPath, meta)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// 3) 重新打开：应恢复 2 个已完成块与已有数据
	f2, bitmap2, resumed2, err := preparePartFile(out, meta)
	if err != nil {
		t.Fatalf("preparePartFile(resume): %v", err)
	}
	defer func() { _ = f2.Close() }()
	if !resumed2 {
		t.Fatal("应识别出可续传的断点")
	}
	if got := CountBitmapBits(bitmap2); got != 2 {
		t.Fatalf("恢复的已完成块数 = %d, want 2", got)
	}
	for _, idx := range []int{0, 1} {
		if !GetBitmapBit(bitmap2, idx) {
			t.Fatalf("块 %d 应标记为已完成", idx)
		}
	}
	// 已有数据必须保留（不是被截断重来）
	got := make([]byte, 256*1024)
	if _, err := f2.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got[:16]) != hex.EncodeToString(content[:16]) {
		t.Fatal("续传时已有数据被破坏")
	}

	// 4) 内容参数不匹配 → 拒绝续传（防止把别的文件的数据当成自己的）
	other := meta
	other.FileKey = hex.EncodeToString(make([]byte, 32))
	if prev := loadPartMeta(metaPath, other); prev != nil {
		t.Fatal("fileKey 不匹配时不应允许续传")
	}
	other2 := meta
	other2.ChunkSize = 128 * 1024
	if prev := loadPartMeta(metaPath, other2); prev != nil {
		t.Fatal("chunkSize 不匹配时不应允许续传")
	}
}

// TestPartFileCommit 验证成功路径：校验通过后改名为正式文件、清理断点元数据。
func TestPartFileCommit(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "done.bin")

	content := []byte("hello p2p swarm resume")
	sum := sha256.Sum256(content)
	fk := hex.EncodeToString(sum[:])

	meta := partMeta{FileKey: fk, Size: int64(len(content)), ChunkSize: 1024, Total: 1, SHA256: fk}
	f, _, _, err := preparePartFile(out, meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(content, 0); err != nil {
		t.Fatal(err)
	}

	if err := finishPart(out, f, fk); err != nil {
		t.Fatalf("finishPart: %v", err)
	}

	// 正式文件存在且内容正确
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("正式文件不存在: %v", err)
	}
	if string(got) != string(content) {
		t.Fatalf("内容 = %q, want %q", got, content)
	}
	// 断点文件与元数据都已清理
	part, mp := partPaths(out)
	if _, err := os.Stat(part); err == nil {
		t.Error(".p2ppart 应已改名，不应残留")
	}
	if _, err := os.Stat(mp); err == nil {
		t.Error(".p2ppart.meta 应已删除")
	}
	// 没有 .tmp 残留
	if _, err := os.Stat(mp + ".tmp"); err == nil {
		t.Error("meta 临时文件残留")
	}
}

// TestPartFileHashMismatchDiscards 内容校验失败必须丢弃残片：
// 保留会让下次续传的"已完成块"全是错的，最终永远无法成功。
func TestPartFileHashMismatchDiscards(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "bad.bin")

	content := []byte("actual content")
	wrong := hex.EncodeToString(make([]byte, 32))

	meta := partMeta{FileKey: wrong, Size: int64(len(content)), ChunkSize: 1024, Total: 1}
	f, _, _, err := preparePartFile(out, meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(content, 0); err != nil {
		t.Fatal(err)
	}

	if err := finishPart(out, f, wrong); err == nil {
		t.Fatal("哈希不匹配时应返回错误")
	}
	part, mp := partPaths(out)
	if _, err := os.Stat(part); err == nil {
		t.Error("哈希不匹配后应丢弃 .p2ppart（否则下次续传必然再失败）")
	}
	if _, err := os.Stat(mp); err == nil {
		t.Error("哈希不匹配后应删除 meta")
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("哈希不匹配时不应生成正式文件")
	}
}

// TestPartBusy 同一输出路径的并发下载必须被拒（否则互相覆盖导致双双失败）。
func TestPartBusy(t *testing.T) {
	out := filepath.Join(t.TempDir(), "same.bin")
	if !acquirePart(out) {
		t.Fatal("首次占用应成功")
	}
	if acquirePart(out) {
		t.Fatal("同一路径二次占用应失败")
	}
	releasePart(out)
	if !acquirePart(out) {
		t.Fatal("释放后应能再次占用")
	}
	releasePart(out)
}

// TestPreparePartFileDiscardsStaleMeta 元数据存在但文件长度不符（例如被外部截断）
// 时必须丢弃旧断点，而不是按错误偏移续写。
func TestPreparePartFileDiscardsStaleMeta(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "stale.bin")
	meta := partMeta{FileKey: "k", Size: 4096, ChunkSize: 1024, Total: 4}

	f, _, _, err := preparePartFile(out, meta)
	if err != nil {
		t.Fatal(err)
	}
	bitmap := make([]byte, 1)
	bitmap = SetBitmapBit(bitmap, 0)
	meta.Bitmap = bitmap
	_, mp := partPaths(out)
	savePartMeta(mp, meta)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// 外部把文件截短 → 长度与 meta.Size 不符
	part, _ := partPaths(out)
	if err := os.Truncate(part, 100); err != nil {
		t.Fatal(err)
	}

	f3, bm2, resumed, err := preparePartFile(out, meta)
	if err != nil {
		t.Fatal(err)
	}
	_ = f3.Close() // Windows：不关闭会独占文件，TempDir 清理失败
	if resumed {
		t.Fatal("文件长度与 meta 不符时应放弃续传")
	}
	if CountBitmapBits(bm2) != 0 {
		t.Fatal("放弃续传时位图必须清空")
	}
}

// TestPartMetaAtomic 落盘必须是"要么旧要么新"：不留下半截 JSON。
func TestPartMetaAtomic(t *testing.T) {
	dir := t.TempDir()
	_, mp := partPaths(filepath.Join(dir, "a.bin"))
	// Bitmap 长度必须等于 (Total+7)/8，否则 loadPartMeta 会判为不可续传
	m := partMeta{FileKey: "abc", Size: 10, ChunkSize: 1, Total: 10,
		Bitmap: make([]byte, 2), UpdatedAt: time.Now()}
	savePartMeta(mp, m)

	got := loadPartMeta(mp, m)
	if got == nil {
		t.Fatal("刚写入的 meta 应可读回")
	}
	if _, err := os.Stat(mp + ".tmp"); err == nil {
		t.Fatal("rename 后不应残留 .tmp")
	}
}
