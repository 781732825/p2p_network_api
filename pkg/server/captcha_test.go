package server

import (
	"strconv"
	"strings"
	"testing"
)

// 一旦签发就能解出的正常路径。
func TestCaptchaIssueAndVerify(t *testing.T) {
	c := newCaptchaStore()
	id, q, err := c.Issue("1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	if id == "" || q == "" {
		t.Fatal("应返回 challenge id 与题目")
	}
	if !strings.Contains(q, "=") {
		t.Fatalf("题目应形如 \"a + b = ?\"，实际 %q", q)
	}
	ans := solveQuestion(t, q)
	if !c.Verify(id, "1.2.3.4", ans) {
		t.Fatal("正确答案应通过")
	}
}

// 一次性：解过一次后同一个 challenge 不能再验（无论答案对错）。
// 允许重复尝试等于把 1000 种可能变成可爆破的。
func TestCaptchaIsOneShot(t *testing.T) {
	c := newCaptchaStore()
	id, q, _ := c.Issue("1.2.3.4")
	ans := solveQuestion(t, q)

	if c.Verify(id, "1.2.3.4", ans+1) {
		t.Fatal("错误答案不应通过")
	}
	// 已经销毁了：即使现在给正确答案也不行
	if c.Verify(id, "1.2.3.4", ans) {
		t.Fatal("同一个 challenge 不得二次使用（一次性）")
	}
}

// 绑定 IP：自己解题后把 id+答案交给别人批量用必须失败。
func TestCaptchaBoundToIP(t *testing.T) {
	c := newCaptchaStore()
	id, q, _ := c.Issue("1.2.3.4")
	ans := solveQuestion(t, q)
	if c.Verify(id, "9.9.9.9", ans) {
		t.Fatal("换了 IP 就不得通过")
	}
}

// 不存在的 id 必须安全返回 false（不得 panic）。
func TestCaptchaUnknownID(t *testing.T) {
	c := newCaptchaStore()
	for _, id := range []string{"", "deadbeef", strings.Repeat("f", 32)} {
		if c.Verify(id, "1.2.3.4", 0) {
			t.Errorf("未知 id %q 不应通过", id)
		}
	}
}

// 单 IP 并发上限：防止一个来源把 challenge 表打满。
func TestCaptchaPerIPLimit(t *testing.T) {
	c := newCaptchaStore()
	for i := 0; i < captchaMaxPerIP; i++ {
		if _, _, err := c.Issue("same-ip"); err != nil {
			t.Fatalf("第 %d 次应成功: %v", i+1, err)
		}
	}
	if _, _, err := c.Issue("same-ip"); err == nil {
		t.Fatal("超过单 IP 上限应被拒")
	}
	// 另一个 IP 不受影响（否则一个人能锁死所有人）
	if _, _, err := c.Issue("other-ip"); err != nil {
		t.Fatalf("其他 IP 不应受影响: %v", err)
	}
}

// 验证通过后计数要归还，否则连续解 32 次就被永久挡住。
func TestCaptchaCountReleasedAfterVerify(t *testing.T) {
	c := newCaptchaStore()
	for round := 0; round < captchaMaxPerIP*2; round++ {
		id, q, err := c.Issue("ip")
		if err != nil {
			t.Fatalf("第 %d 轮签发失败（计数未归还？）: %v", round+1, err)
		}
		if !c.Verify(id, "ip", solveQuestion(t, q)) {
			t.Fatalf("第 %d 轮验证失败", round+1)
		}
	}
}

// 过期必须失效。
func TestCaptchaExpiry(t *testing.T) {
	c := newCaptchaStore()
	c.maxT = -1 // 已过期（0 会被算成"恰好现在"，边界不稳）
	id, q, err := c.Issue("ip")
	if err != nil {
		t.Fatal(err)
	}
	ans := solveQuestion(t, q)
	if c.Verify(id, "ip", ans) {
		t.Fatal("过期 challenge 不得通过")
	}
}

// 题目生成：结果必须非负且在合理范围（客户端是普通用户，负数体验差）。
func TestRandomProblemRange(t *testing.T) {
	for i := 0; i < 2000; i++ {
		a, b, op, ans, err := randomProblem()
		if err != nil {
			t.Fatal(err)
		}
		if op != "+" && op != "-" {
			t.Fatalf("未知运算符 %q", op)
		}
		if op == "+" && a+b != ans {
			t.Fatalf("%d + %d != %d", a, b, ans)
		}
		if op == "-" && (a-b != ans || ans < 0) {
			t.Fatalf("%d - %d != %d（或结果为负）", a, b, ans)
		}
		if ans < captchaMinAnswer || ans > captchaMaxAnswer {
			t.Fatalf("答案 %d 超出 %d~%d", ans, captchaMinAnswer, captchaMaxAnswer)
		}
	}
}

// solveQuestion 解析 "a op b = ?" 并算出答案（测试辅助）。
func solveQuestion(t *testing.T, q string) int {
	t.Helper()
	q = strings.TrimSuffix(strings.TrimSpace(q), "= ?")
	fields := strings.Fields(q)
	if len(fields) != 3 {
		t.Fatalf("题目格式不符: %q", q)
	}
	a, err1 := strconv.Atoi(fields[0])
	b, err2 := strconv.Atoi(fields[2])
	if err1 != nil || err2 != nil {
		t.Fatalf("题目数字解析失败: %q", q)
	}
	if fields[1] == "+" {
		return a + b
	}
	return a - b
}
