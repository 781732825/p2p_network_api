// Package natdisco 实现：本地候选地址收集、NAT 类型检测（配合自建服务器的
// 双端口/双 IP 探测）、UDP 打洞与打洞失败诊断报告。
package natdisco

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

// ---------- 候选地址 ----------

// LocalCandidates 收集本机双栈地址（IPv4 + IPv6 全局/ULA，含回环），端口用主 socket 的端口。
// 返回按打洞优先级排序：回环 < 局域网 < IPv6 全球 < IPv4 公网。
func LocalCandidates(port int) []net.UDPAddr {
	var out []net.UDPAddr
	seen := map[string]bool{}
	add := func(ip net.IP) {
		if ip == nil {
			return
		}
		// IPv4 原样；IPv6 取全局单播/ULA（跳过链路本地，其打洞需 zone 语义）
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		} else if ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return
		} else {
			ip = ip.To16()
			if ip == nil {
				return
			}
		}
		key := ip.String()
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, net.UDPAddr{IP: ip, Port: port})
	}
	add(net.IPv4(127, 0, 0, 1))
	add(net.IPv6loopback)
	if ifaces, err := net.Interfaces(); err == nil {
		for _, ifc := range ifaces {
			if ifc.Flags&net.FlagUp == 0 {
				continue
			}
			ads, err := ifc.Addrs()
			if err != nil {
				continue
			}
			for _, a := range ads {
				if ipn, ok := a.(*net.IPNet); ok {
					add(ipn.IP)
				} else if ip, ok := a.(*net.IPAddr); ok {
					add(ip.IP)
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return CandPriority(out[i].IP) < CandPriority(out[j].IP)
	})
	return out
}

// candPriority 候选优先级：数值越小越优先。
// 回环(0) < 局域网(1) < IPv6 全球(2) < IPv4 公网(3)。
// 打洞向全部候选并发进行，首个认证通过者胜出；排序只影响同优先级时的顺序。
func CandPriority(ip net.IP) int {
	if ip.IsLoopback() {
		return 0
	}
	if wire.IsLanIP(ip) {
		return 1
	}
	if ip.To4() == nil {
		return 2 // IPv6 全球
	}
	return 3 // IPv4 公网
}

// ---------- NAT 类型检测 ----------

// SignalingAPI 是 NAT 检测需要的最小信令接口。
type SignalingAPI interface {
	// NatTest 发一个 NAT 探测。返回 (服务器观测到的映射地址, 是否收到应答, 错误)。
	// ok=false 表示应答被 NAT/防火墙过滤或超时——这正是检测信号之一。
	NatTest(sub byte) (mapped string, ok bool, err error)
	// ServerSecondIP 返回服务器第二 IP（未配置则 ok=false）。
	ServerSecondIP() (string, bool)
}

// DetectNAT 用 RFC3489 式行为测试判定 NAT 类型。
func DetectNAT(api SignalingAPI, logf func(string, ...any)) uint8 {
	say := func(f string, a ...any) {
		if logf != nil {
			logf(f, a...)
		}
	}
	m1, ok1, err1 := api.NatTest(wire.NatSubNormal)
	if err1 != nil || !ok1 {
		say("[NAT] 主端口探测失败: %v", err1)
		return wire.NATUnknown
	}
	// 服务器看到的是私网/回环/畸形地址 ⇒ 与服务器同网直连，无 NAT 参与
	// （Windows 对回环 UDP 可能报出 0.0.0.1 这类源地址，一并视为直连）
	if host, _, err := net.SplitHostPort(m1); err == nil {
		if ip := net.ParseIP(host); ip != nil {
			direct := false
			if v4 := ip.To4(); v4 != nil {
				direct = ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || v4[0] == 0
			} else {
				direct = ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
			}
			if direct {
				return wire.NATNone
			}
		}
	}
	m3, ok3, _ := api.NatTest(wire.NatSubAltPortProbe)
	if ok3 && m1 != m3 {
		say("[NAT] 映射地址随目标端口变化 (%s -> %s)", m1, m3)
		return wire.NATSymmetric
	}
	_, okAltPort, _ := api.NatTest(wire.NatSubAltPort)
	if !okAltPort {
		return wire.NATPortRestricted
	}
	ip2, has := api.ServerSecondIP()
	if !has {
		say("[NAT] 服务器未配置第二IP，全锥/受限锥无法细分")
		return wire.NATRestrictedOrFull
	}
	_, okAltIP, _ := api.NatTest(wire.NatSubAltIP)
	_ = ip2
	if okAltIP {
		return wire.NATFullCone
	}
	return wire.NATRestrictedCone
}

// ---------- 打洞 ----------

const (
	punchInterval  = 250 * time.Millisecond
	punchDuration  = 12 * time.Second
	punchGraceTime = 800 * time.Millisecond
)

// PairStat 单个远端候选地址的探测统计。
type PairStat struct {
	Addr      string
	Sent      int
	Recv      int
	Confirmed bool
	FirstRecv time.Time
}

// Report 打洞过程与失败原因的完整记录。
type Report struct {
	Start    time.Time
	End      time.Time
	MyNAT    uint8
	PeerNAT  uint8
	Local    []string
	Remote   []string
	Sent     int
	Recv     int
	Pairs    []PairStat
	Success  bool
	Outcome  string
	Verified bool // 结果是否经过 KEY 认证（True=探测包认证通过）
}

func (r *Report) Duration() time.Duration { return r.End.Sub(r.Start) }

// String 输出人类可读的中文诊断报告。
func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "打洞%s | 用时 %s\n", map[bool]string{true: "成功", false: "失败"}[r.Success], r.Duration().Round(time.Millisecond))
	fmt.Fprintf(&b, "  本端NAT: %s\n", wire.NATName(r.MyNAT))
	fmt.Fprintf(&b, "  对端NAT: %s\n", wire.NATName(r.PeerNAT))
	fmt.Fprintf(&b, "  本端候选: %s\n", strings.Join(r.Local, ", "))
	fmt.Fprintf(&b, "  对端候选: %s\n", joinOrEmpty(r.Remote))
	fmt.Fprintf(&b, "  共发送探测 %d 个，收到(已认证) %d 个\n", r.Sent, r.Recv)
	if len(r.Pairs) > 0 {
		fmt.Fprintf(&b, "  逐地址统计:\n")
		for _, p := range r.Pairs {
			mark := " "
			if p.Confirmed {
				mark = "✓"
			}
			fmt.Fprintf(&b, "    %s %-24s 发 %d 收 %d\n", mark, p.Addr, p.Sent, p.Recv)
		}
	}
	fmt.Fprintf(&b, "  结论: %s", r.Outcome)
	return b.String()
}

// Puncher 执行一次打洞会话（对称：双方跑同一份逻辑）。
type Puncher struct {
	ep        PunchEndpoint
	punchKey  []byte
	remote    []net.UDPAddr
	timeout   time.Duration
	myNAT     uint8
	peerNAT   uint8
	startedAt time.Time

	mu        sync.Mutex
	pairs     map[string]*PairStat
	sent      int
	recv      int
	confirmed net.Addr
	confirmC  chan net.Addr
	local     []string
	lastReply map[string]time.Time
	handlerID int
	stopOnce  sync.Once
	stop      chan struct{}
}

// PunchEndpoint 是打洞需要的端点能力。
type PunchEndpoint interface {
	WriteTo(b []byte, addr net.Addr) error
	AddPunchHandler(f func(nonce, tag []byte, addr net.Addr)) int
	RemovePunchHandler(id int)
	LocalAddr() net.Addr
}

// Start 开始打洞：向全部候选地址周期发送认证探测，并监听/应答对端探测。
func Start(ep PunchEndpoint, punchKey []byte, remote []net.UDPAddr, myNAT, peerNAT uint8, timeout time.Duration) *Puncher {
	if timeout <= 0 {
		timeout = punchDuration
	}
	p := &Puncher{
		ep:        ep,
		punchKey:  punchKey,
		remote:    remote,
		timeout:   timeout,
		myNAT:     myNAT,
		peerNAT:   peerNAT,
		startedAt: time.Now(),
		pairs:     make(map[string]*PairStat),
		confirmC:  make(chan net.Addr, 1),
		stop:      make(chan struct{}),
	}
	for _, a := range remote {
		p.pairs[a.String()] = &PairStat{Addr: a.String()}
	}
	if la, ok := ep.LocalAddr().(*net.UDPAddr); ok {
		for _, c := range LocalCandidates(la.Port) {
			p.local = append(p.local, c.String())
		}
	}
	p.lastReply = make(map[string]time.Time)
	p.handlerID = ep.AddPunchHandler(p.handlePunch)
	if len(remote) == 0 {
		p.stopOnce.Do(func() { close(p.stop) })
	}
	go p.loop()
	return p
}

func (p *Puncher) sendOne(addr net.Addr) bool {
	nonce := secure.RandomBytes(secure.PunchNonce)
	tag := secure.PunchTag(p.punchKey, nonce)
	pkt := make([]byte, 0, wire.HeaderSz+secure.PunchNonce+secure.TagSize)
	pkt = pkt[:wire.HeaderSz]
	wire.PutHeader(pkt, wire.TypePunch)
	pkt = append(pkt, nonce...)
	pkt = append(pkt, tag...)
	if err := p.ep.WriteTo(pkt, addr); err != nil {
		return false
	}
	p.mu.Lock()
	p.sent++
	if ps, ok := p.pairs[addr.String()]; ok {
		ps.Sent++
	}
	p.mu.Unlock()
	return true
}

func (p *Puncher) handlePunch(nonce, tag []byte, addr net.Addr) {
	if !secure.VerifyPunch(p.punchKey, nonce, tag) {
		return // 未经 KEY 认证的探测：忽略
	}
	p.mu.Lock()
	p.recv++
	ps, ok := p.pairs[addr.String()]
	if !ok {
		ps = &PairStat{Addr: addr.String()}
		p.pairs[addr.String()] = ps
	}
	ps.Recv++
	first := ps.FirstRecv.IsZero()
	if first {
		ps.FirstRecv = time.Now()
	}
	if p.confirmed == nil {
		p.confirmed = addr
		ps.Confirmed = true
	}
	p.mu.Unlock()
	// 首个认证探测需要回一个受控确认，帮助单向过滤的 NAT 完成映射。
	// 之后仅按地址限速，避免双方形成回声风暴。
	reply := false
	p.mu.Lock()
	if t, ok := p.lastReply[addr.String()]; !ok || time.Since(t) >= 200*time.Millisecond {
		p.lastReply[addr.String()] = time.Now()
		reply = true
	}
	p.mu.Unlock()
	if reply {
		p.sendOne(addr)
	}
	if first {
		select {
		case p.confirmC <- addr:
		default:
		}
	}
}

func (p *Puncher) loop() {
	t := time.NewTicker(punchInterval)
	defer t.Stop()
	deadline := time.After(p.timeout)
	for {
		p.mu.Lock()
		confirmed := p.confirmed
		p.mu.Unlock()
		if confirmed != nil {
			// 已确认：再对确认地址多发一小段时间，保证对端也确认
			for i := 0; i < 4; i++ {
				p.sendOne(confirmed)
				select {
				case <-time.After(200 * time.Millisecond):
				case <-p.stop:
					return
				}
			}
			p.stopOnce.Do(func() { close(p.stop) })
			return
		}
		for i := range p.remote {
			p.sendOne(&p.remote[i])
		}
		select {
		case <-t.C:
		case <-deadline:
			p.stopOnce.Do(func() { close(p.stop) })
			return
		case <-p.stop:
			return
		}
	}
}

// Stop 提前终止打洞循环并注销探测处理器。
func (p *Puncher) Stop() {
	p.stopOnce.Do(func() { close(p.stop) })
	p.ep.RemovePunchHandler(p.handlerID)
}

// Wait 阻塞直至确认通路、超时或失败，返回结果与完整报告。
func (p *Puncher) Wait() (net.Addr, *Report) {
	var confirmed net.Addr
	select {
	case confirmed = <-p.confirmC:
	case <-p.stop:
	case <-time.After(p.timeout + 2*time.Second):
	}
	time.Sleep(50 * time.Millisecond) // 让 grace 阶段统计落盘
	p.mu.Lock()
	if p.confirmed != nil {
		confirmed = p.confirmed
	}
	sent, recv := p.sent, p.recv
	p.mu.Unlock()
	r := &Report{
		Start:    p.startedAt,
		End:      time.Now(),
		MyNAT:    p.myNAT,
		PeerNAT:  p.peerNAT,
		Pairs:    p.snapshotPairs(),
		Success:  confirmed != nil,
		Verified: recv > 0,
	}
	r.Local = p.local
	r.Remote = p.remoteAddrs()
	r.Sent = sent
	r.Recv = recv
	r.Outcome = p.verdict(confirmed)
	return confirmed, r
}

func (p *Puncher) snapshotPairs() []PairStat {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]PairStat, 0, len(p.pairs))
	for _, ps := range p.pairs {
		out = append(out, *ps)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}

func (p *Puncher) remoteAddrs() []string {
	out := make([]string, 0, len(p.remote))
	for _, a := range p.remote {
		out = append(out, a.String())
	}
	return out
}

func joinOrEmpty(ss []string) string {
	if len(ss) == 0 {
		return "(空)"
	}
	return strings.Join(ss, ", ")
}

func (p *Puncher) verdict(confirmed net.Addr) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if confirmed != nil {
		return fmt.Sprintf("通路确认：%s（探测包已通过 KEY 认证）", confirmed)
	}
	totalRecv := p.recv
	if totalRecv == 0 {
		switch {
		case p.mySym() && p.peerSym():
			return "未收到任何对端探测：双方均为对称NAT，映射随目标地址变化，纯 P2P 打洞基本不可能（按需求不启用中继兜底）"
		case p.mySym():
			return "未收到任何对端探测：本端为对称NAT，发出的探测使用的映射端口与服务器观测值不同，对端无法命中"
		case p.peerSym():
			return "未收到任何对端探测：对端为对称NAT，其探测包来源端口与通告候选不一致，被本端当作无效来源（若收到过未认证包请检查防火墙）"
		default:
			return "未收到任何对端探测：对端可能未同时开始打洞、已离线，或探测被对端NAT/防火墙过滤"
		}
	}
	if confirmed == nil {
		return "收到过对端探测但未完成确认（可能在宽限期内超时），请重试"
	}
	return "未知"
}

func (p *Puncher) mySym() bool   { return p.myNAT == wire.NATSymmetric }
func (p *Puncher) peerSym() bool { return p.peerNAT == wire.NATSymmetric }
