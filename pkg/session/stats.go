package session

import (
	"fmt"
	"strings"
	"time"

	"p2p/pkg/rudp"
)

// ChannelStat 单通道统计。
type ChannelStat struct {
	Channel uint16
	rudp.Stats
}

// SessionStats 会话统计快照（供 Node.Stats / 应用层 / CLI 呈现）。
type SessionStats struct {
	SessionID   uint32
	Remote      string
	Transport   string // udp / tcp（tcp 为打洞回退模式）
	Initiator   bool
	Started     time.Time
	Duration    time.Duration
	Channels    []ChannelStat
	BytesSent   uint64
	BytesRecv   uint64
	Retransmits uint64
}

func (st SessionStats) String() string {
	var b []byte
	app := func(f string, a ...any) { b = append(b, []byte(fmt.Sprintf(f+"\n", a...))...) }
	app("会话 #%d", st.SessionID)
	app("  对端     %s（%s，%s）", st.Remote, strings.ToUpper(st.Transport),
		map[bool]string{true: "本端发起", false: "对端连入"}[st.Initiator])
	app("  已持续   %s", st.Duration.Round(time.Second))
	app("  流量     发送 %.1f KB ｜ 接收 %.1f KB ｜ 重传 %d 帧",
		float64(st.BytesSent)/1024, float64(st.BytesRecv)/1024, st.Retransmits)
	for _, c := range st.Channels {
		app("  通道 %d   收 %d 帧 / 发 %d 帧", c.Channel, c.FramesRecv, c.FramesSent)
		app("    重传 %d ｜ 丢包率 %.1f%% ｜ SRTT %s ｜ RTO %s",
			c.Retransmits, c.LossRate*100, c.SRTT.Round(time.Microsecond), c.RTO.Round(time.Millisecond))
		app("    发送窗口 %d（在途 %d）｜ 对端窗口 %d", c.CWND, c.InFlight, c.PeerWnd)
	}
	return string(b)
}

// Stats 返回会话统计快照。
func (s *Session) Stats() SessionStats {
	s.connsMu.Lock()
	conns := make([]*rudp.Conn, 0, len(s.conns))
	for _, c := range s.conns {
		conns = append(conns, c)
	}
	s.connsMu.Unlock()
	out := SessionStats{
		SessionID: s.id,
		Remote:    s.remote.String(),
		Transport: s.mode,
		Initiator: s.initiator,
		Started:   s.startedAt,
	}
	for _, c := range conns {
		st := c.Stats()
		out.Channels = append(out.Channels, ChannelStat{Channel: c.Channel(), Stats: st})
		out.BytesSent += st.BytesSent
		out.BytesRecv += st.BytesRecv
		out.Retransmits += st.Retransmits
	}
	if !s.startedAt.IsZero() {
		out.Duration = time.Since(s.startedAt)
	}
	return out
}
