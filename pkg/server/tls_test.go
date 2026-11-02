package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// tlsTestPort 测试端口分配计数器（每个测试 +4，避开其他测试的端口段）。
var tlsTestPort int32

// selfSignedCert 生成自签证书并写入临时目录，返回 cert/key 路径。
func selfSignedCert(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tpl, &tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// 半配置必须报错，而不是静默降级为明文 HTTP。
//
// 这是本组测试最重要的一条：静默降级意味着运维以为流量已加密，实际没有。
func TestTLSRejectsPartialConfig(t *testing.T) {
	certPath, keyPath := selfSignedCert(t)

	cases := []struct {
		name string
		cert string
		key  string
		want bool // 是否应报错
	}{
		{"只配证书", certPath, "", true},
		{"只配私钥", "", keyPath, true},
		{"两者都空（HTTP）", "", "", false},
		{"两者都有", certPath, keyPath, false},
		{"证书路径不存在", filepath.Join(t.TempDir(), "nope.pem"), keyPath, true},
		{"私钥路径不存在", certPath, filepath.Join(t.TempDir(), "nope.pem"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := loadTLSConfig(c.cert, c.key)
			if c.want && err == nil {
				t.Fatal("应当报错，实际成功了——半配置静默降级为明文 HTTP 是危险的")
			}
			if !c.want && err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if !c.want && c.cert == "" && cfg != nil {
				t.Fatal("未配置 TLS 时应返回 nil 配置")
			}
			if !c.want && c.cert != "" {
				if cfg == nil {
					t.Fatal("配置了证书时应返回非 nil 配置")
				}
				if cfg.MinVersion < tls.VersionTLS12 {
					t.Fatal("最低 TLS 版本不应低于 1.2")
				}
			}
		})
	}
}

// 完整配置下服务器真的能通过 HTTPS 提供服务。
func TestServerServesHTTPS(t *testing.T) {
	certPath, keyPath := selfSignedCert(t)

	udpPort := 34000 + int(atomic.AddInt32(&tlsTestPort, 1))*4
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true,
		"enforce_group_exist": false,
		"tls_cert":            certPath, "tls_key": keyPath,
		"admin_password": "testpass123",
	})
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	ready := make(chan int, 1)
	inst := make(chan *Server, 1)
	go func() {
		_ = Run(Config{
			Port: udpPort, ConfigPath: cfgPath,
			Ready:    func(p int) { ready <- p },
			Instance: func(s *Server) { inst <- s },
			Logf:     func(string, ...any) {},
		})
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("服务器启动超时")
	}
	t.Cleanup(func() {
		select {
		case s := <-inst:
			s.Close()
		case <-time.After(time.Second):
		}
	})

	// 明文 HTTP 访问应当失败（要么拒绝要么返回 TLS 错误），而不是正常响应
	plain := &http.Client{Timeout: 2 * time.Second}
	if resp, err := plain.Get("http://127.0.0.1:" + itoa(webPort) + "/healthz"); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatal("HTTPS 端口不应接受明文 HTTP 请求")
		}
	}

	// HTTPS 访问应当成功（自签证书：跳过校验）。
	//
	// Ready 回调只保证 UDP 已绑定，Web 监听在另一个协程里，因此这里重试等待，
	// 否则测试会因启动顺序而间歇失败。
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	var resp *http.Response
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = client.Get("https://127.0.0.1:" + itoa(webPort) + "/healthz")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("HTTPS 请求失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz 状态=%d，应 200", resp.StatusCode)
	}
	if resp.TLS == nil {
		t.Fatal("响应应经过 TLS")
	}
}

// 证书损坏时启动应报错，且不占用端口。
func TestTLSBadCertRejected(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "bad.pem")
	keyPath := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(certPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTLSConfig(certPath, keyPath); err == nil {
		t.Fatal("损坏的证书应报错")
	}
}

// scheme() 仅用于日志展示，但必须与实际行为一致（否则日志会骗人）。
func TestSchemeMatchesConfig(t *testing.T) {
	if got := scheme(nil); got != "http" {
		t.Fatalf("未配置 TLS 时 scheme 应为 http，实际 %q", got)
	}
	if got := scheme(&tls.Config{}); got != "https" {
		t.Fatalf("配置 TLS 后 scheme 应为 https，实际 %q", got)
	}
}

// 启动错误信息必须可定位（含字段名），否则运维只能猜。
func TestTLSErrorMentionsField(t *testing.T) {
	_, err := loadTLSConfig("only-cert.pem", "")
	if err == nil {
		t.Fatal("应报错")
	}
	if !strings.Contains(err.Error(), "tls_key") && !strings.Contains(err.Error(), "tls_cert") {
		t.Fatalf("错误信息应指明配置字段名，实际: %v", err)
	}
}
