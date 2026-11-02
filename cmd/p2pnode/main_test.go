package main

import (
	"bufio"
	"strings"
	"testing"
	"time"
)

// TestParseExecSpec 覆盖 -exec 的解析规则：
// 分号分隔、去空白、丢弃空段、空串返回 nil（= 交互模式）。
func TestParseExecSpec(t *testing.T) {
	cases := []struct {
		spec string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{"\t\n", nil},
		{";", nil},
		{";;;", nil},
		{"help", []string{"help"}},
		{"connect 1 KEY", []string{"connect 1 KEY"}},
		{"connect 1 KEY; send hi", []string{"connect 1 KEY", "send hi"}},
		{"  connect 1 KEY ;  send hi  ", []string{"connect 1 KEY", "send hi"}},
		{"a;b;c", []string{"a", "b", "c"}},
		{"; a ;; b ;", []string{"a", "b"}},
		// 命令体内的空格必须保留（send 的文本内容含空格）
		{"send hello world; quit", []string{"send hello world", "quit"}},
	}
	for _, c := range cases {
		got := parseExecSpec(c.spec)
		if len(got) != len(c.want) {
			t.Errorf("parseExecSpec(%q) = %v, want %v", c.spec, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("parseExecSpec(%q)[%d] = %q, want %q", c.spec, i, got[i], c.want[i])
			}
		}
	}
}

// TestMakeCommandSourceExec 非交互模式：按序返回命令、用尽即结束、interactive=false。
func TestMakeCommandSourceExec(t *testing.T) {
	cmds := []string{"a", "b", "c"}
	next, interactive := makeCommandSource(bufio.NewScanner(strings.NewReader("")), cmds)

	if interactive {
		t.Fatal("-exec 模式下 interactive 必须为 false（否则会打印提示符并等 stdin）")
	}
	var got []string
	for {
		line, ok := next()
		if !ok {
			break
		}
		got = append(got, line)
	}
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("命令序列 = %v, want [a b c]", got)
	}
	// 耗尽后必须持续返回 ok=false，不能 panic 或重复返回最后一条
	for i := 0; i < 3; i++ {
		if line, ok := next(); ok || line != "" {
			t.Fatalf("耗尽后仍返回 (%q, %v)", line, ok)
		}
	}
}

// TestMakeCommandSourceInteractive 交互模式：逐行读 stdin、去空白、EOF 结束。
func TestMakeCommandSourceInteractive(t *testing.T) {
	sc := bufio.NewScanner(strings.NewReader("  connect 1 K  \n\n  send hi \n"))
	next, interactive := makeCommandSource(sc, nil)

	if !interactive {
		t.Fatal("无 -exec 时必须为交互模式")
	}
	var got []string
	for {
		line, ok := next()
		if !ok {
			break
		}
		got = append(got, line)
	}
	// 空行也要返回（主循环会跳过），这里断言去空白行为
	want := []string{"connect 1 K", "", "send hi"}
	if len(got) != len(want) {
		t.Fatalf("交互读取 = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// EOF 后持续结束
	if _, ok := next(); ok {
		t.Fatal("EOF 后应返回 false")
	}
}

// TestValidateFlags 启动参数校验必须拒绝越界值并接受边界值。
// 这段逻辑此前内联在 main 里直接 os.Exit(2)，无法测试。
func TestValidateFlags(t *testing.T) {
	type args struct {
		lossOut, lossIn float64
		delay           time.Duration
		keyLen          int
	}
	ok := []args{
		{0, 0, 0, 4},
		{0, 0, 0, 8},
		{0, 0, 0, 6},
		{0.5, 0.5, time.Second, 8},
		{1, 1, 0, 8}, // 丢包率边界 1 合法
		{0, 1, time.Hour, 5},
	}
	for _, a := range ok {
		if err := validateFlags(a.lossOut, a.lossIn, a.delay, a.keyLen); err != nil {
			t.Errorf("validateFlags(%+v) 应通过，实际: %v", a, err)
		}
	}

	bad := []args{
		{-0.1, 0, 0, 8},
		{1.1, 0, 0, 8},
		{0, -0.01, 0, 8},
		{0, 1.01, 0, 8},
		{0, 0, -time.Second, 8},
		{0, 0, 0, 3},
		{0, 0, 0, 9},
		{0, 0, 0, 0},
		// 多个非法时至少有错
		{-1, -1, -time.Hour, 100},
	}
	for _, a := range bad {
		if err := validateFlags(a.lossOut, a.lossIn, a.delay, a.keyLen); err == nil {
			t.Errorf("validateFlags(%+v) 应报错", a)
		}
	}
}

// TestValidateFlagsErrorMentionsFlag 错误必须指明是哪个参数，否则用户无法定位。
func TestValidateFlagsErrorMentionsFlag(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{validateFlags(-1, 0, 0, 8), "-loss-out"},
		{validateFlags(0, -1, 0, 8), "-loss-in"},
		{validateFlags(0, 0, -time.Second, 8), "-delay"},
		{validateFlags(0, 0, 0, 2), "-keylen"},
	}
	for _, c := range cases {
		if c.err == nil || !strings.Contains(c.err.Error(), c.want) {
			t.Errorf("错误 %v 应包含 %q", c.err, c.want)
		}
	}
}
