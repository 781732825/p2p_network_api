// Package lossy 提供弱网模拟：丢包率、延迟抖动的 UDP 连接包装。
// 供单测与 p2pnode 的 -loss/-delay 参数使用。
package lossy

import (
	"math/rand"
	"net"
	"sync"
	"time"
)

// Conn 包装 net.PacketConn，按概率丢弃收/发包并注入随机延迟。
type Conn struct {
	net.PacketConn
	LossOut float64       // 发送方向丢包率 0~1
	LossIn  float64       // 接收方向丢包率 0~1
	Delay   time.Duration // 平均延迟（0~2*Delay 随机抖动）

	rng *rand.Rand
	mu  sync.Mutex
}

// Wrap 包装连接。
func Wrap(pc net.PacketConn, lossOut, lossIn float64, delay time.Duration) *Conn {
	return &Conn{PacketConn: pc, LossOut: lossOut, LossIn: lossIn, Delay: delay, rng: rand.New(rand.NewSource(time.Now().UnixNano()))}
}

func (c *Conn) roll(p float64) bool {
	c.mu.Lock()
	v := c.rng.Float64()
	c.mu.Unlock()
	return v < p
}

func (c *Conn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if c.LossOut > 0 && c.roll(c.LossOut) {
		return len(b), nil // 假装成功，实际丢弃
	}
	if c.Delay > 0 {
		c.mu.Lock()
		d := time.Duration(c.rng.Int63n(int64(2 * c.Delay)))
		c.mu.Unlock()
		// 延迟发出必须拷贝：调用方（如 endpoint 发送循环）会复用发送缓冲，
		// 延迟期间原缓冲被改写会导致发出的数据失真
		buf := append([]byte(nil), b...)
		time.AfterFunc(d, func() { _, _ = c.PacketConn.WriteTo(buf, addr) })
		return len(b), nil
	}
	return c.PacketConn.WriteTo(b, addr)
}

func (c *Conn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(b)
		if err != nil {
			return n, addr, err
		}
		if c.LossIn > 0 && c.roll(c.LossIn) {
			continue // 丢弃
		}
		return n, addr, err
	}
}
