package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// mkReq 构造带指定 RemoteAddr 与 XFF 的请求。
func mkReq(remote, xff string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/group/captcha", nil)
	r.RemoteAddr = remote
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	return r
}

func rigWithProxies(t *testing.T, proxies []string) *Server {
	t.Helper()
	fc := defaultConfig()
	fc.TrustedProxies = proxies
	return newOpsTestServer(fc)
}

// 默认（不配置 trusted_proxies）必须完全忽略 XFF。
//
// 这是安全底线：XFF 是客户端可任意设置的头，无条件信任等于让任何人
// 伪造 IP 绕过登录防爆破与限流。
func TestClientIPIgnoresXFFByDefault(t *testing.T) {
	s := rigWithProxies(t, nil)
	r := mkReq("203.0.113.9:1234", "1.2.3.4")
	if got := s.clientIP(r); got != "203.0.113.9" {
		t.Fatalf("未配置信任代理时必须用 RemoteAddr，实际 %q", got)
	}
	// 空列表同样不信任
	s2 := rigWithProxies(t, []string{})
	if got := s2.clientIP(mkReq("203.0.113.9:1234", "1.2.3.4")); got != "203.0.113.9" {
		t.Fatalf("空列表时必须用 RemoteAddr，实际 %q", got)
	}
}

// RemoteAddr 命中信任列表时才采信 XFF。
func TestClientIPTrustsXFFFromTrustedProxy(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.5"})
	r := mkReq("10.0.0.5:443", "198.51.100.7")
	if got := s.clientIP(r); got != "198.51.100.7" {
		t.Fatalf("信任代理转发的真实 IP 应为 198.51.100.7，实际 %q", got)
	}
}

// RemoteAddr 不在信任列表时，即使带了 XFF 也不采信。
//
// 这是最关键的一条：攻击者直接从公网连接，自带 XFF 伪造 IP。
func TestClientIPRejectsXFFFromUntrustedSource(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.5"})
	r := mkReq("203.0.113.9:1234", "1.2.3.4") // 非信任来源
	if got := s.clientIP(r); got != "203.0.113.9" {
		t.Fatalf("非信任来源必须被忽略，实际采信了 %q", got)
	}
}

// CIDR 段匹配。
func TestClientIPTrustedCIDR(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.0/8"})
	r := mkReq("10.20.30.40:443", "198.51.100.7")
	if got := s.clientIP(r); got != "198.51.100.7" {
		t.Fatalf("CIDR 内的代理应被信任，实际 %q", got)
	}
}

// 多级代理：从右往左跳过信任跳，取第一个非信任地址。
//
// 场景：客户端 1.2.3.4 -> 边缘 nginx(10.0.0.5) -> 内层 nginx(10.0.0.6) -> server
// XFF = "1.2.3.4, 10.0.0.5"（边缘追加 10.0.0.5）
// 左起第一个非信任 = 1.2.3.4
func TestClientIPMultiHop(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.5", "10.0.0.6"})
	r := mkReq("10.0.0.6:443", "1.2.3.4, 10.0.0.5")
	if got := s.clientIP(r); got != "1.2.3.4" {
		t.Fatalf("多级代理应解析出真实客户端 1.2.3.4，实际 %q", got)
	}
}

// 客户端自己伪造的左侧段不得被采信。
//
// 攻击者发 XFF: "8.8.8.8, 1.2.3.4"，边缘代理追加后变成
// "8.8.8.8, 1.2.3.4, 10.0.0.5"。从右往左跳过 10.0.0.5，取 1.2.3.4
// （真实客户端 IP，由边缘代理写的），而不是攻击者伪造的 8.8.8.8。
func TestClientIPIgnoresClientSuppliedPrefix(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.5"})
	r := mkReq("10.0.0.5:443", "8.8.8.8, 1.2.3.4, 10.0.0.5")
	got := s.clientIP(r)
	if got == "8.8.8.8" {
		t.Fatal("不得采信客户端自带的左侧伪造段")
	}
	if got != "1.2.3.4" {
		t.Fatalf("应取最右侧非信任地址 1.2.3.4，实际 %q", got)
	}
}

// 带端口的 XFF 段、IPv6 方括号要正确处理。
func TestClientIPFormatsInXFF(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.5"})
	cases := []struct{ xff, want string }{
		{"198.51.100.7:5678", "198.51.100.7"},
		{"[2001:db8::1]", "2001:db8::1"},
		{"[2001:db8::1]:443", "2001:db8::1"},
	}
	for _, c := range cases {
		got := s.clientIP(mkReq("10.0.0.5:443", c.xff))
		if got != c.want {
			t.Errorf("XFF=%q 应为 %q，实际 %q", c.xff, c.want, got)
		}
	}
}

// 非法 XFF 不得成为限流键（否则等于免费拿到一个新配额）。
func TestClientIPGarbageXFFFallsBack(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.5"})
	for _, bad := range []string{"not-an-ip", "1.2.3.4, garbage", "999.999.999.999"} {
		got := s.clientIP(mkReq("10.0.0.5:443", bad))
		if got != "10.0.0.5" {
			t.Errorf("非法 XFF %q 应退回 RemoteAddr，实际 %q", bad, got)
		}
	}
}

// RemoteAddr 解析失败时不得 panic。
func TestClientIPMalformedRemoteAddr(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.5"})
	r := &http.Request{RemoteAddr: "garbage", Header: http.Header{}}
	if got := s.clientIP(r); got == "" {
		t.Error("不应返回空串")
	}
	// 裸 IP（无端口）
	r2 := &http.Request{RemoteAddr: "1.2.3.4", Header: http.Header{}}
	if got := s.clientIP(r2); got != "1.2.3.4" {
		t.Errorf("裸 IP 应被接受，实际 %q", got)
	}
}

// 回归：反代场景下验证码不得被全站挤占。
//
// 这是修复的核心动机——配置 trusted_proxies 后，100 个经同一反代的用户
// 应各自拿到独立配额，而不是共享 32 个名额。
func TestCaptchaNotExhaustedBehindProxy(t *testing.T) {
	s := rigWithProxies(t, []string{"10.0.0.5"})
	issued := 0
	for i := 0; i < 100; i++ {
		r := mkReq("10.0.0.5:443", "198.51.100."+strconv.Itoa(i%250+1))
		if _, _, err := s.captchas().Issue(s.clientIP(r)); err != nil {
			break
		}
		issued++
	}
	if issued < 100 {
		t.Fatalf("配置信任代理后 100 个不同客户端应各自可用，实际只发出 %d 个", issued)
	}
}

// 未配置信任代理时保留旧行为（全站共享 32 个名额），
// 这是"不配置就没有反代支持"的明确表现，不是回归。
func TestCaptchaSharedIPWithoutTrustedProxies(t *testing.T) {
	s := rigWithProxies(t, nil)
	issued := 0
	for i := 0; i < 100; i++ {
		r := mkReq("10.0.0.5:443", "198.51.100.7")
		if _, _, err := s.captchas().Issue(s.clientIP(r)); err != nil {
			break
		}
		issued++
	}
	if issued != captchaMaxPerIP {
		t.Fatalf("未配置信任代理时应共享配额 %d，实际 %d", captchaMaxPerIP, issued)
	}
}

// 配置保存必须能往返 trusted_proxies（否则管理台改了不生效或丢失）。
func TestConfigSaveRoundTripsTrustedProxies(t *testing.T) {
	fc := defaultConfig()
	s := newOpsTestServer(fc)
	// apiConfigSave 写的是 s.cfg.ConfigPath（Config 而非 FileConfig 的字段）
	s.cfg.ConfigPath = filepath.Join(t.TempDir(), "config.json")
	t.Cleanup(func() { s.closeGroupStore() })
	mux := http.NewServeMux()
	s.mountWebRoutes(mux)

	// 保存一组信任代理
	body := `{"trusted_proxies":["127.0.0.1/32","10.0.0.0/8"],"admin_password":""}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/config/save", strings.NewReader(body))
	req.Header.Set("X-Auth-Token", systemToken(t, s))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存失败: %d %s", rec.Code, rec.Body.String())
	}

	// 读回必须包含同样的值
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Header.Set("X-Auth-Token", systemToken(t, s))
	mux.ServeHTTP(rec, req)
	var got struct {
		TrustedProxies []string `json:"trusted_proxies"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.TrustedProxies) != 2 || got.TrustedProxies[0] != "127.0.0.1/32" {
		t.Fatalf("trusted_proxies 未正确往返: %v", got.TrustedProxies)
	}

	// 保存后立即生效（无需重启）
	if !s.isTrustedProxy("10.1.2.3") {
		t.Error("保存后应立即生效")
	}
}
