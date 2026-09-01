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
	for i := 0; i < maxSwarmEntries; i++ {
		if msg := r.registerManifestErr(mk(i), "g"); msg != "" {
			t.Fatalf("第 %d 条登记不应被拒: %s", i+1, msg)
		}
	}
	// 超限拒绝
	if msg := r.registerManifestErr(mk(maxSwarmEntries), "g"); msg == "" {
		t.Fatal("超过 swarm 总数上限应被拒绝")
	}
	// 已存在的 fileKey 更新不受上限影响
	if msg := r.registerManifestErr(mk(0), "g"); msg != "" {
		t.Fatalf("既有 fileKey 更新不应被拒: %s", msg)
	}
	// 块哈希超限拒绝
	big := mk(999999)
	big.ChunkHashes = make([]string, maxManifestHashes+1)
	if msg := r.registerManifestErr(big, "g"); msg == "" {
		t.Fatal("块哈希超限应被拒绝")
	}
}

// TestTokenExpiryCleanup 登录 token 过期清理（此前 map 只进不出）。
func TestTokenExpiryCleanup(t *testing.T) {
	tokensMu.Lock()
	for i := 0; i < 600; i++ {
		tokens[strings.Repeat("x", 40)+strconv.Itoa(i)] = time.Now().Add(-time.Hour) // 全部过期
	}
	tokensMu.Unlock()
	newToken() // 触发清理
	tokensMu.Lock()
	n := len(tokens)
	tokensMu.Unlock()
	if n > 16 {
		t.Fatalf("过期 token 未被清理：map 仍有 %d 条", n)
	}
}
