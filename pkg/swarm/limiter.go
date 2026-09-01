// Package swarm 实现 P2P 文件加速下载：
// 客户端从 HTTP 源下载文件并持续登记；后续下载者优先从 peer（P2P）拉块，
// 块拉不到时自动 HTTP 兜底。支持上传/下载令牌桶限速（默认不限速）。
package swarm

import (
	"sync"
	"time"
)

// TokenBucket 令牌桶限速器（按字节发放）。
type TokenBucket struct {
	mu       sync.Mutex
	rate     float64 // 每秒可发放字节数（0 = 不限速）
	tokens   float64
	lastTime time.Time
}

// NewTokenBucket 创建令牌桶。rate ≤ 0 表示不限速。
func NewTokenBucket(rate int64) *TokenBucket {
	return &TokenBucket{rate: float64(rate), tokens: float64(rate), lastTime: time.Now()}
}

// SetRate 动态调整速率。
func (t *TokenBucket) SetRate(rate int64) {
	t.mu.Lock()
	t.rate = float64(rate)
	t.mu.Unlock()
}

// Wait 等待直到可以发送/接收 n 字节。返回实际等待时长。
// rate = 0 时立即返回（不限速）。
// 欠账模型：余额可为负（n 大于桶容量时精确记账），长期平均速率 = rate。
func (t *TokenBucket) Wait(n int) time.Duration {
	t.mu.Lock()
	if t.rate <= 0 {
		t.mu.Unlock()
		return 0
	}
	now := time.Now()
	elapsed := now.Sub(t.lastTime).Seconds()
	t.tokens += elapsed * t.rate
	if t.tokens > t.rate {
		t.tokens = t.rate // 空闲突发上限 = 1 秒的量
	}
	t.lastTime = now
	t.tokens -= float64(n) // 预扣（可为负）
	need := -t.tokens
	t.mu.Unlock()

	if need > 0 {
		d := time.Duration(need / t.rate * float64(time.Second))
		time.Sleep(d)
		return d
	}
	return 0
}

// Limits 节点级限速配置。
type Limits struct {
	mu          sync.Mutex
	uploadBPS   int64
	downloadBPS int64
	upBucket    *TokenBucket
	downBucket  *TokenBucket
}

// NewLimits 创建限速器。uploadBPS / downloadBPS ≤ 0 表示不限速。
func NewLimits(uploadBPS, downloadBPS int64) *Limits {
	l := &Limits{
		uploadBPS:   uploadBPS,
		downloadBPS: downloadBPS,
	}
	if uploadBPS > 0 {
		l.upBucket = NewTokenBucket(uploadBPS)
	}
	if downloadBPS > 0 {
		l.downBucket = NewTokenBucket(downloadBPS)
	}
	return l
}

// SetUploadLimit 动态设置上传限速（0 = 不限）。
func (l *Limits) SetUploadLimit(bps int64) {
	l.mu.Lock()
	l.uploadBPS = bps
	if bps > 0 {
		l.upBucket = NewTokenBucket(bps)
	} else {
		l.upBucket = nil
	}
	l.mu.Unlock()
}

// SetDownloadLimit 动态设置下载限速（0 = 不限）。
func (l *Limits) SetDownloadLimit(bps int64) {
	l.mu.Lock()
	l.downloadBPS = bps
	if bps > 0 {
		l.downBucket = NewTokenBucket(bps)
	} else {
		l.downBucket = nil
	}
	l.mu.Unlock()
}

// WaitUpload 上传限速等待。
func (l *Limits) WaitUpload(n int) {
	l.mu.Lock()
	b := l.upBucket
	l.mu.Unlock()
	if b != nil {
		b.Wait(n)
	}
}

// WaitDownload 下载限速等待。
func (l *Limits) WaitDownload(n int) {
	l.mu.Lock()
	b := l.downBucket
	l.mu.Unlock()
	if b != nil {
		b.Wait(n)
	}
}
