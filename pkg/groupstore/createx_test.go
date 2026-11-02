package groupstore

import (
	"errors"
	"strings"
	"testing"
)

// CreateEx：用户自选密码的创建路径（管理台"自建群组"表单）。
func TestCreateExWithChosenPasswords(t *testing.T) {
	s := newStore(t)

	admin, sec := "MyAdminPass123", "MySecurityPass456"
	c, err := s.CreateEx("mygroup", "备注", "web-ui", admin, sec)
	if err != nil {
		t.Fatal(err)
	}
	if c.Admin != admin || c.Security != sec {
		t.Fatalf("返回的密码应与输入一致: %+v", c)
	}

	// 用自选管理密码能登录
	if _, err := s.Verify("mygroup", admin); err != nil {
		t.Fatalf("自选管理密码应可登录: %v", err)
	}
	// 安全密码不能登录（双密码模型的核心约束）
	if _, err := s.Verify("mygroup", sec); err == nil {
		t.Fatal("安全密码不得用于登录")
	}
	// 安全密码能恢复
	newAdmin, err := s.RecoverAdmin("mygroup", sec)
	if err != nil {
		t.Fatalf("安全密码应可恢复: %v", err)
	}
	if _, err := s.Verify("mygroup", newAdmin); err != nil {
		t.Fatalf("恢复后的新管理密码应可登录: %v", err)
	}
	// 旧管理密码失效
	if _, err := s.Verify("mygroup", admin); err == nil {
		t.Fatal("恢复后旧管理密码应失效")
	}
}

// 两个密码相同必须拒绝：否则"安全密码仅用于恢复"的隔离意义消失。
func TestCreateExRejectsSamePassword(t *testing.T) {
	s := newStore(t)
	if _, err := s.CreateEx("g", "", "t", "samePass123", "samePass123"); !errors.Is(err, ErrSamePassword) {
		t.Fatalf("应返回 ErrSamePassword，实际 %v", err)
	}
}

// 空密码必须拒绝（服务器不生成密码的路径下，空密码等于无凭据）。
func TestCreateExRejectsEmptyPassword(t *testing.T) {
	s := newStore(t)
	for _, c := range [][2]string{{"", "sec12345"}, {"admin1234", ""}, {"", ""}} {
		if _, err := s.CreateEx("g", "", "t", c[0], c[1]); !errors.Is(err, ErrWeakSecurity) {
			t.Errorf("密码对 %v 应被拒，实际 %v", c, err)
		}
	}
}

// 非法群组名与重名沿用 Create 的语义。
func TestCreateExNameValidation(t *testing.T) {
	s := newStore(t)
	if _, err := s.CreateEx("", "", "t", "a1234567", "b1234567"); !errors.Is(err, ErrInvalidID) {
		t.Errorf("空名应 ErrInvalidID，实际 %v", err)
	}
	if _, err := s.CreateEx(strings.Repeat("x", maxNameLen+1), "", "t", "a1234567", "b1234567"); !errors.Is(err, ErrInvalidID) {
		t.Errorf("超长名应 ErrInvalidID，实际 %v", err)
	}
	if _, err := s.CreateEx("g", "", "t", "a1234567", "b1234567"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateEx("g", "", "t", "a1234567", "b1234567"); !errors.Is(err, ErrExists) {
		t.Errorf("重名应 ErrExists，实际 %v", err)
	}
}

// 密码必须按群组名加盐：同密码在不同群组产生不同哈希，
// 否则库泄漏后能直接看出"这两个群组用同一个密码"。
func TestPasswordHashSaltPerGroup(t *testing.T) {
	s := newStore(t)
	pw := "SharedPassword1"
	if _, err := s.CreateEx("alpha", "", "t", pw, "OtherSec1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateEx("beta", "", "t", pw, "OtherSec2"); err != nil {
		t.Fatal(err)
	}
	h1, h2 := hashPassword("alpha", pw), hashPassword("beta", pw)
	if h1 == h2 {
		t.Fatal("同一密码在不同群组必须产生不同哈希（按群组名加盐）")
	}
	// 但各自都要能验证通过
	if _, err := s.Verify("alpha", pw); err != nil {
		t.Error(err)
	}
	if _, err := s.Verify("beta", pw); err != nil {
		t.Error(err)
	}
	// 跨群组使用必须失败
	if _, err := s.Verify("alpha", pw+"x"); err == nil {
		t.Error("错误密码不得通过")
	}
}
