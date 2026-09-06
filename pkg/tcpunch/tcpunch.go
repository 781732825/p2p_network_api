// Package tcpunch 实现 TCP 打洞回退：
// 发起方（控制器角色）只负责拨号，应答方只负责监听——
// 应答方的 TCP 公网映射由其对服务器的观测拨号建立，发起方据此拨入。
// 角色分工保证两端收敛到同一条 TCP 连接，无需多连接决胜。
package tcpunch

import (
	"context"
	"fmt"
	"net"
	"strings"
	"syscall"
	"time"
)

const dialInterval = 400 * time.Millisecond

// PairStat 单个候选地址的连接尝试统计（诊断报告用）。
type PairStat struct {
	Addr     string
	Dials    int
	Accepted bool
	DialedOK bool
}

// Report TCP 打洞过程记录。
type Report struct {
	Start     time.Time
	End       time.Time
	LocalPort int
	Remote    []string
	Pairs     []PairStat
	Success   bool
	Outcome   string
}

func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "TCP打洞%s | 用时 %s | 本地端口 %d | 候选 %s\n",
		map[bool]string{true: "成功", false: "失败"}[r.Success],
		r.End.Sub(r.Start).Round(time.Millisecond), r.LocalPort,
		strings.Join(r.Remote, ", "))
	for _, p := range r.Pairs {
		mark := " "
		if p.Accepted || p.DialedOK {
			mark = "✓"
		}
		fmt.Fprintf(&b, "  %s %-26s 拨号 %d 接收 %v 拨通 %v\n", mark, p.Addr, p.Dials, p.Accepted, p.DialedOK)
	}
	fmt.Fprintf(&b, "  结论: %s", r.Outcome)
	return b.String()
}

func reuseAddr(network, address string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		setReuse(fd)
	})
}

// Listen 应答方：在本地打洞端口监听，接受发起方的第一条拨入连接。
func Listen(localPort int, timeout time.Duration, stop <-chan struct{}, logf func(string, ...any)) (net.Conn, *Report) {
	rep := &Report{Start: time.Now()}
	defer func() { rep.End = time.Now() }()

	lc := net.ListenConfig{Control: reuseAddr}
	// EADDRINUSE 短暂重试（共 ~2s）：同号端口的 TIME_WAIT/残留 socket 通常
	// 数秒内释放；正常情况下 tcpObserve 已保证本端口无 TIME_WAIT，此处兜底。
	var ln net.Listener
	var err error
	for i := 0; i < 10; i++ {
		ln, err = lc.Listen(nil, "tcp", fmt.Sprintf(":%d", localPort))
		if err == nil {
			break
		}
		select {
		case <-stopChan(stop):
			rep.Outcome = fmt.Sprintf("本地 TCP 监听失败: %v", err)
			return nil, rep
		case <-time.After(200 * time.Millisecond):
		}
	}
	if err != nil {
		rep.Outcome = fmt.Sprintf("本地 TCP 监听失败: %v", err)
		return nil, rep
	}
	defer ln.Close()
	if ta, ok := ln.Addr().(*net.TCPAddr); ok {
		rep.LocalPort = ta.Port
	}
	if logf != nil {
		logf("TCP 监听 :%d 等待发起方拨入 ...", rep.LocalPort)
	}

	resC := make(chan net.Conn)
	done := make(chan struct{})
	defer close(done)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case resC <- conn:
		case <-done:
			conn.Close()
		}
	}()

	select {
	case conn := <-resC:
		if conn == nil {
			rep.Outcome = "TCP 接收失败"
			return nil, rep
		}
		rep.Success = true
		rep.Outcome = fmt.Sprintf("TCP 通路建立（接受 %s）", conn.RemoteAddr())
		return conn, rep
	case <-stopChan(stop):
		rep.Outcome = "已取消"
		return nil, rep
	case <-time.After(timeout):
		rep.Outcome = "超时：未收到发起方的 TCP 拨入（对端 TCP 回退未启用，或 TCP 被过滤）"
		return nil, rep
	}
}

// Dial 发起方：向对端全部 TCP 候选地址轮询拨号，返回第一条建立的连接。
func Dial(remote []*net.TCPAddr, timeout time.Duration, stop <-chan struct{}, logf func(string, ...any)) (net.Conn, *Report) {
	rep := &Report{Start: time.Now()}
	defer func() { rep.End = time.Now() }()
	for _, a := range remote {
		rep.Remote = append(rep.Remote, a.String())
		rep.Pairs = append(rep.Pairs, PairStat{Addr: a.String()})
	}

	if len(remote) == 0 {
		rep.Outcome = "无 TCP 候选地址"
		return nil, rep
	}
	if timeout <= 0 {
		timeout = time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		for _, a := range remote {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				rep.Outcome = "超时：所有 TCP 候选均未打通（对端 TCP 回退未就绪，或 TCP 被过滤）"
				return nil, rep
			}
			dialTimeout := minDuration(2*time.Second, remaining)
			dialer := net.Dialer{Timeout: dialTimeout}
			ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
			if stop != nil {
				go func() {
					select {
					case <-stop:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			conn, err := dialer.DialContext(ctx, "tcp", a.String())
			cancel()
			if p := findPair(rep, a.String()); p != nil {
				p.Dials++
				if err == nil {
					p.DialedOK = true
				}
			}
			if err == nil {
				rep.Success = true
				rep.Outcome = fmt.Sprintf("TCP 通路建立（dial %s）", a.String())
				if logf != nil {
					logf("TCP 打洞成功（dial %s）", a.String())
				}
				return conn, rep
			}
			select {
			case <-stopChan(stop):
				rep.Outcome = "已取消"
				return nil, rep
			default:
			}
		}
		select {
		case <-stopChan(stop):
			rep.Outcome = "已取消"
			return nil, rep
		case <-time.After(dialInterval):
		case <-time.After(time.Until(deadline)):
			rep.Outcome = "超时：所有 TCP 候选均未打通（对端 TCP 回退未就绪，或 TCP 被过滤）"
			return nil, rep
		}
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func stopChan(stop <-chan struct{}) <-chan struct{} { return stop }

func findPair(rep *Report, addr string) *PairStat {
	for i := range rep.Pairs {
		if rep.Pairs[i].Addr == addr {
			return &rep.Pairs[i]
		}
	}
	return nil
}
