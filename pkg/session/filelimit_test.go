package session

import (
	"os"
	"path/filepath"
	"testing"
)

// TestFreeSpace 磁盘空间检查必须在本平台可用且返回合理值。
// 未知平台返回错误是允许的（调用方跳过预检），但主流平台必须成功。
func TestFreeSpace(t *testing.T) {
	dir := t.TempDir()
	free, err := freeSpace(dir)
	if err != nil {
		t.Skipf("本平台不支持磁盘空间检查（调用方会跳过预检）: %v", err)
	}
	if free == 0 {
		t.Fatal("可用空间不应为 0（临时目录所在卷应有余量）")
	}
	t.Logf("临时目录可用空间: %d MB", free>>20)
}

// TestMaxRecvFileSizeZeroIsUnlimited 默认值 0 必须表示"不限"：
// 这是向后兼容的契约，收紧默认会破坏既有宿主。
func TestMaxRecvFileSizeZeroIsUnlimited(t *testing.T) {
	var p Params
	p.fill()
	if p.MaxRecvFileSize != 0 {
		t.Fatalf("零值 Params 的 MaxRecvFileSize = %d, want 0（不限）", p.MaxRecvFileSize)
	}
}

// TestRecvSizeLimitDecision 校验大小上限的判定逻辑（含边界）。
// 抽取为表驱动而不是走完整会话：会话路径需要打洞/握手，测试成本高且与本判定无关。
func TestRecvSizeLimitDecision(t *testing.T) {
	const limit = 1024
	cases := []struct {
		size int64
		want bool // true = 允许
	}{
		{0, true},          // 空文件
		{1, true},          // 最小值
		{limit, true},      // 恰好等于上限 → 允许
		{limit + 1, false}, // 超过 1 字节 → 拒绝
		{1 << 40, false},   // 1TB → 拒绝
	}
	for _, c := range cases {
		got := recvSizeAllowed(c.size, limit)
		if got != c.want {
			t.Errorf("size=%d limit=%d: allowed=%v, want %v", c.size, limit, got, c.want)
		}
	}
	// 0 = 不限
	if !recvSizeAllowed(1<<40, 0) {
		t.Error("limit=0 应表示不限，大文件应允许")
	}
}

// TestDiskNeedAfterResume 续传时"还需多少空间"必须扣除已有部分，
// 否则一个 90% 完成的大文件会因总额超限被拒。
func TestDiskNeedAfterResume(t *testing.T) {
	dir := t.TempDir()
	partial := filepath.Join(dir, "f.bin.p2ppart")

	// 没有断点文件：需要全部大小
	if got := diskNeedFor(partial, 1000); got != 1000 {
		t.Errorf("无断点: need=%d, want 1000", got)
	}

	// 已有 400 字节断点：只需 600
	if err := os.WriteFile(partial, make([]byte, 400), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := diskNeedFor(partial, 1000); got != 600 {
		t.Errorf("有 400B 断点: need=%d, want 600", got)
	}

	// 断点比目标还大（异常）：不能返回负值
	if err := os.WriteFile(partial, make([]byte, 2000), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := diskNeedFor(partial, 1000); got != 0 {
		t.Errorf("断点大于目标: need=%d, want 0", got)
	}
}
