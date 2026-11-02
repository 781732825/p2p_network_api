package swarm

import (
	"os"
	"testing"
)

// TestMain 让本包的所有测试默认允许私有地址。
//
// 原因：httptest.NewServer 一律监听 127.0.0.1，而生产默认策略禁止下载方
// 请求私有/环回地址（防 SSRF）。测试若不放行，所有走 HTTP 的用例都会被
// urlguard 拦下——那不是回归，是策略生效。
//
// 策略本身的行为由 urlguard_test.go 单独覆盖（那里显式设置策略，不依赖本默认值）。
func TestMain(m *testing.M) {
	old := AllowPrivateHTTP()
	SetAllowPrivateHTTP(true)
	code := m.Run()
	SetAllowPrivateHTTP(old)
	os.Exit(code)
}
