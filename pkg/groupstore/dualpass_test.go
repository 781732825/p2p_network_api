package groupstore

import (
	"path/filepath"
	"testing"
)

// 双密码模型的核心约束：安全密码只能重置管理密码，不能登录。
// 若这条被破坏，"把凭据交给运维保管"就等于把群组拱手让人。
func TestSecurityPasswordCannotLogin(t *testing.T) {
	s := newStore(t)
	c, err := s.Create("dual-pass", "", "")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.Verify("dual-pass", c.Security); err != ErrBadPass {
		t.Fatalf("安全密码不得用于登录，实际: %v", err)
	}
	// 反向同样成立：管理密码不能当安全密码用
	if _, err := s.RecoverAdmin("dual-pass", c.Admin); err != ErrBadSecurity {
		t.Fatalf("管理密码不得用于重置，实际: %v", err)
	}
}

// TestRecoverAdminWithSecurity 安全密码重置管理密码的完整流程。
func TestRecoverAdminWithSecurity(t *testing.T) {
	s := newStore(t)
	c, err := s.Create("recover-me", "", "")
	if err != nil {
		t.Fatal(err)
	}

	newAdmin, err := s.RecoverAdmin("recover-me", c.Security)
	if err != nil {
		t.Fatalf("RecoverAdmin: %v", err)
	}
	if newAdmin == c.Admin {
		t.Fatal("重置后的管理密码不应与旧密码相同")
	}
	if _, err := s.Verify("recover-me", newAdmin); err != nil {
		t.Fatalf("新管理密码应可登录: %v", err)
	}
	if _, err := s.Verify("recover-me", c.Admin); err != ErrBadPass {
		t.Fatalf("旧管理密码应失效，实际: %v", err)
	}
	// 安全密码本身不变：可以反复用于恢复
	if _, err := s.RecoverAdmin("recover-me", c.Security); err != nil {
		t.Fatalf("安全密码应可重复使用: %v", err)
	}
}

// TestChangeSecurity 修改安全密码需要旧值。
func TestChangeSecurity(t *testing.T) {
	s := newStore(t)
	c, err := s.Create("sec-change", "", "")
	if err != nil {
		t.Fatal(err)
	}

	if err := s.ChangeSecurity("sec-change", "wrong-old", "newsecurity123"); err != ErrBadSecurity {
		t.Fatalf("旧安全密码错误应拒绝，实际: %v", err)
	}
	if err := s.ChangeSecurity("sec-change", c.Security, "short"); err != ErrWeakSecurity {
		t.Fatalf("过短的新安全密码应拒绝，实际: %v", err)
	}
	if err := s.ChangeSecurity("sec-change", c.Security, "newsecurity123"); err != nil {
		t.Fatalf("ChangeSecurity: %v", err)
	}
	// 旧安全密码失效，新安全密码可用
	if _, err := s.RecoverAdmin("sec-change", c.Security); err != ErrBadSecurity {
		t.Fatalf("旧安全密码应失效，实际: %v", err)
	}
	if _, err := s.RecoverAdmin("sec-change", "newsecurity123"); err != nil {
		t.Fatalf("新安全密码应可用: %v", err)
	}
}

// TestExists 群组存在性查询（客户端加入前的准入校验依赖它）。
func TestExists(t *testing.T) {
	s := newStore(t)
	if s.Exists("nope") {
		t.Fatal("未创建的群组不应存在")
	}
	if _, err := s.Create("here", "", ""); err != nil {
		t.Fatal(err)
	}
	if !s.Exists("here") {
		t.Fatal("已创建的群组应存在")
	}
}

// TestMigrateLegacyDB 历史库（无 security_hash 列）能平滑升级。
//
// 老版本的 groups 表只有 admin_hash。直接建新表会丢数据，
// 必须走 ALTER 迁移并让存量群组保持可登录（只是暂时没有安全密码）。
func TestMigrateLegacyDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")

	// 手工建一个旧版结构的库。
	// 先用 Open 拿到连接（migrate 会建出**新**表结构），再删表重建为旧结构——
	// 这样最终落盘的就是一个真实的老版本数据库。
	old, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`DROP TABLE IF EXISTS groups`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`CREATE TABLE groups (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		admin_hash TEXT NOT NULL,
		admin_note TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		created_by TEXT NOT NULL DEFAULT '',
		disabled INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		t.Fatal(err)
	}
	// 注意：旧库没有 schema_version 表，迁移必须容忍
	if _, err := old.db.Exec(
		`INSERT INTO groups(name, admin_hash, created_at) VALUES(?,?,?)`,
		"legacy-group", hashPassword("legacy-group", "oldpassword"), 1700000000); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	// 用新版本打开：应自动补列
	fresh, err := Open(path)
	if err != nil {
		t.Fatalf("打开旧库: %v", err)
	}
	defer func() { _ = fresh.Close() }()

	if _, err := fresh.Verify("legacy-group", "oldpassword"); err != nil {
		t.Fatalf("迁移后存量群组应仍可登录: %v", err)
	}
	if fresh.HasSecurity("legacy-group") {
		t.Fatal("存量群组不应凭空拥有安全密码")
	}
	if _, err := fresh.RecoverAdmin("legacy-group", "anything"); err != ErrNoSecurity {
		t.Fatalf("无安全密码的群组应返回 ErrNoSecurity，实际: %v", err)
	}
}
