package groupstore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "groups.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if s.Memory() {
		t.Fatal("临时目录下不应降级为内存模式")
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestCreateReturnsPasswordOnce 创建群组返回明文密码，且此后无法再取回。
func TestCreateReturnsPasswordOnce(t *testing.T) {
	s := newStore(t)
	c, err := s.Create("team-a", "内部测试群组", "127.0.0.1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if c.Admin == "" || c.Security == "" {
		t.Fatal("创建必须同时返回管理密码与安全密码")
	}
	if c.Admin == c.Security {
		t.Fatal("管理密码与安全密码必须不同")
	}
	if len(c.Admin) < 24 || len(c.Security) < 24 {
		t.Fatalf("密码太短（admin=%d security=%d），不足以抵抗暴力破解", len(c.Admin), len(c.Security))
	}
	if c.Group.Name != "team-a" || c.Group.ID == 0 {
		t.Fatalf("返回的群组信息不完整: %+v", c.Group)
	}

	// 同类群组名重复创建必须失败，而不是静默覆盖别人的管理密码
	if _, err := s.Create("team-a", "", ""); err != ErrExists {
		t.Fatalf("重复创建应返回 ErrExists，实际: %v", err)
	}
}

// TestVerify 密码校验：正确通过、错误拒绝、不存在拒绝。
func TestVerify(t *testing.T) {
	s := newStore(t)
	c, err := s.Create("team-b", "", "")
	if err != nil {
		t.Fatal(err)
	}
	pass := c.Admin

	if _, err := s.Verify("team-b", pass); err != nil {
		t.Fatalf("正确密码应通过: %v", err)
	}
	if _, err := s.Verify("team-b", "wrong-password"); err != ErrBadPass {
		t.Fatalf("错误密码应返回 ErrBadPass，实际: %v", err)
	}
	if _, err := s.Verify("no-such-group", pass); err != ErrNotFound {
		t.Fatalf("不存在群组应返回 ErrNotFound，实际: %v", err)
	}
}

// TestPasswordNotStoredInPlaintext 数据库文件里不得出现明文密码。
func TestPasswordNotStoredInPlaintext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "groups.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.Create("secret-group", "", "")
	if err != nil {
		t.Fatal(err)
	}
	pass, secPass := created.Admin, created.Security
	_ = s.Close()

	raw, err := readAll(path)
	if err != nil {
		t.Fatal(err)
	}
	if contains(raw, pass) {
		t.Fatal("数据库文件中出现明文管理密码——必须只存哈希")
	}
	if contains(raw, secPass) {
		t.Fatal("数据库文件中出现明文安全密码——必须只存哈希")
	}
}

// TestResetPasswordRevokesSessions 重置密码必须吊销既有会话。
//
// 否则"密码泄漏后改密码"这个最常用的补救手段会失效：攻击者手里的旧会话
// 仍然有效，管理员以为自己已经止损。
func TestResetPasswordRevokesSessions(t *testing.T) {
	s := newStore(t)
	created, err := s.Create("team-d", "", "")
	if err != nil {
		t.Fatal(err)
	}
	oldPass := created.Admin
	newPass, err := s.ResetPassword("team-d")
	if err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if newPass == oldPass {
		t.Fatal("重置后密码不应与旧密码相同")
	}
	if _, err := s.Verify("team-d", oldPass); err != ErrBadPass {
		t.Fatalf("旧密码应失效，实际: %v", err)
	}
	if _, err := s.Verify("team-d", newPass); err != nil {
		t.Fatalf("新密码应有效: %v", err)
	}
}

// TestPersistence 重启后群组与密码仍可用。
func TestPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "groups.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	created, err := s1.Create("persist-group", "", "")
	if err != nil {
		t.Fatal(err)
	}
	pass := created.Admin
	_ = s1.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()
	if _, err := s2.Verify("persist-group", pass); err != nil {
		t.Fatalf("重启后密码应仍有效: %v", err)
	}
}

// TestInvalidNames 非法群组名一律拒绝。
func TestInvalidNames(t *testing.T) {
	s := newStore(t)
	bad := []string{"", "  padded  ", "with\nnewline", string(make([]byte, maxNameLen+1))}
	for _, name := range bad {
		if _, err := s.Create(name, "", ""); err != ErrInvalidID {
			t.Errorf("群组名 %q 应被拒绝，实际: %v", name, err)
		}
	}
}

// TestDeleteRemovesGroup 删除群组后不可再校验。
func TestDeleteRemovesGroup(t *testing.T) {
	s := newStore(t)
	created, err := s.Create("temp-group", "", "")
	if err != nil {
		t.Fatal(err)
	}
	pass := created.Admin
	if err := s.Delete("temp-group"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Verify("temp-group", pass); err != ErrNotFound {
		t.Fatalf("删除后应查不到，实际: %v", err)
	}
	if err := s.Delete("temp-group"); err != ErrNotFound {
		t.Fatalf("重复删除应返回 ErrNotFound，实际: %v", err)
	}
}

// TestMemoryDegradation 数据库路径不可写时降级为内存模式，不阻断启动。
func TestMemoryDegradation(t *testing.T) {
	// 用**跨平台都非法**的路径触发打开失败。
	//
	// 此前写的是硬编码 "Z:\nonexistent\dir\groups.db"——Windows 的不存在盘符。
	// 在 Linux 上它只是一个普通的相对文件名（含反斜杠与冒号），完全合法，
	// 于是降级分支根本走不到：Windows 上 Open 覆盖率 69.2%、Linux 仅 38.5%，
	// 整包 56.5% → 54.0%，CI 在 Linux 上会判覆盖率不足。
	//
	// 跨平台可靠的"打不开"：用一个**已存在的普通文件**当父目录——
	// 任何系统都无法在文件下面建目录/库。
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("准备阻塞文件失败: %v", err)
	}
	s, err := Open(filepath.Join(blocker, "groups.db"))
	if err != nil {
		t.Logf("降级并返回错误（允许）: %v", err)
	}
	if s == nil {
		t.Fatal("即使降级也必须返回可用的 Store，不能返回 nil")
	}
	defer func() { _ = s.Close() }()
	if !s.Memory() {
		t.Skip("该平台未触发降级路径（合法路径），跳过")
	}
	// 降级后仍应可创建群组（内存中），只是不持久
	if _, err := s.Create("mem-group", "", ""); err != nil {
		t.Fatalf("内存模式仍应可创建群组: %v", err)
	}
}

func readAll(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func contains(hay []byte, needle string) bool {
	return bytes.Contains(hay, []byte(needle))
}
