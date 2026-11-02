package server

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
)

// TLS 支持（配置驱动，不自动混合 HTTP/HTTPS）。
//
// 设计取舍：
//   - **不做协议自动升级**：同一端口要么 HTTP 要么 HTTPS。HSTS 与重定向在
//     反代层做更可靠（服务器不知道自己真实的对外 scheme）。
//   - **拒绝半配置**：只填 cert 或只填 key 时启动直接报错。静默降级为明文
//     HTTP 是这里最危险的行为——运维以为流量已加密，实际没有。
//   - 证书加载在 Listen **之前**完成：证书文件不存在/损坏时不应该已经占住
//     端口，否则调用方看到的是"端口冲突"而不是"证书有问题"。

// tlsConfig 校验并加载 TLS 配置。
//
// 返回 (nil, nil) 表示未配置 TLS（保持 HTTP）。
// 返回 (nil, err) 表示配置有误，调用方必须中止启动。
func loadTLSConfig(certPath, keyPath string) (*tls.Config, error) {
	certPath = strings.TrimSpace(certPath)
	keyPath = strings.TrimSpace(keyPath)

	switch {
	case certPath == "" && keyPath == "":
		return nil, nil // 未配置：HTTP
	case certPath == "" || keyPath == "":
		return nil, errors.New(
			"TLS 配置不完整：tls_cert 与 tls_key 必须同时提供，" +
				"只配置其中一项会静默降级为明文 HTTP，因此拒绝启动")
	}

	// 先检查文件存在，给出比 tls.LoadX509KeyPair 更明确的错误
	for name, p := range map[string]string{"tls_cert": certPath, "tls_key": keyPath} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("%s 不可读（%s）: %w", name, p, err)
		}
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("加载 TLS 证书失败: %w", err)
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12, // 1.0/1.1 已废弃，且管理台含密码
		// 管理台是浏览器场景，启用 HTTP/2 无副作用；Go 在 ServeTLS 下
		// 会自动协商 h2，这里显式声明以表明这是预期行为。
		NextProtos: []string{"h2", "http/1.1"},
	}, nil
}

// serveHTTP 用给定 listener 提供服务，按 tlsCfg 决定是否走 TLS。
//
// 统一在这里分支，避免 startWeb / startTrackerOnly 各自实现一遍导致
// 两条路径行为不一致（此前 TLS 只加在管理台上就是这类隐患）。
func serveHTTP(srv *http.Server, ln net.Listener, tlsCfg *tls.Config) error {
	if tlsCfg == nil {
		return srv.Serve(ln)
	}
	// 已自行 Listen 并加载证书，用 Serve(tlsListener) 而非 ServeTLS：
	// ServeTLS 会再次尝试读证书文件，重复 I/O 且路径错误时错误更晚才暴露。
	return srv.Serve(tls.NewListener(ln, tlsCfg))
}

// scheme 返回当前对外协议名（仅用于日志与非敏感展示）。
func scheme(tlsCfg *tls.Config) string {
	if tlsCfg == nil {
		return "http"
	}
	return "https"
}
