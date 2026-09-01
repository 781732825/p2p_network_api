package natdisco

import (
	"net"
	"time"
)

// ProbeMTU 探测到目标地址的近似最大 UDP 载荷大小。
// 发送逐级递增的探针并检测是否有响应（需要配合 peer 端回显）。
// V1 简化实现：返回建议 MTU（1200 或 1400），后续版本完善。
func ProbeMTU(conn net.PacketConn, target net.Addr, timeout time.Duration) int {
	// V1: 返回保守值，后续版本实现真正的 MTU 探测
	return 1200
}
