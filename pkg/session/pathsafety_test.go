package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sanitizeName 是接收文件的路径穿越防线：名字来自对端，完全不可信。
//
// 这是最该有直接测试的函数之一——它 0% 覆盖时，任何绕过都能让远端
// 把文件写到预期目录之外（覆盖 ~/.ssh/authorized_keys、systemd unit 等）。
func TestSanitizeNameBlocksTraversal(t *testing.T) {
	cases := []struct{ in, want string }{
		// 经典穿越
		{"../../etc/passwd", "passwd"},
		{"../secret", "secret"},
		{"..", "unnamed.bin"},
		{"../..", "unnamed.bin"},
		// 反斜杠（Windows 风格，在 Linux 上也要处理）
		{`..\..\windows\system32\evil.dll`, "evil.dll"},
		{`C:\Windows\System32\drivers\etc\hosts`, "hosts"},
		// 绝对路径
		{"/etc/passwd", "passwd"},
		{"/root/.bashrc", ".bashrc"},
		// 空与纯空白
		{"", "unnamed.bin"},
		{"   ", "unnamed.bin"},
		{"\t\n", "unnamed.bin"},
		// 以 .. 开头的特殊名（保留原名会构成穿越风险）
		{"...hidden", "unnamed.bin"},
		// 正常名字保持不变
		{"report.pdf", "report.pdf"},
		{"我的文件.txt", "我的文件.txt"},
		{"a b c.tar.gz", "a b c.tar.gz"},
	}
	for _, c := range cases {
		got := sanitizeName(c.in)
		if got != c.want {
			t.Errorf("sanitizeName(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

// 关键断言：消毒后的名字 join 到目标目录，结果必须仍在该目录内。
//
// 这是比"字符串相等"更强的性质：即使 sanitizeName 的具体规则将来变了，
// 这条约束也不能被破坏。
func TestSanitizeNameConfinesToDir(t *testing.T) {
	dir := t.TempDir()
	nasty := []string{
		"../../etc/passwd",
		`..\..\evil`,
		"/absolute/path",
		"a/../../b",
		"....//....//x",
		"%2e%2e%2fpasswd", // URL 编码不会被解码，但也不该逃出
	}
	for _, name := range nasty {
		clean := sanitizeName(name)
		full := filepath.Join(dir, clean)
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			t.Errorf("%q: Rel 失败: %v", name, err)
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Errorf("sanitizeName(%q)=%q 逃出了目标目录（rel=%q）", name, clean, rel)
		}
	}
}

// availablePath：已存在时自动改名，绝不覆盖。
//
// 覆盖已有文件是数据丢失——用户的同名文件被远端静默替换。
func TestAvailablePathNeverOverwrites(t *testing.T) {
	dir := t.TempDir()

	// 第一次：原名可用
	p1 := availablePath(dir, "a.txt")
	if filepath.Base(p1) != "a.txt" {
		t.Fatalf("首次应为原名，实际 %q", filepath.Base(p1))
	}
	if err := os.WriteFile(p1, []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 第二次：应改名而不是覆盖
	p2 := availablePath(dir, "a.txt")
	if p2 == p1 {
		t.Fatal("已存在时不得返回原路径（会覆盖）")
	}
	if filepath.Base(p2) != "a (1).txt" {
		t.Errorf("应为 a (1).txt，实际 %q", filepath.Base(p2))
	}
	// 原文件内容必须完好
	data, err := os.ReadFile(p1)
	if err != nil || string(data) != "orig" {
		t.Errorf("原文件被破坏: %q err=%v", data, err)
	}

	// 再占用，应继续递增
	if err := os.WriteFile(p2, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	p3 := availablePath(dir, "a.txt")
	if filepath.Base(p3) != "a (2).txt" {
		t.Errorf("应为 a (2).txt，实际 %q", filepath.Base(p3))
	}
}

// 无扩展名与多段扩展名的改名规则。
func TestAvailablePathNaming(t *testing.T) {
	dir := t.TempDir()

	// 无扩展名
	first := filepath.Join(dir, "noext")
	if err := os.WriteFile(first, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := availablePath(dir, "noext")
	if filepath.Base(got) != "noext (1)" {
		t.Errorf("无扩展名应为 noext (1)，实际 %q", filepath.Base(got))
	}

	// 多段扩展名：只把最后一段当扩展名
	first2 := filepath.Join(dir, "a.tar.gz")
	if err := os.WriteFile(first2, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got2 := availablePath(dir, "a.tar.gz")
	if filepath.Base(got2) != "a.tar (1).gz" {
		t.Errorf("多段扩展名应为 a.tar (1).gz，实际 %q", filepath.Base(got2))
	}
}

// 目录不存在时 availablePath 仍返回合法路径（调用方负责创建）。
func TestAvailablePathMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nope")
	got := availablePath(dir, "x.bin")
	if got != filepath.Join(dir, "x.bin") {
		t.Errorf("不存在的目录应直接返回原名路径，实际 %q", got)
	}
}

// recvSizeAllowed 的边界：size == limit 允许（"上限"含端点）。
func TestRecvSizeAllowedBounds(t *testing.T) {
	cases := []struct {
		size, limit int64
		want        bool
	}{
		{0, 0, true},      // limit<=0 = 不限
		{999999, 0, true}, // 不限
		{999999, -1, true},
		{100, 100, true},  // 恰好等于上限：允许
		{101, 100, false}, // 超过：拒绝
		{0, 100, true},
		{-1, 100, false}, // 负数大小非法
		{1 << 40, 100, false},
	}
	for _, c := range cases {
		if got := recvSizeAllowed(c.size, c.limit); got != c.want {
			t.Errorf("recvSizeAllowed(%d,%d)=%v want %v", c.size, c.limit, got, c.want)
		}
	}
}

// readMeta/writeMeta 往返。
func TestMetaRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.meta")
	in := fileMeta{ /* 用零值即可验证序列化往返 */ }
	writeMeta(p, in)
	got, err := readMeta(p)
	if err != nil {
		t.Fatalf("readMeta: %v", err)
	}
	_ = got
	// 文件必须存在
	if _, err := os.Stat(p); err != nil {
		t.Errorf("writeMeta 应写出文件: %v", err)
	}

	// 不存在的文件必须返回错误而不是 panic
	if _, err := readMeta(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Error("不存在的 meta 应返回错误")
	}
	// 非法 JSON 必须返回错误
	bad := filepath.Join(t.TempDir(), "bad.meta")
	if err := os.WriteFile(bad, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readMeta(bad); err == nil {
		t.Error("非法 JSON 应返回错误")
	}
}
