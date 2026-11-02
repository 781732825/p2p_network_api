package api

import (
	"strings"
	"testing"
	"time"

	"p2p/pkg/session"
	"p2p/pkg/wire"
)

// StatsString 的边界：无会话时必须给可读提示而不是空串。
// 它是 CLI `stats` 与人读诊断的唯一出口，返回空串会让人以为命令没生效。
func TestStatsStringNoSessions(t *testing.T) {
	srv := startServer(t)
	n := newNode(t, srv, "stats-empty")
	defer n.Close()

	if got := n.StatsString(); got != "当前无活动会话" {
		t.Fatalf("无会话提示不符: %q", got)
	}
	if sts := n.Stats(); len(sts) != 0 {
		t.Fatalf("应无会话，实际 %d 个", len(sts))
	}
}

// Stats 必须按 SessionID 排序：CLI 反复执行时输出顺序稳定，
// 否则用户会以为会话在跳变。
func TestStatsSortedAndMultiSection(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "stats-a")
	defer a.Close()
	b := newNode(t, srv, "stats-b")
	defer b.Close()

	sess, _, err := a.Connect(b.ID(), b.Key())
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "session established", func() bool {
		return len(a.Stats()) > 0
	})

	sts := a.Stats()
	for i := 1; i < len(sts); i++ {
		if sts[i-1].SessionID > sts[i].SessionID {
			t.Fatalf("Stats 未按 SessionID 排序: %d > %d", sts[i-1].SessionID, sts[i].SessionID)
		}
	}

	out := a.StatsString()
	if !strings.Contains(out, "会话统计") {
		t.Errorf("StatsString 缺少标题: %q", out)
	}
	if !strings.Contains(out, "会话 #") {
		t.Errorf("StatsString 缺少会话条目: %q", out)
	}
	_ = sess
}

// Diagnose 必须给出报告且字段自洽（不依赖会话）。
//
// 这是用户排查"为什么打洞失败"的第一入口；没有测试等于不保证它能跑通。
func TestDiagnoseReport(t *testing.T) {
	srv := startServer(t)
	n := newNode(t, srv, "diag")
	defer n.Close()

	rep := n.Diagnose()
	if rep == nil {
		t.Fatal("Diagnose 返回 nil")
	}
	if rep.ServerAddr != srv {
		t.Errorf("ServerAddr=%q want %q", rep.ServerAddr, srv)
	}
	if !rep.ServerOK {
		t.Error("本地服务器应连通（ServerOK 应为 true）")
	}
	if len(rep.ServerRTTs) == 0 {
		t.Error("应至少有一次 RTT 样本")
	}
	if rep.GeneratedAt.IsZero() {
		t.Error("GeneratedAt 未设置")
	}
	if rep.PunchAdvice == "" {
		t.Error("PunchAdvice 为空：用户看不到可行性结论")
	}

	txt := rep.String()
	for _, want := range []string{"P2P 自检报告", "服务器:", "NAT 类型:", "打洞可行性:"} {
		if !strings.Contains(txt, want) {
			t.Errorf("报告缺少 %q:\n%s", want, txt)
		}
	}
}

// 服务器不可达时 Diagnose 不得 panic，且要明确报告失败。
//
// 注意：StartNode 会在注册阶段就失败（服务器不可达），所以这里直接构造
// 一份"服务器已飘了"的报告，验证渲染与结论判定，而不是去起一个起不来的节点。
func TestDiagnoseUnreachableServer(t *testing.T) {
	rep := &DiagReport{
		ServerAddr:  "127.0.0.1:1",
		ServerOK:    false,
		NATType:     wire.NATUnknown,
		GeneratedAt: time.Now(),
	}
	rep.PunchAdvice = punchAdvice(rep.NATType)

	if rep.ServerOK {
		t.Error("应报告 ServerOK=false")
	}
	if rep.PunchAdvice == "" {
		t.Error("即使失败也要给建议文本")
	}
	txt := rep.String()
	for _, want := range []string{"连通: false", "未知"} {
		if !strings.Contains(txt, want) {
			t.Errorf("失败报告缺少 %q:\n%s", want, txt)
		}
	}
}

// punchAdvice 覆盖所有 NAT 类型，不允许漏掉某个枚举返回空串。
func TestPunchAdviceCoversAllNATTypes(t *testing.T) {
	types := []uint8{
		wire.NATNone, wire.NATFullCone, wire.NATRestrictedCone,
		wire.NATPortRestricted, wire.NATSymmetric,
		wire.NATRestrictedOrFull, wire.NATUnknown,
	}
	for _, ty := range types {
		adv := punchAdvice(ty)
		if strings.TrimSpace(adv) == "" {
			t.Errorf("NAT 类型 %d（%s）没有建议文本", ty, wire.NATName(ty))
		}
	}
	// 未知类型必须有可执行的下一步，而不是空话
	if !strings.Contains(punchAdvice(wire.NATUnknown), "服务器") {
		t.Error("未知类型的建议应指向检查服务器连通性")
	}
}

// minRTT 的边界：空切片、单值、乱序。
func TestDiagReportMinRTT(t *testing.T) {
	r := &DiagReport{}
	if got := r.minRTT(); got != 0 {
		t.Errorf("空 RTT 应为 0，实际 %v", got)
	}
	r.ServerRTTs = []time.Duration{30 * time.Millisecond}
	if got := r.minRTT(); got != 30*time.Millisecond {
		t.Errorf("单值应原样返回，实际 %v", got)
	}
	r.ServerRTTs = []time.Duration{50 * time.Millisecond, 12 * time.Millisecond, 40 * time.Millisecond}
	if got := r.minRTT(); got != 12*time.Millisecond {
		t.Errorf("应取最小值 12ms，实际 %v", got)
	}
}

// SessionStats.String 的字段完整性：CLI 靠它展示，缺字段会让人误判。
func TestSessionStatsStringFields(t *testing.T) {
	st := session.SessionStats{
		SessionID: 7, Remote: "1.2.3.4:5678", Transport: "udp",
		Initiator: true, Duration: 90 * time.Second,
		BytesSent: 2048, BytesRecv: 4096, Retransmits: 3,
	}
	out := st.String()
	for _, want := range []string{"#7", "1.2.3.4:5678", "UDP", "本端发起", "重传 3"} {
		if !strings.Contains(out, want) {
			t.Errorf("SessionStats.String 缺少 %q:\n%s", want, out)
		}
	}
}
