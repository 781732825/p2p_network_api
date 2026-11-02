package buildinfo

import (
	"p2p/pkg/wire"
	"runtime"
	"strings"
	"testing"
)

// TestDefaults 未注入时必须是 "dev"：
// 这是区分"官方发行版"与"本地临时构建"的唯一信号，不能被悄悄改成空串或伪版本。
func TestDefaults(t *testing.T) {
	if Version != "dev" {
		t.Errorf("默认 Version = %q, want \"dev\"（构建产物应显式用 -ldflags -X 注入）", Version)
	}
	if Commit != "" {
		t.Errorf("默认 Commit = %q, want 空（未注入时不该伪造提交号）", Commit)
	}
	if BuildTime != "" {
		t.Errorf("默认 BuildTime = %q, want 空", BuildTime)
	}
}

// TestStringMinimal 只注入版本时，可选字段必须自动省略（不留 ", ()" 之类的空壳）。
func TestStringMinimal(t *testing.T) {
	oldV, oldC, oldB := Version, Commit, BuildTime
	defer func() { Version, Commit, BuildTime = oldV, oldC, oldB }()

	Version, Commit, BuildTime = "dev", "", ""
	s := String()
	if !strings.HasPrefix(s, "p2p dev") {
		t.Errorf("String() = %q, 应以 \"p2p dev\" 开头", s)
	}
	if strings.Contains(s, "()") {
		t.Errorf("String() = %q, 未注入 Commit 时不应出现空括号", s)
	}
	if strings.Contains(s, "built") {
		t.Errorf("String() = %q, 未注入 BuildTime 时不应出现 built", s)
	}
	// 必须包含运行时与平台信息（排障时最关键的两个字段）
	if !strings.Contains(s, runtime.Version()) {
		t.Errorf("String() = %q, 缺少 Go 版本", s)
	}
	if !strings.Contains(s, runtime.GOOS) || !strings.Contains(s, runtime.GOARCH) {
		t.Errorf("String() = %q, 缺少平台信息", s)
	}
}

// TestStringFull 全部注入时格式固定，便于运维用正则/awk 解析。
func TestStringFull(t *testing.T) {
	oldV, oldC, oldB := Version, Commit, BuildTime
	defer func() { Version, Commit, BuildTime = oldV, oldC, oldB }()

	Version, Commit, BuildTime = "1.2.3", "abc1234", "2026-09-30T12:00:00Z"
	s := String()

	for _, want := range []string{"p2p 1.2.3", "(abc1234)", "built 2026-09-30T12:00:00Z"} {
		if !strings.Contains(s, want) {
			t.Errorf("String() = %q, 缺少 %q", s, want)
		}
	}
}

// TestStringOnlyCommit 只注入 Commit（无 BuildTime）时不能出现 "built"。
func TestStringOnlyCommit(t *testing.T) {
	oldV, oldC, oldB := Version, Commit, BuildTime
	defer func() { Version, Commit, BuildTime = oldV, oldC, oldB }()

	Version, Commit, BuildTime = "2.0.0", "deadbee", ""
	s := String()
	if !strings.Contains(s, "(deadbee)") {
		t.Errorf("String() = %q, 缺少提交号", s)
	}
	if strings.Contains(s, "built") {
		t.Errorf("String() = %q, 无 BuildTime 时不应出现 built", s)
	}
}

// TestProtocolVersionIsStable 协议版本变化意味着不兼容，必须是显式决定而非副作用。
//
// 它同时是三处「必须一致」的锚点：wire.ProtocolVersion（真源）、
// buildinfo.ProtocolVersion（别名）、cgo 的 p2p_version()。
// scripts/check-docs.py 会对三处做静态断言，这里是运行时的那一道。
func TestProtocolVersionIsStable(t *testing.T) {
	if wire.ProtocolVersion != 1 {
		t.Errorf("wire.ProtocolVersion = %d, want 1。"+
			"改它是不兼容变更：必须同步 CHANGELOG.md、docs/03 校验矩阵、"+
			"并重新评估建议的 min_api_version", wire.ProtocolVersion)
	}
	// 别名必须真的指向真源，而不是各自定义了一个 1。
	if ProtocolVersion != wire.ProtocolVersion {
		t.Errorf("buildinfo.ProtocolVersion=%d 与 wire.ProtocolVersion=%d 不一致："+
			"buildinfo 里应写 const ProtocolVersion = wire.ProtocolVersion",
			ProtocolVersion, wire.ProtocolVersion)
	}
	if wire.APIVersion != wire.ProtocolVersion {
		t.Errorf("wire.APIVersion=%d 与 ProtocolVersion=%d 不一致（APIVersion 是别名）",
			wire.APIVersion, wire.ProtocolVersion)
	}
}
