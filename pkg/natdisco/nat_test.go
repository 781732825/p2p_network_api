package natdisco

import (
	"strings"
	"testing"

	"p2p/pkg/wire"
)

// fakeSignaling 可编程的 NAT 探测应答，覆盖 DetectNAT 全决策表。
type fakeSignaling struct {
	responses map[byte]struct {
		mapped string
		ok     bool
		err    error
	}
	secondIP  string
	hasSecond bool
}

func (f *fakeSignaling) NatTest(sub byte) (string, bool, error) {
	r, exist := f.responses[sub]
	if !exist {
		return "", false, nil
	}
	return r.mapped, r.ok, r.err
}

func (f *fakeSignaling) ServerSecondIP() (string, bool) { return f.secondIP, f.hasSecond }

// 回归：DetectNAT（RFC3489 式判定）此前零测试触达。
func TestDetectNATDecisionTable(t *testing.T) {
	cases := []struct {
		name string
		fake *fakeSignaling
		want uint8
	}{
		{
			name: "主端口探测失败=未知",
			fake: &fakeSignaling{responses: map[byte]struct {
				mapped string
				ok     bool
				err    error
			}{wire.NatSubNormal: {ok: false}}},
			want: wire.NATUnknown,
		},
		{
			name: "私网映射=无NAT直连",
			fake: &fakeSignaling{responses: map[byte]struct {
				mapped string
				ok     bool
				err    error
			}{wire.NatSubNormal: {mapped: "192.168.1.5:1000", ok: true}}},
			want: wire.NATNone,
		},
		{
			name: "映射随目标端口变化=对称NAT",
			fake: &fakeSignaling{responses: map[byte]struct {
				mapped string
				ok     bool
				err    error
			}{
				wire.NatSubNormal:       {mapped: "1.2.3.4:1000", ok: true},
				wire.NatSubAltPortProbe: {mapped: "1.2.3.4:5555", ok: true},
			}},
			want: wire.NATSymmetric,
		},
		{
			name: "副端口探测被过滤=端口受限锥",
			fake: &fakeSignaling{responses: map[byte]struct {
				mapped string
				ok     bool
				err    error
			}{
				wire.NatSubNormal:       {mapped: "1.2.3.4:1000", ok: true},
				wire.NatSubAltPortProbe: {mapped: "1.2.3.4:1000", ok: true},
				wire.NatSubAltPort:      {mapped: "1.2.3.4:1000", ok: false},
			}},
			want: wire.NATPortRestricted,
		},
		{
			name: "无第二IP=受限/全锥不可细分",
			fake: &fakeSignaling{responses: map[byte]struct {
				mapped string
				ok     bool
				err    error
			}{
				wire.NatSubNormal:  {mapped: "1.2.3.4:1000", ok: true},
				wire.NatSubAltPort: {mapped: "1.2.3.4:1000", ok: true},
			}},
			want: wire.NATRestrictedOrFull,
		},
		{
			name: "第二IP可达=全锥",
			fake: &fakeSignaling{
				responses: map[byte]struct {
					mapped string
					ok     bool
					err    error
				}{
					wire.NatSubNormal:  {mapped: "1.2.3.4:1000", ok: true},
					wire.NatSubAltPort: {mapped: "1.2.3.4:1000", ok: true},
					wire.NatSubAltIP:   {mapped: "1.2.3.4:1000", ok: true},
				},
				secondIP: "5.6.7.8", hasSecond: true,
			},
			want: wire.NATFullCone,
		},
		{
			name: "第二IP被过滤=地址受限锥",
			fake: &fakeSignaling{
				responses: map[byte]struct {
					mapped string
					ok     bool
					err    error
				}{
					wire.NatSubNormal:  {mapped: "1.2.3.4:1000", ok: true},
					wire.NatSubAltPort: {mapped: "1.2.3.4:1000", ok: true},
					wire.NatSubAltIP:   {mapped: "1.2.3.4:1000", ok: false},
				},
				secondIP: "5.6.7.8", hasSecond: true,
			},
			want: wire.NATRestrictedCone,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectNAT(tc.fake, nil); got != tc.want {
				t.Fatalf("DetectNAT = %d, want %d", got, tc.want)
			}
		})
	}
}

// verdict：双方/单方对称 NAT 与零收包场景的结论文案应各自成立。
func TestPuncherVerdictSymmetricCombos(t *testing.T) {
	cases := []struct {
		myNAT, peerNAT uint8
		contains       string
	}{
		{wire.NATSymmetric, wire.NATSymmetric, "双方均为对称NAT"},
		{wire.NATSymmetric, wire.NATFullCone, "本端为对称NAT"},
		{wire.NATFullCone, wire.NATSymmetric, "对端为对称NAT"},
		{wire.NATFullCone, wire.NATFullCone, "未收到任何对端探测"},
	}
	for _, tc := range cases {
		p := &Puncher{myNAT: tc.myNAT, peerNAT: tc.peerNAT}
		got := p.verdict(nil)
		if !strings.Contains(got, tc.contains) {
			t.Fatalf("verdict(my=%d peer=%d) = %q, want contains %q", tc.myNAT, tc.peerNAT, got, tc.contains)
		}
	}
	// 有收包但未确认：宽限期文案
	p := &Puncher{recv: 3}
	if got := p.verdict(nil); !strings.Contains(got, "未完成确认") {
		t.Fatalf("verdict(recv>0, nil) = %q", got)
	}
}
