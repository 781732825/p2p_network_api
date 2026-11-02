package swarm

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// URL 校验策略。
//
// 背景：下载方在没有 task.URL 时会采用清单（tracker 返回，即其他节点申报）里的
// `manifest.URL` 作为自己的 HTTP 兜底源。那个字段是**外部输入**：任何能在 swarm
// 里登记清单的节点都能填任意字符串。若直接拿去 GET，下载方就变成攻击者的代理，
// 可以打它自己所在的受信网络（环回管理口、内网服务、云元数据 169.254.169.254）。
//
// 默认策略：只允许 http/https，且目标不能是"本机/私有/链路本地/保留"地址。
// 内网部署确实需要从内网 HTTP 源兜底时，显式打开 AllowPrivateHTTP。
//
// 注意：这是**应用层**防护。完整的 SSRF 防护还需要在拨号层制止 DNS 重绑定
// （域名解析到私有地址），见 checkURLTarget 中的解析校验。
var allowPrivateHTTP atomic.Bool

// SetAllowPrivateHTTP 允许 HTTP 兜底指向私有/环回地址（默认禁止）。
// 打开后仅对"显式配置为允许"的部署生效，普通 P2P 下载不应打开。
func SetAllowPrivateHTTP(allow bool) { allowPrivateHTTP.Store(allow) }

// AllowPrivateHTTP 返回当前策略（供测试与诊断）。
func AllowPrivateHTTP() bool { return allowPrivateHTTP.Load() }

// errURLNotAllowed 目标地址被策略拒绝。
// 单独定义是为了让上层能区分"网络失败"与"被策略拦下"，避免用户误以为是网络问题。
type errURLNotAllowed struct {
	rawURL string
	reason string
}

func (e *errURLNotAllowed) Error() string {
	return fmt.Sprintf("HTTP 兜底源被拒绝（%s）: %s", e.reason, redactURL(e.rawURL))
}

// redactURL 去掉 userinfo 与 query，避免把凭据/token 写进错误与日志。
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparsable url>"
	}
	u.User = nil
	u.RawQuery = ""
	return u.String()
}

// checkURLTarget 校验一个 HTTP 兜底源是否可用。
//
// 校验项（任一不满足即拒绝）：
//  1. scheme 必须是 http / https（拒绝 file:/ftp:/gopher: 等）；
//  2. 必须有主机名；
//  3. 主机解析出的**所有** IP 都不得是私有/环回/链路本地/保留地址
//     （检查全部而非"任一"，防止攻击者用 A 记录混合公网+内网绕过）。
//
// 允许私有地址时跳过第 3 项。
func checkURLTarget(ctx context.Context, rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return &errURLNotAllowed{rawURL: rawURL, reason: "地址为空"}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return &errURLNotAllowed{rawURL: rawURL, reason: "地址无法解析"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return &errURLNotAllowed{rawURL: rawURL, reason: "只允许 http/https，实际 " + scheme}
	}
	host := u.Hostname()
	if host == "" {
		return &errURLNotAllowed{rawURL: rawURL, reason: "缺少主机名"}
	}
	if allowPrivateHTTP.Load() {
		return nil
	}

	// 直接是 IP 字面量
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return &errURLNotAllowed{rawURL: rawURL, reason: "目标是内网/保留地址 " + ip.String()}
		}
		return nil
	}

	// 主机名：解析后逐个检查（防 DNS 重绑定到内网）
	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil || len(addrs) == 0 {
		return &errURLNotAllowed{rawURL: rawURL, reason: "主机名无法解析"}
	}
	for _, a := range addrs {
		if !isPublicIP(a.IP) {
			return &errURLNotAllowed{rawURL: rawURL,
				reason: "主机名解析到内网/保留地址 " + a.IP.String()}
		}
	}
	return nil
}

// isPublicIP 判断 IP 是否属于可公开路由的地址。
// 使用标准库谓词，覆盖 IPv4 私有段、IPv6 ULA、链路本地、环回、未指定、组播。
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	// IPv4 特殊段：0.0.0.0/8（本网络）、100.64.0.0/10（CGNAT）、
	// 192.0.0.0/24（IETF 协议分配）、198.18.0.0/15（基准测试）、
	// 240.0.0.0/4（保留）以及云元数据常用的 169.254.0.0/16（已被
	// IsLinkLocalUnicast 覆盖）。
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 0:
			return false
		case v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127:
			return false
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 0:
			return false
		case v4[0] == 198 && (v4[1] == 18 || v4[1] == 19):
			return false
		case v4[0] >= 240:
			return false
		}
		return true
	}
	// IPv6：唯一本地地址 fc00::/7 已被 IsPrivate 覆盖；
	// 额外拒绝 IPv4 映射（::ffff:a.b.c.d）之外的保留情况由上面的谓词处理。
	return true
}

// checkURLTargetOrWrapped 便于在已有错误上包装上下文。
func checkURLTargetOrWrapped(ctx context.Context, rawURL string) error {
	if err := checkURLTarget(ctx, rawURL); err != nil {
		return fmt.Errorf("%w", err)
	}
	return nil
}

// safeDo 在发出请求前做目标校验，是 fetchRange/getFileSize/probeRange
// 的统一入口——所有对外部 URL 的请求都必须经过这里，否则校验会被绕过。
func safeDo(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	if err := checkURLTarget(ctx, req.URL.String()); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	// 重定向可能把我们带到内网（http://evil/ -> http://127.0.0.1/）。
	// 检查最终落点。
	if req.URL.String() != resp.Request.URL.String() {
		if cerr := checkURLTarget(ctx, resp.Request.URL.String()); cerr != nil {
			_ = resp.Body.Close()
			return nil, &errURLNotAllowed{rawURL: resp.Request.URL.String(),
				reason: "重定向到 " + cerr.(*errURLNotAllowed).reason}
		}
	}
	return resp, nil
}
