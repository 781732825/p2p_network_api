package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 空群组的共享必须在登记路径被拒绝：
// 早期实现静默接受，产生"shared 列表显示正在做种、但任何节点永远拉不到块"的
// 死状态（下载方无法派生握手密钥，做种方 authKeys 里也没有空串）。
func TestShareFileRejectsEmptyGroup(t *testing.T) {
	srv := startServer(t)
	n := newNode(t, srv, "seeder")
	defer n.Close()

	dir := t.TempDir()
	p := filepath.Join(dir, "x.bin")
	if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, g := range []string{"", "   ", "\t"} {
		err := n.ShareFile("http://example.invalid/x.bin", g, p)
		if err == nil {
			t.Fatalf("群组 %q 应被拒绝（空群组共享不可达）", g)
		}
		if !strings.Contains(err.Error(), "群组密钥不能为空") {
			t.Fatalf("群组 %q 的错误信息应说明原因，实际: %v", g, err)
		}
	}

	// 不应留下任何登记
	if got := len(n.SharedFiles()); got != 0 {
		t.Fatalf("被拒的共享不应进入注册表，实际 %d 条", got)
	}
}
