package api

import (
	"os"
	"testing"

	"p2p/pkg/swarm"
)

// TestMain 让本包测试默认允许 HTTP 兜底访问私有地址。
//
// 原因：本包所有端到端用例都用 httptest.NewServer（监听 127.0.0.1）当作
// HTTP 源。生产默认策略禁止下载方请求私有/环回地址（防 SSRF，见
// pkg/swarm/urlguard.go），若不在此放行，所有涉及 HTTP 兜底的用例都会
// 被策略拦下——那是策略生效，不是回归。
//
// 策略本身的行为由 pkg/swarm/urlguard_test.go 专门覆盖。
func TestMain(m *testing.M) {
	old := swarm.AllowPrivateHTTP()
	swarm.SetAllowPrivateHTTP(true)
	code := m.Run()
	swarm.SetAllowPrivateHTTP(old)
	os.Exit(code)
}
