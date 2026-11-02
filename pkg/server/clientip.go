package server

import (
	"net"
	"net/http"
	"strings"
)

// clientIP 解析请求的真实来源地址。
//
// 默认（未配置 trusted_proxies）只读连接的 RemoteAddr——这是唯一无法伪造的来源。
//
// 配置了 trusted_proxies 后，若 RemoteAddr **命中**该列表，则采信
// X-Forwarded-For。为什么必须"命中才采信"：该头是客户端可任意设置的，
// 无条件信任等于让任何人伪造 IP 绕过登录防爆破与限流。
//
// XFF 的解析顺序：从右往左。右侧是最近一跳代理追加的，左侧是客户端自己写的。
// 跳过所有命中 trusted_proxies 的地址，取第一个非信任地址——若全命中
// （例如整条链都是自己的代理），退回最左侧。
//
// 解析失败（非法 IP）时不做猜测，退回 RemoteAddr：宁可把多个请求算作同一来源，
// 也不要让一段垃圾字符串成为独占的限流键（那等于免费拿到一个新配额）。
func (s *Server) clientIP(r *http.Request) string {
	remote := remoteHost(r)
	if remote == "" {
		return r.RemoteAddr
	}
	if !s.isTrustedProxy(remote) {
		return remote
	}
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return remote
	}
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		ip := strings.TrimSpace(parts[i])
		if ip == "" {
			continue
		}
		// 去掉可能带的端口（某些代理会写 "1.2.3.4:5678"）
		if h, _, err := net.SplitHostPort(ip); err == nil {
			ip = h
		}
		// 去掉 IPv6 的方括号
		ip = strings.Trim(ip, "[]")
		if net.ParseIP(ip) == nil {
			// 非法段：不采信它，也不采信它左边的（左边更不可信）。
			// 退回 remote，避免用垃圾串当键。
			return remote
		}
		if s.isTrustedProxy(ip) {
			continue // 是自家的代理，继续往左找
		}
		return ip
	}
	// 整条链都是信任代理（少见）：用最左那个
	if i := strings.IndexByte(strings.Join(parts, ","), ','); i >= 0 {
		first := strings.TrimSpace(parts[0])
		if h, _, err := net.SplitHostPort(first); err == nil {
			first = h
		}
		if ip := strings.Trim(first, "[]"); net.ParseIP(ip) != nil {
			return ip
		}
	}
	return remote
}

// remoteHost 取连接的来源 IP（去掉端口）。解析失败返回空串。
func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// 没有端口：可能是裸 IP（某些测试构造的 Request）
		if net.ParseIP(strings.Trim(r.RemoteAddr, "[]")) != nil {
			return strings.Trim(r.RemoteAddr, "[]")
		}
		return ""
	}
	return strings.Trim(host, "[]")
}

// isTrustedProxy 判断 ip 是否命中配置的信任代理列表。
//
// 解析在每次调用时进行（配置保存后立即生效，不需要重建结构）。
// 列表是运维手写的短列表，开销可忽略；不做缓存是为了避免
// "改了配置但缓存没失效"这类难查的问题。
func (s *Server) isTrustedProxy(ip string) bool {
	cfg := s.conf()
	if cfg == nil || len(cfg.TrustedProxies) == 0 {
		return false
	}
	addr := net.ParseIP(ip)
	if addr == nil {
		return false
	}
	for _, entry := range cfg.TrustedProxies {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		// 支持单 IP 与 CIDR 两种写法
		if strings.Contains(entry, "/") {
			if _, network, err := net.ParseCIDR(entry); err == nil && network.Contains(addr) {
				return true
			}
			continue
		}
		if other := net.ParseIP(entry); other != nil && other.Equal(addr) {
			return true
		}
	}
	return false
}
