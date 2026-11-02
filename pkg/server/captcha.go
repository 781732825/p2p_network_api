package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// 图形/算术验证码。
//
// 为什么需要它：`/api/group/create` 是**公开端点**（无需登录，否则第一次
// 使用的人没法建群）。它已被 group_create_key 保护，但那是一把静态共享密钥——
// 一旦泄漏或被猜到，攻击者可以无限制批量创建群组，把群组表打满。
// 验证码提供第二道**每次都要付代价**的闸：脚本必须来回两次请求并算题。
//
// 设计取舍（刻意简单）：
//   - 算术题而非图片：不需要引入图像库/字体，也不存在 OCR 绕过理解成本；
//     对"批量创建"这类低频滥用足够，本项目的威胁模型里没有专业打码平台。
//   - 一次性 + 短 TTL + 与 IP 绑定：三个约束同时失效才能重放。
//   - 服务端不保存明文答案，只存哈希对应的期望值（题目里含答案，但只在
//     首次下发时出现；服务端存的是 challenge id → 期望答案）。
//
// 注意：验证码只是**提高批量滥用成本**，不是认证。真正的准入控制仍是
// group_create_key 与（可选的）关闭公开创建。

const (
	captchaTTL       = 3 * time.Minute
	captchaMaxLive   = 4096 // 存活 challenge 上限，防内存耗尽
	captchaMaxPerIP  = 32   // 单 IP 同时持有上限
	captchaMinAnswer = 0
	captchaMaxAnswer = 999
)

type captchaEntry struct {
	answer  int
	ip      string
	expires time.Time
}

type captchaStore struct {
	mu    sync.Mutex
	items map[string]*captchaEntry
	perIP map[string]int
	maxT  int // 测试可注入更短的 TTL
}

func newCaptchaStore() *captchaStore {
	return &captchaStore{items: make(map[string]*captchaEntry), perIP: make(map[string]int), maxT: int(captchaTTL.Seconds())}
}

// Issue 生成一道题并返回 (challengeID, 题目文本)。
//
// 题目形如 "37 + 58 = ?"，答案 0~999。减法结果不会为负（客户端是普通用户，
// 负数输入体验差）。
func (c *captchaStore) Issue(ip string) (id, question string, err error) {
	a, b, op, ans, err := randomProblem()
	if err != nil {
		return "", "", err
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return "", "", err
	}
	id = hex.EncodeToString(idBytes)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked(time.Now())
	if len(c.items) >= captchaMaxLive {
		return "", "", fmt.Errorf("captcha: 请求过多，请稍后再试")
	}
	if c.perIP[ip] >= captchaMaxPerIP {
		return "", "", fmt.Errorf("captcha: 请求过多，请稍后再试")
	}
	c.items[id] = &captchaEntry{answer: ans, ip: ip, expires: time.Now().Add(time.Duration(c.maxT) * time.Second)}
	c.perIP[ip]++
	return id, fmt.Sprintf("%d %s %d = ?", a, op, b), nil
}

// Verify 校验并**立即销毁**该 challenge（无论对错）。
//
// 一次性是核心：允许重复尝试就等于把 1000 种可能变成可爆破的。
func (c *captchaStore) Verify(id, ip string, answer int) bool {
	if id == "" {
		return false
	}
	c.mu.Lock()
	e, ok := c.items[id]
	if ok {
		delete(c.items, id)
		if c.perIP[e.ip] > 0 {
			c.perIP[e.ip]--
		}
	}
	c.mu.Unlock()

	if !ok || time.Now().After(e.expires) {
		return false
	}
	// 绑定 IP：防止"自己解题、把 id+答案给别人批量用"
	if subtle.ConstantTimeCompare([]byte(e.ip), []byte(ip)) != 1 {
		return false
	}
	return answer == e.answer
}

// sweepLocked 清理过期条目。调用方必须持锁。
func (c *captchaStore) sweepLocked(now time.Time) {
	for id, e := range c.items {
		if now.After(e.expires) {
			delete(c.items, id)
			if c.perIP[e.ip] > 0 {
				c.perIP[e.ip]--
			}
		}
	}
}

// randomProblem 生成 a + b 或 a - b（结果非负且 ≤ 999）。
func randomProblem() (a, b int, op string, answer int, err error) {
	buf := make([]byte, 2)
	if _, err = rand.Read(buf); err != nil {
		return
	}
	switch buf[1] % 2 {
	case 0:
		a = int(buf[0]) % 500
		b = int(buf[1]) % 500
		return a, b, "+", a + b, nil
	default:
		a = int(buf[0]) % 999
		b = int(buf[1]) % (a + 1) // b <= a，结果非负
		return a, b, "-", a - b, nil
	}
}

// captchas 惰性拿到验证码存储（与其它惰性结构一致：只在用到时才分配）。
func (s *Server) captchas() *captchaStore {
	s.captchaMu.Lock()
	defer s.captchaMu.Unlock()
	if s.captcha == nil {
		s.captcha = newCaptchaStore()
	}
	return s.captcha
}

// apiGroupCaptcha 下发一道验证码题。
//
// 响应：{challenge, question}
//   - challenge：一次性 id，创建群组时回传
//   - question ：人读题目，例如 "37 + 58 = ?"
//
// 不返回答案（废话），也不返回图片：算术题在这个威胁模型下足够，
// 且不需要引入图像库。
func (s *Server) apiGroupCaptcha(w http.ResponseWriter, r *http.Request) {
	id, q, err := s.captchas().Issue(s.clientIP(r))
	if err != nil {
		// 上限触发：给 429，让前端提示"稍后再试"而不是"服务器错误"
		http.Error(w, `{"error":"请求过多，请稍后再试"}`, http.StatusTooManyRequests)
		return
	}
	writeJSON(w, map[string]any{
		"challenge":  id,
		"question":   q,
		"expires_in": int(captchaTTL.Seconds()),
	})
}
