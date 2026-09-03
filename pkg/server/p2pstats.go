package server

import (
	"encoding/hex"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"p2p/pkg/secure"
)

// lifetimeStats 保存服务器进程自启动以来的 P2P 统计。
// Run 的内部重启只替换 Server 运行态，所有计数、采样和水位继续复用本 owner。
type lifetimeStats struct {
	startedAt time.Time
	runID     string

	udpAttempts       atomic.Uint64
	udpSuccess        atomic.Uint64
	udpFailure        atomic.Uint64
	udpTimeout        atomic.Uint64
	tcpAttempts       atomic.Uint64
	tcpSuccess        atomic.Uint64
	tcpFailure        atomic.Uint64
	tcpTimeout        atomic.Uint64
	sessionAttempts   atomic.Uint64
	sessionSuccess    atomic.Uint64
	sessionFailure    atomic.Uint64
	sessionTimeout    atomic.Uint64
	udpSessionSuccess atomic.Uint64
	tcpSessionSuccess atomic.Uint64
	fallbackAttempts  atomic.Uint64
	fallbackSuccess   atomic.Uint64
	p2pUploadBytes    atomic.Uint64
	p2pDownloadBytes  atomic.Uint64
	p2pChunks         atomic.Uint64
	httpChunks        atomic.Uint64

	connectMu  sync.Mutex
	sampleMu   sync.Mutex
	samples    []P2PRuntimeSample
	samplesMax int // P2P 统计样本保留上限（默认 1440，可由配置动态调整）

	// 设备公告携带的是单调累计值，保留 lifetime 水位以跨内部重启去重。
	swarmMu   sync.Mutex
	swarmSeen map[string]swarmTotals

	// 事件 ID 序号由 lifetime owner 共享，避免内部重启后重复。
	eventSeq atomic.Uint64
}

type swarmTotals struct {
	uploaded, downloaded  uint64
	p2pChunks, httpChunks int
	lastSeen              time.Time
}

// P2PRuntimeSample 是 P2P 统计的分钟级快照。
type P2PRuntimeSample struct {
	Time              time.Time `json:"time"`
	UDPAttempts       uint64    `json:"udp_attempts"`
	UDPSuccess        uint64    `json:"udp_success"`
	UDPFailure        uint64    `json:"udp_failure"`
	UDPTimeout        uint64    `json:"udp_timeout"`
	TCPAttempts       uint64    `json:"tcp_attempts"`
	TCPSuccess        uint64    `json:"tcp_success"`
	TCPFailure        uint64    `json:"tcp_failure"`
	TCPTimeout        uint64    `json:"tcp_timeout"`
	SessionAttempts   uint64    `json:"session_attempts"`
	SessionSuccess    uint64    `json:"session_success"`
	SessionFailure    uint64    `json:"session_failure"`
	SessionTimeout    uint64    `json:"session_timeout"`
	UDPSessionSuccess uint64    `json:"udp_session_success"`
	TCPSessionSuccess uint64    `json:"tcp_session_success"`
	FallbackAttempts  uint64    `json:"fallback_attempts"`
	FallbackSuccess   uint64    `json:"fallback_success"`
	P2PUploadBytes    uint64    `json:"p2p_upload_bytes"`
	P2PDownloadBytes  uint64    `json:"p2p_download_bytes"`
	P2PChunks         uint64    `json:"p2p_chunks"`
	HTTPChunks        uint64    `json:"http_chunks"`
}

func newLifetimeStats() *lifetimeStats {
	return &lifetimeStats{
		startedAt:  time.Now(),
		runID:      hex.EncodeToString(secure.RandomBytes(8)),
		samples:    make([]P2PRuntimeSample, 0, 1440),
		samplesMax: 1440,
		swarmSeen:  make(map[string]swarmTotals),
	}
}

// recordConnect 记录一次客户端连接结果报告。调用方应先完成报告签名和授权校验。
func (l *lifetimeStats) recordConnect(udpAttempt, udpSuccess, udpTimeout, tcpAttempt, tcpSuccess, tcpTimeout, sessionSuccess bool, transport string) {
	l.connectMu.Lock()
	defer l.connectMu.Unlock()
	if udpAttempt {
		l.udpAttempts.Add(1)
		if udpSuccess {
			l.udpSuccess.Add(1)
		} else {
			l.udpFailure.Add(1)
			if udpTimeout {
				l.udpTimeout.Add(1)
			}
		}
	}
	if tcpAttempt {
		l.tcpAttempts.Add(1)
		l.fallbackAttempts.Add(1)
		if tcpSuccess {
			l.tcpSuccess.Add(1)
			l.fallbackSuccess.Add(1)
		} else {
			l.tcpFailure.Add(1)
			if tcpTimeout {
				l.tcpTimeout.Add(1)
			}
		}
	}
	l.sessionAttempts.Add(1)
	if sessionSuccess {
		l.sessionSuccess.Add(1)
		switch transport {
		case "udp":
			l.udpSessionSuccess.Add(1)
		case "tcp":
			l.tcpSessionSuccess.Add(1)
		}
	} else {
		l.sessionFailure.Add(1)
		if udpTimeout || tcpTimeout {
			l.sessionTimeout.Add(1)
		}
	}
}

// recordSwarmAnnouncement 将公告中的累计上传、块来源计数按文件和节点去重。
// downloaded 是混合进度（可能包含 HTTP 兜底），P2P 下载字节由已验证 credit 记录。
func (l *lifetimeStats) recordSwarmAnnouncement(fileKey string, nodeID uint32, uploaded, downloaded uint64, p2pChunks, httpChunks int) {
	key := fmt.Sprintf("%s|%d", fileKey, nodeID)
	now := time.Now()
	l.swarmMu.Lock()
	prev := l.swarmSeen[key]
	cur := swarmTotals{uploaded: uploaded, downloaded: downloaded, p2pChunks: p2pChunks, httpChunks: httpChunks, lastSeen: now}
	if cur.uploaded < prev.uploaded {
		cur.uploaded = prev.uploaded
	}
	if cur.downloaded < prev.downloaded {
		cur.downloaded = prev.downloaded
	}
	if cur.p2pChunks < prev.p2pChunks {
		cur.p2pChunks = prev.p2pChunks
	}
	if cur.httpChunks < prev.httpChunks {
		cur.httpChunks = prev.httpChunks
	}
	l.swarmSeen[key] = cur
	l.swarmMu.Unlock()

	l.p2pUploadBytes.Add(cur.uploaded - prev.uploaded)
	l.p2pChunks.Add(uint64(cur.p2pChunks - prev.p2pChunks))
	l.httpChunks.Add(uint64(cur.httpChunks - prev.httpChunks))
}

func (l *lifetimeStats) recordSwarmCredit(bytes uint64) {
	if bytes > 0 {
		l.p2pDownloadBytes.Add(bytes)
	}
}

func (l *lifetimeStats) addSample(s P2PRuntimeSample) {
	l.sampleMu.Lock()
	l.samples = append(l.samples, s)
	if len(l.samples) > l.samplesMax {
		k := len(l.samples) - l.samplesMax
		copy(l.samples, l.samples[k:]) // copy 裁剪释放头部，reslice 则驻留约 2 倍上限
		l.samples = l.samples[:l.samplesMax]
	}
	l.sampleMu.Unlock()
}

// SetMax 动态调整 P2P 统计样本保留上限（与指标保留条数一致）。
func (l *lifetimeStats) SetMax(n int) {
	l.sampleMu.Lock()
	if n <= 0 {
		n = 1440
	}
	l.samplesMax = n
	if len(l.samples) > l.samplesMax {
		k := len(l.samples) - l.samplesMax
		copy(l.samples, l.samples[k:])
		l.samples = l.samples[:l.samplesMax]
	}
	l.sampleMu.Unlock()
}

func (l *lifetimeStats) samplesSnapshot() []P2PRuntimeSample {
	l.sampleMu.Lock()
	defer l.sampleMu.Unlock()
	out := make([]P2PRuntimeSample, len(l.samples))
	copy(out, l.samples)
	return out
}

// cleanupSwarmSeen 清理超过 1 小时未更新的 swarmSeen 条目。
func (l *lifetimeStats) cleanupSwarmSeen() {
	l.swarmMu.Lock()
	cutoff := time.Now().Add(-1 * time.Hour)
	for k, v := range l.swarmSeen {
		if v.lastSeen.Before(cutoff) {
			delete(l.swarmSeen, k)
		}
	}
	l.swarmMu.Unlock()
}

type p2pCounterView struct {
	Attempts    uint64  `json:"attempts"`
	Success     uint64  `json:"success"`
	Failure     uint64  `json:"failure"`
	Timeout     uint64  `json:"timeout"`
	SuccessRate float64 `json:"success_rate"`
}

func makeCounter(attempts, success, failure, timeout uint64) p2pCounterView {
	if success > attempts {
		success = attempts
	}
	if failure > attempts {
		failure = attempts
	}
	rate := float64(0)
	if attempts > 0 {
		rate = float64(success) * 100 / float64(attempts)
	}
	return p2pCounterView{Attempts: attempts, Success: success, Failure: failure, Timeout: timeout, SuccessRate: rate}
}

func (l *lifetimeStats) currentSample(now time.Time) P2PRuntimeSample {
	l.connectMu.Lock()
	defer l.connectMu.Unlock()
	return P2PRuntimeSample{
		Time:              now,
		UDPAttempts:       l.udpAttempts.Load(),
		UDPSuccess:        l.udpSuccess.Load(),
		UDPFailure:        l.udpFailure.Load(),
		UDPTimeout:        l.udpTimeout.Load(),
		TCPAttempts:       l.tcpAttempts.Load(),
		TCPSuccess:        l.tcpSuccess.Load(),
		TCPFailure:        l.tcpFailure.Load(),
		TCPTimeout:        l.tcpTimeout.Load(),
		SessionAttempts:   l.sessionAttempts.Load(),
		SessionSuccess:    l.sessionSuccess.Load(),
		SessionFailure:    l.sessionFailure.Load(),
		SessionTimeout:    l.sessionTimeout.Load(),
		UDPSessionSuccess: l.udpSessionSuccess.Load(),
		TCPSessionSuccess: l.tcpSessionSuccess.Load(),
		FallbackAttempts:  l.fallbackAttempts.Load(),
		FallbackSuccess:   l.fallbackSuccess.Load(),
		P2PUploadBytes:    l.p2pUploadBytes.Load(),
		P2PDownloadBytes:  l.p2pDownloadBytes.Load(),
		P2PChunks:         l.p2pChunks.Load(),
		HTTPChunks:        l.httpChunks.Load(),
	}
}

func (l *lifetimeStats) view(now time.Time, files, peers int, metricsEnabled bool, currentUp, currentDown uint64) map[string]any {
	s := l.currentSample(now)
	udp := makeCounter(s.UDPAttempts, s.UDPSuccess, s.UDPFailure, s.UDPTimeout)
	tcp := makeCounter(s.TCPAttempts, s.TCPSuccess, s.TCPFailure, s.TCPTimeout)
	session := makeCounter(s.SessionAttempts, s.SessionSuccess, s.SessionFailure, s.SessionTimeout)
	fallbackFailure := uint64(0)
	if s.FallbackAttempts > s.FallbackSuccess {
		fallbackFailure = s.FallbackAttempts - s.FallbackSuccess
	}
	fallback := makeCounter(s.FallbackAttempts, s.FallbackSuccess, fallbackFailure, s.TCPTimeout)
	return map[string]any{
		"started_at":          l.startedAt,
		"uptime":              int64(now.Sub(l.startedAt).Seconds()),
		"uptime_sec":          int64(now.Sub(l.startedAt).Seconds()),
		"generated_at":        now,
		"run_id":              l.runID,
		"udp":                 udp,
		"tcp":                 tcp,
		"session":             session,
		"fallback":            fallback,
		"udp_attempts":        s.UDPAttempts,
		"udp_success":         s.UDPSuccess,
		"udp_failure":         s.UDPFailure,
		"udp_timeout":         s.UDPTimeout,
		"tcp_attempts":        s.TCPAttempts,
		"tcp_success":         s.TCPSuccess,
		"tcp_failure":         s.TCPFailure,
		"tcp_timeout":         s.TCPTimeout,
		"session_attempts":    s.SessionAttempts,
		"session_success":     s.SessionSuccess,
		"session_failure":     s.SessionFailure,
		"session_timeout":     s.SessionTimeout,
		"udp_session_success": s.UDPSessionSuccess,
		"tcp_session_success": s.TCPSessionSuccess,
		"fallback_attempts":   s.FallbackAttempts,
		"fallback_success":    s.FallbackSuccess,
		"p2p_upload_bytes":    s.P2PUploadBytes,
		"p2p_download_bytes":  s.P2PDownloadBytes,
		"p2p_chunks":          s.P2PChunks,
		"p2p_blocks":          s.P2PChunks,
		"http_chunks":         s.HTTPChunks,
		"p2p": map[string]any{
			"upload_bytes":   s.P2PUploadBytes,
			"download_bytes": s.P2PDownloadBytes,
			"chunks":         s.P2PChunks,
			"blocks":         s.P2PChunks,
		},
		"current_upload_bytes":   currentUp,
		"current_download_bytes": currentDown,
		"active_files":           files,
		"active_peers":           peers,
		"metrics_enabled":        metricsEnabled,
		"samples":                l.samplesSnapshot(),
	}
}
