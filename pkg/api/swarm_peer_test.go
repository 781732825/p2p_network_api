package api

import (
	"testing"
	"time"
)

// TestSwarmBlacklistSharedAcrossTasks 回归：坏块拉黑状态挂载在 Node 上，
// 一个任务拉黑的 peer 在后续任务（不同群组的新 manager）中同样被拒绝；
// TTL 过期自动解禁；成功供块清零计数。
func TestSwarmBlacklistSharedAcrossTasks(t *testing.T) {
	n := &Node{swarmBad: make(map[uint32]swarmBadEntry)}
	task1 := newSwarmPeerManager(n, "grp1")
	task2 := newSwarmPeerManager(n, "grp2")

	if task1.IsBlacklisted(42) || task2.IsBlacklisted(42) {
		t.Fatal("fresh peer must not be blacklisted")
	}
	for i := 0; i < maxBlacklistFails; i++ {
		task1.Blacklist(42)
	}
	if !task1.IsBlacklisted(42) {
		t.Fatal("peer should be blacklisted after maxBlacklistFails bad chunks")
	}
	if !task2.IsBlacklisted(42) {
		t.Fatal("blacklist must be shared across tasks (task2 must reject too)")
	}

	// TTL 过期自动解禁（对端可能已重启/修复）
	n.swarmBadMu.Lock()
	e := n.swarmBad[42]
	e.lastBad = time.Now().Add(-swarmBlacklistTTL - time.Minute)
	n.swarmBad[42] = e
	n.swarmBadMu.Unlock()
	if task1.IsBlacklisted(42) {
		t.Fatal("blacklist should expire after TTL")
	}

	// 成功供块清零
	task1.Blacklist(42)
	task1.MarkGood(42)
	if task1.IsBlacklisted(42) {
		t.Fatal("MarkGood must clear the bad-chunk record")
	}
}

// TestSwarmBlacklistCountsBelowThreshold 未达阈值的零星坏块不拉黑
// （瞬时错误不误杀健康 peer）。
func TestSwarmBlacklistCountsBelowThreshold(t *testing.T) {
	n := &Node{swarmBad: make(map[uint32]swarmBadEntry)}
	m := newSwarmPeerManager(n, "g")
	for i := 0; i < maxBlacklistFails-1; i++ {
		m.Blacklist(42)
	}
	if m.IsBlacklisted(42) {
		t.Fatal("below threshold must not blacklist")
	}
}
