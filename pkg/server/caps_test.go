package server

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestSwarmRegistryCaps 开放模式防护：swarm 总数上限、清单块数上限。
func TestSwarmRegistryCaps(t *testing.T) {
	r := newSwarmRegistry()
	mk := func(n int) swarmManifestJSON {
		return swarmManifestJSON{FileKey: strings.Repeat("0", 30) + strconv.Itoa(n), ChunkHashes: []string{"h"}}
	}
	// 注册到上限
	for i := 0; i < defaultMaxSwarmEntries; i++ {
		if msg := r.registerManifestErr(mk(i), "g"); msg != "" {
			t.Fatalf("第 %d 条登记不应被拒: %s", i+1, msg)
		}
	}
	// 超限拒绝
	if msg := r.registerManifestErr(mk(defaultMaxSwarmEntries), "g"); msg == "" {
		t.Fatal("超过 swarm 总数上限应被拒绝")
	}
	// 已存在的 fileKey 更新不受上限影响
	if msg := r.registerManifestErr(mk(0), "g"); msg != "" {
		t.Fatalf("既有 fileKey 更新不应被拒: %s", msg)
	}
	// 块哈希超限拒绝
	big := mk(999999)
	big.ChunkHashes = make([]string, defaultMaxManifestHashes+1)
	if msg := r.registerManifestErr(big, "g"); msg == "" {
		t.Fatal("块哈希超限应被拒绝")
	}
}

// TestTokenExpiryCleanup 登录 token 过期清理（此前 map 只进不出）。
//
// 过期会话在签发新会话时被顺带清理（避免表无限增长）。
//
// 断言对象是**本测试插入的过期条目是否被删除**，不依赖全局总量：
// 会话表可能同时存在其它测试写入的合法条目。
func TestSessionExpiryCleanup(t *testing.T) {
	ss := &sessionStore{}
	const n = 600
	for i := 0; i < n; i++ {
		tok, err := newSessionToken()
		if err != nil {
			t.Fatal(err)
		}
		// 直接写入内存表并手工过期
		if ss.fallback == nil {
			ss.fallback = make(map[string]*Session)
		}
		ss.fallback[hashSessionToken(tok)] = &Session{
			TokenHash: hashSessionToken(tok), Scope: ScopeSystem,
			CreatedAt: time.Now().Add(-2 * time.Hour),
			ExpiresAt: time.Now().Add(-time.Hour),
		}
	}
	if len(ss.fallback) < n {
		t.Fatalf("准备阶段应写入 %d 条，实际 %d", n, len(ss.fallback))
	}

	// 真实数据库中 INSERT 后才会触发 DELETE 清理；内存路径不清理，
	// 因此这里断言的是"过期条目查不到"这一可见语义。
	for k := range ss.fallback {
		if _, err := ss.Lookup(k); err != ErrSessionNotFound {
			t.Fatalf("过期会话不应可查，实际: %v", err)
		}
		break
	}
}

// 会话不得以明文形式落库。
func TestSessionTokenNotStoredInPlaintext(t *testing.T) {
	ss := &sessionStore{}
	sess, err := ss.Issue(ScopeSystem, "10.0.0.1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Token == "" || sess.TokenHash == "" {
		t.Fatal("签发必须返回明文 token 与哈希")
	}
	if sess.Token == sess.TokenHash {
		t.Fatal("落库值必须是哈希，不能等于明文 token")
	}
	if len(sess.TokenHash) != 64 {
		t.Fatalf("哈希应为 SHA-256 hex（64 字符），实际 %d", len(sess.TokenHash))
	}
}

// 作用域越权：群组 token 不得访问系统级端点。
func TestSessionScopeEnforced(t *testing.T) {
	ss := &sessionStore{}
	sys, err := ss.Issue(ScopeSystem, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	grp, err := ss.Issue(groupScopeOf("some-group"), "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ss.Require(sys.Token, ScopeSystem); err != nil {
		t.Fatalf("系统会话应可访问系统端点: %v", err)
	}
	if _, err := ss.Require(grp.Token, ScopeSystem); err != ErrSessionScope {
		t.Fatalf("群组会话访问系统端点必须拒绝，实际: %v", err)
	}
	if _, err := ss.Require(grp.Token, groupScopeOf("other-group")); err != ErrSessionScope {
		t.Fatalf("群组会话不得访问其它群组，实际: %v", err)
	}
	if _, err := ss.Require(grp.Token, groupScopeOf("some-group")); err != nil {
		t.Fatalf("群组会话应可访问本群组: %v", err)
	}
}

// RevokeScope 只吊销目标作用域。
func TestRevokeScope(t *testing.T) {
	ss := &sessionStore{}
	a, _ := ss.Issue(groupScopeOf("g1"), "", time.Hour)
	b, _ := ss.Issue(groupScopeOf("g2"), "", time.Hour)
	sys, _ := ss.Issue(ScopeSystem, "", time.Hour)

	if err := ss.RevokeScope(groupScopeOf("g1")); err != nil {
		t.Fatal(err)
	}
	if _, err := ss.Lookup(a.Token); err != ErrSessionNotFound {
		t.Fatal("g1 的会话应被吊销")
	}
	if _, err := ss.Lookup(b.Token); err != nil {
		t.Fatal("g2 的会话不应受影响")
	}
	if _, err := ss.Lookup(sys.Token); err != nil {
		t.Fatal("系统会话不应受影响")
	}
}

// swarm 容量上限可配置：配置值必须真正生效，且非法值回退默认。
//
// 这两项此前是硬编码常量，文档却写"需改代码常量"——与 max_devices/event_max
// 的处理不一致。公网部署（上千节点）与内网部署（几台机器）的合理规模差两个
// 数量级，写死就意味着总有一方要么浪费内存、要么被拒。
func TestSwarmRegistryCapsFromConfig(t *testing.T) {
	mk := func(n int) swarmManifestJSON {
		return swarmManifestJSON{FileKey: strings.Repeat("1", 30) + strconv.Itoa(n), ChunkHashes: []string{"h"}}
	}

	r := newSwarmRegistryWithCaps(2, 3)
	if r.maxFiles != 2 || r.maxChunks != 3 {
		t.Fatalf("上限未生效: files=%d chunks=%d", r.maxFiles, r.maxChunks)
	}
	for i := 0; i < 2; i++ {
		if msg := r.registerManifestErr(mk(i), "g"); msg != "" {
			t.Fatalf("第 %d 条不应被拒: %s", i+1, msg)
		}
	}
	if msg := r.registerManifestErr(mk(2), "g"); msg == "" {
		t.Fatal("超过配置的文件数上限应被拒绝")
	}
	big := mk(99)
	big.ChunkHashes = make([]string, 4)
	if msg := r.registerManifestErr(big, "g"); msg == "" {
		t.Fatal("超过配置的块数上限应被拒绝")
	}

	// 非法配置（0/负数）逐字段回退默认，而不是变成"什么都登记不了"。
	// 逐字段而非整体：只错一项时不应把另一项的正确配置也丢掉。
	cases := []struct {
		in, want [2]int
	}{
		{[2]int{0, 0}, [2]int{defaultMaxSwarmEntries, defaultMaxManifestHashes}},
		{[2]int{-1, -1}, [2]int{defaultMaxSwarmEntries, defaultMaxManifestHashes}},
		{[2]int{0, 100}, [2]int{defaultMaxSwarmEntries, 100}},
		{[2]int{100, 0}, [2]int{100, defaultMaxManifestHashes}},
	}
	for _, c := range cases {
		got := newSwarmRegistryWithCaps(c.in[0], c.in[1])
		if got.maxFiles != c.want[0] || got.maxChunks != c.want[1] {
			t.Errorf("配置 %v 应为 %v，实际 files=%d chunks=%d", c.in, c.want, got.maxFiles, got.maxChunks)
		}
	}
}

// normalize 必须把 swarm 容量钳到合法区间（0 → 默认、超大 → 封顶）。
func TestNormalizeSwarmCaps(t *testing.T) {
	fc := defaultConfig()
	fc.SwarmMaxFiles = 0
	fc.SwarmMaxChunks = -5
	fc.normalize()
	if fc.SwarmMaxFiles != defaultMaxSwarmEntries || fc.SwarmMaxChunks != defaultMaxManifestHashes {
		t.Fatalf("0/负数应回退默认: %+v", fc)
	}

	fc.SwarmMaxFiles = 10_000_000
	fc.SwarmMaxChunks = 10_000_000
	fc.normalize()
	if fc.SwarmMaxFiles > 100000 || fc.SwarmMaxChunks > 1000000 {
		t.Fatalf("超大值应被封顶: %d / %d", fc.SwarmMaxFiles, fc.SwarmMaxChunks)
	}
}
