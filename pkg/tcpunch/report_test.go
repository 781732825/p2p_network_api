package tcpunch

import (
	"strings"
	"testing"
	"time"
)

// Report.String 是用户排障时唯一能看到的打洞结论，必须包含关键字段。
func TestReportStringContainsKeyFacts(t *testing.T) {
	start := time.Now()
	r := &Report{
		Start:     start,
		End:       start.Add(1500 * time.Millisecond),
		LocalPort: 4567,
		Remote:    []string{"1.2.3.4:5678", "5.6.7.8:9012"},
		Success:   true,
		Outcome:   "punch ok",
		Pairs: []PairStat{
			{Addr: "1.2.3.4:5678", Dials: 2, Accepted: true, DialedOK: true},
			{Addr: "5.6.7.8:9012", Dials: 2, Accepted: false, DialedOK: false},
		},
	}
	s := r.String()
	for _, want := range []string{"TCP打洞成功", "4567", "1.2.3.4:5678", "5.6.7.8:9012"} {
		if !strings.Contains(s, want) {
			t.Errorf("报告缺少 %q:\n%s", want, s)
		}
	}
	// 成功的对端要有标记，失败的不要
	if strings.Count(s, "✓") != 1 {
		t.Errorf("应只有 1 个成功标记，实际 %d:\n%s", strings.Count(s, "✓"), s)
	}
}

// 失败报告也要可读，且必须明确说"失败"。
func TestReportStringFailure(t *testing.T) {
	r := &Report{Start: time.Now(), End: time.Now(), Success: false, Outcome: "no pair"}
	s := r.String()
	if !strings.Contains(s, "失败") {
		t.Errorf("失败报告应含'失败':\n%s", s)
	}
	if !strings.Contains(s, "no pair") {
		t.Errorf("应含 outcome 原因:\n%s", s)
	}
}

// 没有任何候选地址时不得 panic（Remote 为 nil）。
func TestReportStringEmptyRemote(t *testing.T) {
	r := &Report{Start: time.Now(), End: time.Now()}
	_ = r.String() // 不 panic 即可
}

// parseHexPort 解析 /proc/net/tcp 的十六进制端口。
//
// 这是 Linux 端口占用诊断的解析入口：解析错了会把"端口被占"
// 误报成"端口空闲"，用户按错误的结论去排查。
func TestParseHexPort(t *testing.T) {
	cases := []struct {
		in   string
		port int
		ok   bool
	}{
		{"0:1F90", 8080, true}, // 1F90 = 8080
		{"0:0000", 0, true},
		{"0:FFFF", 65535, true},
		{"0:0050", 80, true},
		{"nocolon", 0, false},
		{"0:ZZZZ", 0, false}, // 非法十六进制
		{"0:", 0, false},     // 空端口
		{"", 0, false},
	}
	for _, c := range cases {
		port, ok := parseHexPort(c.in)
		if ok != c.ok {
			t.Errorf("parseHexPort(%q) ok=%v want %v", c.in, ok, c.ok)
			continue
		}
		if ok && port != c.port {
			t.Errorf("parseHexPort(%q)=%d want %d", c.in, port, c.port)
		}
	}
}

// dumpPortHolders 在无 /proc 的平台（Windows/macOS）必须返回空串而不是崩溃。
func TestDumpPortHoldersIsSafe(t *testing.T) {
	// 不关心内容，只要求不 panic 且不阻塞
	out := dumpPortHolders(8080)
	if out != "" && !strings.Contains(out, "端口占用快照") {
		t.Errorf("非空时应有标签: %q", out)
	}
}
