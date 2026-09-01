package signaling

import (
	"testing"
	"time"
)

// TestApplyServerSecurity SEC 解析规则：密钥自动设置、"-" 保持现有密钥、
// 服务器时间换算为时钟偏移、非安全错误不触发。
func TestApplyServerSecurity(t *testing.T) {
	c := &Client{}
	c.SetAPISecret("keepme")

	if !applyServerSecurity(c, "p2p: server refused: SEC:newkey1|30|1700000000") {
		t.Fatal("SEC 错误应触发自适应")
	}
	if got := c.getAPISecret(); got != "newkey1" {
		t.Fatalf("密钥未更新: %q", got)
	}
	// "-" = 密钥保持不变，仅校时
	if !applyServerSecurity(c, "SEC:-|0|1700000300") {
		t.Fatal("SEC:- 应触发自适应")
	}
	if got := c.getAPISecret(); got != "newkey1" {
		t.Fatalf("'-' 不应改密钥: %q", got)
	}
	if off := c.clockOff.Load(); off != 1700000300-time.Now().Unix() {
		t.Fatalf("时钟偏移不符: %d", off)
	}
	if !applyServerSecurity(c, "SEC:|5|1700000300") {
		t.Fatal("空密钥（服务器未启用信封）也应触发自适应")
	}
	if got := c.getAPISecret(); got != "" {
		t.Fatalf("空密钥应清空信封: %q", got)
	}
	if applyServerSecurity(c, "p2p: server refused: unknown id") {
		t.Fatal("普通错误不应触发自适应")
	}
	if v := c.NowUnix(); v < 1700000300 {
		t.Fatalf("NowUnix 应基于校准后的时钟: %d", v)
	}
}
