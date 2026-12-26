package api

import (
	"encoding/binary"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"p2p/pkg/natdisco"
	"p2p/pkg/session"
	"p2p/pkg/wire"
)

// Stats 返回全部活动会话的运行统计（框架级 API，供应用/CLI 呈现）。
func (n *Node) Stats() []session.SessionStats {
	n.sessMu.Lock()
	list := make([]*session.Session, 0, len(n.sessSet))
	for s := range n.sessSet {
		list = append(list, s)
	}
	n.sessMu.Unlock()
	out := make([]session.SessionStats, 0, len(list))
	for _, s := range list {
		out = append(out, s.Stats())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// StatsString 多会话统计的可读文本（分节 + 分隔线，无会话时返回提示）。
func (n *Node) StatsString() string {
	sts := n.Stats()
	if len(sts) == 0 {
		return "当前无活动会话"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "════ 会话统计：共 %d 个活动会话 ════\n", len(sts))
	for i, st := range sts {
		b.WriteString("\n")
		b.WriteString(st.String())
		if i < len(sts)-1 {
			b.WriteString("──────────────────────────────\n")
		}
	}
	return b.String()
}

// DiagReport 自检报告（框架级 API：连通性/NAT/打洞可行性）。
type DiagReport struct {
	ServerAddr    string          `json:"server"`
	ServerOK      bool            `json:"server_ok"`
	ServerRTTs    []time.Duration `json:"server_rtts_ms"` // 3 次探测往返耗时
	NATType       uint8           `json:"nat"`
	TCPObserveOK  bool            `json:"tcp_observe_ok"`
	TCPObserveRTT time.Duration   `json:"tcp_observe_rtt_ms"`
	Candidates    []string        `json:"candidates"`
	PunchAdvice   string          `json:"advice"`
	GeneratedAt   time.Time       `json:"at"`
}

func (r *DiagReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "P2P 自检报告  %s\n", r.GeneratedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "服务器: %s  连通: %v", r.ServerAddr, r.ServerOK)
	if len(r.ServerRTTs) > 0 {
		var sum time.Duration
		for _, d := range r.ServerRTTs {
			sum += d
		}
		fmt.Fprintf(&b, "  RTT min/avg: %s/%s",
			r.minRTT().Round(time.Millisecond), (sum / time.Duration(len(r.ServerRTTs))).Round(time.Millisecond))
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "NAT 类型: %s\n", wire.NATName(r.NATType))
	fmt.Fprintf(&b, "本机候选地址:\n")
	for _, c := range r.Candidates {
		fmt.Fprintf(&b, "  %s\n", c)
	}
	fmt.Fprintf(&b, "打洞可行性: %s\n", r.PunchAdvice)
	return b.String()
}

func (r *DiagReport) minRTT() time.Duration {
	var m time.Duration
	for i, d := range r.ServerRTTs {
		if i == 0 || d < m {
			m = d
		}
	}
	return m
}

// Diagnose 运行自检：服务器连通性（3 次探测取 RTT）、NAT 类型、打洞可行性评估。
// 不影响已建立的会话，可随时调用。
func (n *Node) Diagnose() *DiagReport {
	rep := &DiagReport{ServerAddr: n.cfg.Server, GeneratedAt: time.Now()}
	// 1. 服务器连通性与 RTT（3 次）
	rtts := make([]time.Duration, 0, 3)
	alive := 0
	for i := 0; i < 3; i++ {
		start := time.Now()
		if _, ok, err := n.sigc.NatTest(wire.NatSubNormal); err == nil && ok {
			alive++
			rtts = append(rtts, time.Since(start))
		}
		time.Sleep(200 * time.Millisecond)
	}
	rep.ServerRTTs = rtts
	rep.ServerOK = alive > 0
	// 1.5 TCP 回退可行性：拨服务器 TCP 观测端口（与 UDP 主端口同号）
	// 与 tcpObserve 一致：绑定本机 UDP 同号端口，写完身份后等服务器先发 FIN
	// （被动关闭），否则本端主动 Close 会让该端口进入 60s TIME_WAIT，导致
	// 后续 TCP 回退监听 EADDRINUSE（见 docs/08 §8）。
	tcpStart := time.Now()
	tcpDialer := net.Dialer{Timeout: 3 * time.Second}
	if la, ok := n.ep.LocalAddr().(*net.UDPAddr); ok && la.Port > 0 {
		tcpDialer.LocalAddr = &net.TCPAddr{Port: la.Port}
	}
	if conn, err := tcpDialer.Dial("tcp", n.cfg.Server); err == nil {
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], n.id.Load()) // 上报身份，顺带刷新本机 TCP 公网映射
		if _, err := conn.Write(buf[:]); err == nil {
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _ = conn.Read(make([]byte, 16)) // 读到 EOF 即服务器已关闭
			rep.TCPObserveOK = true
			rep.TCPObserveRTT = time.Since(tcpStart)
		}
		_ = conn.Close()
	}
	// 2. NAT 类型（复用已检测缓存，若从未检测过则现场再测一次）
	rep.NATType = n.natType
	if rep.NATType == wire.NATUnknown {
		rep.NATType = natdisco.DetectNAT(n.sigc, nil)
	}
	// 3. 候选地址
	port := 0
	if la, ok := n.ep.LocalAddr().(*net.UDPAddr); ok {
		port = la.Port
	}
	for _, c := range natdisco.LocalCandidates(port) {
		rep.Candidates = append(rep.Candidates, c.String())
	}
	// 4. 打洞可行性评估
	rep.PunchAdvice = punchAdvice(rep.NATType)
	return rep
}

func punchAdvice(nat uint8) string {
	switch nat {
	case wire.NATFullCone:
		return "极佳：全锥形 NAT 可与任意类型对端打洞成功"
	case wire.NATRestrictedCone:
		return "良好：可与全锥/受限锥对端打洞；对端为端口受限锥时大概率成功"
	case wire.NATPortRestricted:
		return "一般：可与全锥/受限锥/端口受限锥对端打洞；与对称 NAT 对端无法直连"
	case wire.NATSymmetric:
		return "受限：对称 NAT 仅能与全锥形对端直连；与其余类型对端打洞大概率失败"
	case wire.NATNone:
		return "极佳：无 NAT 直连网络，可与任意对端打洞"
	case wire.NATRestrictedOrFull:
		return "良好：地址受限锥或全锥形（需服务器配置第二 IP 细分），可与大多数对端打洞"
	default:
		return "未知：服务器探测未完成，请检查服务器连通性"
	}
}
