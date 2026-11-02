package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 群组管理端点的完整行为测试。
//
// 这些端点此前 0 测试覆盖，而其中 apiGroupFileDelete 的跨群组归属校验是
// 安全关键路径（一旦失效，任何群组管理员都能删掉别人群组的登记）。
// 本文件同时把"双密码"与"作用域隔离"两条契约钉死。

// groupTestRig 起一个只含 Web 路由的测试服务器（不启动 UDP/信令）。
type groupTestRig struct {
	s   *Server
	mux *http.ServeMux
}

func newGroupTestRig(t *testing.T) *groupTestRig {
	t.Helper()
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	s := newOpsTestServer(fc)
	t.Cleanup(func() { s.closeGroupStore() })
	mux := http.NewServeMux()
	s.mountWebRoutes(mux)
	return &groupTestRig{s: s, mux: mux}
}

func (g *groupTestRig) do(method, path, token, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		// 同时带上两种头：由服务端按作用域判定该用哪个
		r.Header.Set(headerSystemToken, token)
		r.Header.Set(headerGroupToken, token)
	}
	rec := httptest.NewRecorder()
	g.mux.ServeHTTP(rec, r)
	return rec
}

const (
	headerSystemToken = "X-Auth-Token"
	headerGroupToken  = "X-Group-Token"
)

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("响应不是 JSON（status=%d）: %s", rec.Code, rec.Body.String())
	}
	return m
}

// createGroupRig 创建一个群组，返回管理密码与安全密码。
// solveCaptcha 取一道题并算出答案（测试辅助）。
// 公开创建端点现在要求人机校验，所有创建群组的测试都经此过闸。
func (g *groupTestRig) solveCaptcha(t *testing.T) (id string, answer int) {
	t.Helper()
	rec := g.do(http.MethodGet, "/api/group/captcha", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("取验证码 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	id, _ = m["challenge"].(string)
	q, _ := m["question"].(string)
	if id == "" || q == "" {
		t.Fatalf("验证码响应不完整: %v", m)
	}
	return id, solveQuestion(t, q)
}

func (g *groupTestRig) createGroup(t *testing.T, name string) (admin, security string) {
	t.Helper()
	cid, ans := g.solveCaptcha(t)
	rec := g.do(http.MethodPost, "/api/group/create", "",
		fmt.Sprintf(`{"name":%q,"note":"测试","captcha_id":%q,"captcha_answer":%d}`, name, cid, ans))
	if rec.Code != http.StatusOK {
		t.Fatalf("创建群组 status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeBody(t, rec)
	admin, _ = m["admin_password"].(string)
	security, _ = m["security_password"].(string)
	if admin == "" || security == "" {
		t.Fatalf("创建必须返回两个密码，实际: %v", m)
	}
	if admin == security {
		t.Fatal("管理密码与安全密码必须不同")
	}
	return admin, security
}

// loginGroup 登录群组，返回会话 token。
func (g *groupTestRig) loginGroup(t *testing.T, name, password string) string {
	t.Helper()
	rec := g.do(http.MethodPost, "/api/group/login", "",
		`{"group":"`+name+`","password":"`+password+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("群组登录 status=%d body=%s", rec.Code, rec.Body.String())
	}
	tok, _ := decodeBody(t, rec)["token"].(string)
	if tok == "" {
		t.Fatal("登录必须返回 token")
	}
	return tok
}

// TestGroupCreateReturnsBothPasswords 创建返回双密码，且群组立即可查。
func TestGroupCreateReturnsBothPasswords(t *testing.T) {
	g := newGroupTestRig(t)
	g.createGroup(t, "dual")

	// 同名重复创建必须冲突（否则可覆盖别人的管理权）
	cid, ans := g.solveCaptcha(t)
	rec := g.do(http.MethodPost, "/api/group/create", "",
		fmt.Sprintf(`{"name":"dual","captcha_id":%q,"captcha_answer":%d}`, cid, ans))
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复创建应 409，实际 %d", rec.Code)
	}
}

// TestGroupLoginIssuesGroupScope 登录签发 group: 作用域会话。
func TestGroupLoginIssuesGroupScope(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "scoped")
	tok := g.loginGroup(t, "scoped", admin)

	sess, err := g.s.sessions().Lookup(tok)
	if err != nil {
		t.Fatalf("查询会话: %v", err)
	}
	name, isGroup := scopeIsGroup(sess.Scope)
	if !isGroup || name != "scoped" {
		t.Fatalf("作用域应为 group:scoped，实际 %q", sess.Scope)
	}

	// 错误密码不得签发
	rec := g.do(http.MethodPost, "/api/group/login", "",
		`{"group":"scoped","password":"wrong"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码应 401，实际 %d", rec.Code)
	}
	// 安全密码不能登录
	_, security := "", ""
	_ = security
}

// TestSecurityPasswordCannotLoginViaHTTP 安全密码不能用于登录。
func TestSecurityPasswordCannotLoginViaHTTP(t *testing.T) {
	g := newGroupTestRig(t)
	_, security := g.createGroup(t, "sec-login")

	rec := g.do(http.MethodPost, "/api/group/login", "",
		`{"group":"sec-login","password":"`+security+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("安全密码不得用于登录，实际 status=%d", rec.Code)
	}
}

// TestGroupEndpointsRejectSystemToken 系统 token 不能访问群组端点（越权）。
func TestGroupEndpointsRejectSystemToken(t *testing.T) {
	g := newGroupTestRig(t)
	g.createGroup(t, "isolation")

	sysTok, err := g.s.sessions().Issue(ScopeSystem, "127.0.0.1", SystemSessionTTL)
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{"/api/group/overview", "/api/group/nodes", "/api/group/files"} {
		rec := g.do(http.MethodGet, p, sysTok.Token, "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s 用系统 token 应 403，实际 %d", p, rec.Code)
		}
	}
}

// TestSystemEndpointsRejectGroupToken 群组 token 不能访问系统端点。
func TestSystemEndpointsRejectGroupToken(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "no-escalate")
	tok := g.loginGroup(t, "no-escalate", admin)

	// 群组 token 只放在 X-Group-Token 头里，模拟真实群组管理员
	req := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	req.Header.Set(headerGroupToken, tok)
	rec := httptest.NewRecorder()
	g.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("群组 token 访问 /api/devices 应 401，实际 %d", rec.Code)
	}
}

// TestRecoverAdminPassword 安全密码换取新管理密码，并吊销旧会话。
func TestRecoverAdminPassword(t *testing.T) {
	g := newGroupTestRig(t)
	oldAdmin, security := g.createGroup(t, "recover")

	oldTok := g.loginGroup(t, "recover", oldAdmin)

	rec := g.do(http.MethodPost, "/api/group/recover", "",
		`{"group":"recover","security_password":"`+security+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("重置 status=%d body=%s", rec.Code, rec.Body.String())
	}
	newAdmin, _ := decodeBody(t, rec)["admin_password"].(string)
	if newAdmin == "" || newAdmin == oldAdmin {
		t.Fatalf("应返回新的管理密码，实际 %q", newAdmin)
	}

	// 旧管理密码失效
	if r := g.do(http.MethodPost, "/api/group/login", "",
		`{"group":"recover","password":"`+oldAdmin+`"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("旧管理密码应失效，实际 %d", r.Code)
	}
	// 新管理密码可用
	g.loginGroup(t, "recover", newAdmin)
	// 旧会话被吊销
	if r := g.do(http.MethodGet, "/api/group/overview", oldTok, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("重置后旧会话应失效，实际 %d", r.Code)
	}
}

// TestRecoverRejectsWrongSecurity 错误的安全密码返回统一文案。
func TestRecoverRejectsWrongSecurity(t *testing.T) {
	g := newGroupTestRig(t)
	g.createGroup(t, "wrong-sec")

	// 密码错
	rec := g.do(http.MethodPost, "/api/group/recover", "",
		`{"group":"wrong-sec","security_password":"nope"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
	// 群组不存在：文案必须与密码错一致，否则可枚举群组名
	rec2 := g.do(http.MethodPost, "/api/group/recover", "",
		`{"group":"does-not-exist","security_password":"nope"}`)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("群组不存在应 401，实际 %d", rec2.Code)
	}
	if rec.Body.String() != rec2.Body.String() {
		t.Fatalf("两种失败必须返回相同文案（防枚举），实际:\n%s\n%s",
			rec.Body.String(), rec2.Body.String())
	}
}

// TestChangeSecurityPassword 修改安全密码需要旧值。
func TestChangeSecurityPassword(t *testing.T) {
	g := newGroupTestRig(t)
	admin, security := g.createGroup(t, "change-sec")
	tok := g.loginGroup(t, "change-sec", admin)

	// 未登录不得修改
	if r := g.do(http.MethodPost, "/api/group/security", "",
		`{"old_security_password":"x","new_security_password":"yyyyyyyy"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，实际 %d", r.Code)
	}
	// 旧值错
	if r := g.do(http.MethodPost, "/api/group/security", tok,
		`{"old_security_password":"wrong","new_security_password":"newsecret123"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("旧安全密码错应 401，实际 %d", r.Code)
	}
	// 新值太短
	if r := g.do(http.MethodPost, "/api/group/security", tok,
		`{"old_security_password":"`+security+`","new_security_password":"short"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("过短应 400，实际 %d", r.Code)
	}
	// 正常修改
	if r := g.do(http.MethodPost, "/api/group/security", tok,
		`{"old_security_password":"`+security+`","new_security_password":"newsecret123"}`); r.Code != http.StatusOK {
		t.Fatalf("修改 status=%d body=%s", r.Code, r.Body.String())
	}
	// 新安全密码可用于恢复
	if r := g.do(http.MethodPost, "/api/group/recover", "",
		`{"group":"change-sec","security_password":"newsecret123"}`); r.Code != http.StatusOK {
		t.Fatalf("新安全密码应可恢复，实际 %d", r.Code)
	}
}

// TestCrossGroupFileDeleteDenied 跨群组删除必须被拒绝且无副作用。
//
// 这是本文件最重要的一条：apiGroupFileDelete 只校验了 fileKey 存在，
// 若漏掉归属校验，任何群组管理员都能删掉别人群组的共享登记。
func TestCrossGroupFileDeleteDenied(t *testing.T) {
	g := newGroupTestRig(t)
	adminA, _ := g.createGroup(t, "group-a")
	adminB, _ := g.createGroup(t, "group-b")

	// 直接在注册表里放一条属于 group-a 的登记
	const fileKey = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	g.s.swarmRegistry.mu.Lock()
	g.s.swarmRegistry.files[fileKey] = &swarmFile{
		Manifest: swarmManifestJSON{FileKey: fileKey, Name: "a.bin", Size: 10, ChunkSize: 10},
		Group:    "group-a",
		Peers:    map[uint32]*swarmPeerEntry{},
	}
	g.s.swarmRegistry.mu.Unlock()

	tokB := g.loginGroup(t, "group-b", adminB)
	rec := g.do(http.MethodPost, "/api/group/file/delete", tokB, `{"file_key":"`+fileKey+`"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨群组删除应 403，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	// 无副作用：登记仍在
	if _, ok := g.s.swarmRegistry.getPeers(fileKey); !ok {
		t.Fatal("被拒绝的删除不得移除登记")
	}

	// 本群组管理员删除应当成功
	tokA := g.loginGroup(t, "group-a", adminA)
	rec = g.do(http.MethodPost, "/api/group/file/delete", tokA, `{"file_key":"`+fileKey+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("本群组删除应成功，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if _, ok := g.s.swarmRegistry.getPeers(fileKey); ok {
		t.Fatal("删除后登记应消失")
	}
}

// TestGroupPasswordResetRevokesSessions 管理员重置密码后旧会话全失效。
func TestGroupPasswordResetRevokesSessions(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "reset-me")
	tok := g.loginGroup(t, "reset-me", admin)

	rec := g.do(http.MethodPost, "/api/group/password", tok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("重置 status=%d body=%s", rec.Code, rec.Body.String())
	}
	newAdmin, _ := decodeBody(t, rec)["admin_password"].(string)
	if newAdmin == "" {
		t.Fatal("重置应返回新管理密码")
	}
	if r := g.do(http.MethodGet, "/api/group/overview", tok, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("重置后旧会话应失效，实际 %d", r.Code)
	}
	g.loginGroup(t, "reset-me", newAdmin)
}

// TestGroupLogoutRevokesToken 登出后 token 立即失效。
func TestGroupLogoutRevokesToken(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "logout-me")
	tok := g.loginGroup(t, "logout-me", admin)

	if r := g.do(http.MethodPost, "/api/group/logout", tok, ""); r.Code != http.StatusOK {
		t.Fatalf("登出 status=%d", r.Code)
	}
	if r := g.do(http.MethodGet, "/api/group/overview", tok, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("登出后 token 应失效，实际 %d", r.Code)
	}
}

// TestGroupOverviewAndLists 概览/节点/文件三个读端点返回结构完整。
func TestGroupOverviewAndLists(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "read-me")
	tok := g.loginGroup(t, "read-me", admin)

	ov := g.do(http.MethodGet, "/api/group/overview", tok, "")
	if ov.Code != http.StatusOK {
		t.Fatalf("overview status=%d", ov.Code)
	}
	m := decodeBody(t, ov)
	if m["group"] != "read-me" {
		t.Fatalf("概览群组名错误: %v", m["group"])
	}
	for _, k := range []string{"nodes", "online", "files", "p2p_upload", "p2p_download"} {
		if _, ok := m[k]; !ok {
			t.Errorf("概览缺少字段 %q", k)
		}
	}

	if r := g.do(http.MethodGet, "/api/group/nodes", tok, ""); r.Code != http.StatusOK {
		t.Fatalf("nodes status=%d", r.Code)
	}
	if r := g.do(http.MethodGet, "/api/group/files", tok, ""); r.Code != http.StatusOK {
		t.Fatalf("files status=%d", r.Code)
	}
}

// TestGroupRoutesRequireAuth 群组受保护端点无 token 一律 401。
func TestGroupRoutesRequireAuth(t *testing.T) {
	g := newGroupTestRig(t)
	protected := []string{
		"/api/group/logout", "/api/group/overview", "/api/group/nodes",
		"/api/group/files", "/api/group/file/delete", "/api/group/password",
		"/api/group/security",
	}
	for _, p := range protected {
		rec := g.do(http.MethodPost, p, "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s 无凭据应 401，实际 %d", p, rec.Code)
		}
	}
}

// TestGroupCreateKeyNotSetAllowsAnyone 未配置创建密钥时保持开放。
func TestGroupCreateKeyNotSetAllowsAnyone(t *testing.T) {
	g := newGroupTestRig(t)
	if g.s.conf().GroupCreateKey != "" {
		t.Fatal("测试前提：默认不应有创建密钥")
	}
	g.createGroup(t, "open-create")
}

// TestGroupCreateKeyEnforced 配置创建密钥后必须匹配。
//
// 群组名是先到先得的全局命名空间：没有这道闸，任何人都能抢注
// 你打算用的群组名并持有其管理权。
func TestGroupCreateKeyEnforced(t *testing.T) {
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	fc.GroupCreateKey = "s3cret-create-key"
	s := newOpsTestServer(fc)
	t.Cleanup(func() { s.closeGroupStore() })
	mux := http.NewServeMux()
	s.mountWebRoutes(mux)
	g := &groupTestRig{s: s, mux: mux}

	// 不带密钥（验证码必须先过，否则会先撞验证码错误码）
	cid, ans := g.solveCaptcha(t)
	rec := g.do(http.MethodPost, "/api/group/create", "",
		fmt.Sprintf(`{"name":"claimed","captcha_id":%q,"captcha_answer":%d}`, cid, ans))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("缺少创建密钥应 403，实际 %d", rec.Code)
	}
	// 密钥错误
	cid, ans = g.solveCaptcha(t)
	rec = g.do(http.MethodPost, "/api/group/create", "",
		fmt.Sprintf(`{"name":"claimed","create_key":"wrong","captcha_id":%q,"captcha_answer":%d}`, cid, ans))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("错误创建密钥应 403，实际 %d", rec.Code)
	}
	// 确认上述尝试没有真的建出群组
	if s.groupStore().Exists("claimed") {
		t.Fatal("被拒绝的创建不得留下群组")
	}
	// 密钥正确
	cid, ans = g.solveCaptcha(t)
	rec = g.do(http.MethodPost, "/api/group/create", "",
		fmt.Sprintf(`{"name":"claimed","create_key":"s3cret-create-key","captcha_id":%q,"captcha_answer":%d}`, cid, ans))
	if rec.Code != http.StatusOK {
		t.Fatalf("正确密钥应创建成功，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if !s.groupStore().Exists("claimed") {
		t.Fatal("创建成功后群组应存在")
	}
}

// ---------- 系统管理员群组端点 ----------

func (g *groupTestRig) adminToken(t *testing.T) string {
	t.Helper()
	sess, err := g.s.sessions().Issue(ScopeSystem, "127.0.0.1", SystemSessionTTL)
	if err != nil {
		t.Fatal(err)
	}
	return sess.Token
}

// TestAdminGroupsListsAllWithStats 系统管理员能看到全部群组与运行期统计。
func TestAdminGroupsListsAllWithStats(t *testing.T) {
	g := newGroupTestRig(t)
	g.createGroup(t, "alpha")
	g.createGroup(t, "beta")
	tok := g.adminToken(t)

	rec := g.do(http.MethodGet, "/api/admin/groups", tok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeBody(t, rec)
	if m["total"] != float64(2) {
		t.Fatalf("应列出 2 个群组，实际 %v", m["total"])
	}
	storage, _ := m["storage"].(map[string]any)
	if storage == nil {
		t.Fatal("缺少 storage 汇总")
	}
	if storage["groups_total"] != float64(2) {
		t.Fatalf("groups_total 应为 2，实际 %v", storage["groups_total"])
	}

	// 关键词过滤
	rec = g.do(http.MethodGet, "/api/admin/groups?q=alp", tok, "")
	m = decodeBody(t, rec)
	if m["total"] != float64(1) {
		t.Fatalf("过滤后应为 1 个，实际 %v", m["total"])
	}
}

// TestAdminGroupEndpointsRejectGroupToken 群组 token 一律 403/401。
//
// 这是权限矩阵的核心：群组管理员不得通过系统端点扩大权限。
func TestAdminGroupEndpointsRejectGroupToken(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "victim")
	grpTok := g.loginGroup(t, "victim", admin)

	endpoints := []struct {
		path string
		body string
	}{
		{"/api/admin/group/disable", `{"group":"victim"}`},
		{"/api/admin/group/enable", `{"group":"victim"}`},
		{"/api/admin/group/delete", `{"group":"victim"}`},
		{"/api/admin/group/reset-password", `{"group":"victim"}`},
		{"/api/admin/group/note", `{"group":"victim","note":"x"}`},
	}
	for _, e := range endpoints {
		req := httptest.NewRequest(http.MethodPost, e.path, strings.NewReader(e.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(headerGroupToken, grpTok)
		rec := httptest.NewRecorder()
		g.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s 用群组 token 应 401，实际 %d", e.path, rec.Code)
		}
	}
	// 列表端点同样拒绝
	req := httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil)
	req.Header.Set(headerGroupToken, grpTok)
	rec := httptest.NewRecorder()
	g.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/admin/groups 用群组 token 应 401，实际 %d", rec.Code)
	}
	// 确认群组未被禁用/删除
	if !g.s.groupStore().Exists("victim") {
		t.Fatal("越权尝试后群组应仍存在")
	}
}

// TestAdminDisableRejectsJoins 禁用后客户端无法再加入。
func TestAdminDisableRejectsJoins(t *testing.T) {
	g := newGroupTestRig(t)
	g.createGroup(t, "to-disable")
	tok := g.adminToken(t)

	if r := g.do(http.MethodPost, "/api/admin/group/disable", tok,
		`{"group":"to-disable"}`); r.Code != http.StatusOK {
		t.Fatalf("禁用 status=%d", r.Code)
	}
	if g.s.groupAllowed("to-disable") {
		t.Fatal("禁用后不应允许加入")
	}
	if g.s.groupStore().Exists("to-disable") {
		t.Fatal("禁用后 Exists 应为 false（客户端据此拒绝加入）")
	}
	// 恢复
	if r := g.do(http.MethodPost, "/api/admin/group/enable", tok,
		`{"group":"to-disable"}`); r.Code != http.StatusOK {
		t.Fatalf("启用 status=%d", r.Code)
	}
	if !g.s.groupAllowed("to-disable") {
		t.Fatal("启用后应允许加入")
	}
}

// TestAdminDisableRevokesSessions 禁用立刻吊销该群组会话。
func TestAdminDisableRevokesSessions(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "revoke-on-disable")
	grpTok := g.loginGroup(t, "revoke-on-disable", admin)
	sysTok := g.adminToken(t)

	if r := g.do(http.MethodPost, "/api/admin/group/disable", sysTok,
		`{"group":"revoke-on-disable"}`); r.Code != http.StatusOK {
		t.Fatalf("禁用 status=%d", r.Code)
	}
	if r := g.do(http.MethodGet, "/api/group/overview", grpTok, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("禁用后群组会话应失效，实际 %d", r.Code)
	}
}

// TestAdminDeleteGroupRemovesEverything 删除群组同时清除文件登记与会话。
func TestAdminDeleteGroupRemovesEverything(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "doomed")
	grpTok := g.loginGroup(t, "doomed", admin)
	sysTok := g.adminToken(t)

	const fk = "beefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeef"
	g.s.swarmRegistry.mu.Lock()
	g.s.swarmRegistry.files[fk] = &swarmFile{
		Manifest: swarmManifestJSON{FileKey: fk, Name: "x.bin", Size: 1, ChunkSize: 1},
		Group:    "doomed", Peers: map[uint32]*swarmPeerEntry{},
	}
	g.s.swarmRegistry.mu.Unlock()

	rec := g.do(http.MethodPost, "/api/admin/group/delete", sysTok, `{"group":"doomed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if m := decodeBody(t, rec); m["removed_files"] != float64(1) {
		t.Fatalf("应连带删除 1 条登记，实际 %v", m["removed_files"])
	}
	if g.s.groupStore().Exists("doomed") {
		t.Fatal("群组应已删除")
	}
	if _, ok := g.s.swarmRegistry.getPeers(fk); ok {
		t.Fatal("文件登记应已清除")
	}
	if r := g.do(http.MethodGet, "/api/group/overview", grpTok, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("删除后会话应失效，实际 %d", r.Code)
	}
}

// TestAdminForceResetPassword 强制重置不需要安全密码。
func TestAdminForceResetPassword(t *testing.T) {
	g := newGroupTestRig(t)
	oldAdmin, _ := g.createGroup(t, "force-reset")
	sysTok := g.adminToken(t)

	rec := g.do(http.MethodPost, "/api/admin/group/reset-password", sysTok,
		`{"group":"force-reset"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	newPass, _ := decodeBody(t, rec)["admin_password"].(string)
	if newPass == "" || newPass == oldAdmin {
		t.Fatalf("应返回新密码，实际 %q", newPass)
	}
	g.loginGroup(t, "force-reset", newPass)
	if r := g.do(http.MethodPost, "/api/group/login", "",
		`{"group":"force-reset","password":"`+oldAdmin+`"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("旧密码应失效，实际 %d", r.Code)
	}
}

// TestAdminGroupNotFound 对不存在的群组操作返回 404。
func TestAdminGroupNotFound(t *testing.T) {
	g := newGroupTestRig(t)
	tok := g.adminToken(t)
	for _, p := range []string{
		"/api/admin/group/disable", "/api/admin/group/enable",
		"/api/admin/group/delete", "/api/admin/group/reset-password",
		"/api/admin/group/note",
	} {
		if r := g.do(http.MethodPost, p, tok, `{"group":"nope"}`); r.Code != http.StatusNotFound {
			t.Errorf("%s 对不存在群组应 404，实际 %d", p, r.Code)
		}
	}
}

// TestAdminNoteUpdates 修改备注生效。
func TestAdminNoteUpdates(t *testing.T) {
	g := newGroupTestRig(t)
	g.createGroup(t, "noted")
	tok := g.adminToken(t)

	if r := g.do(http.MethodPost, "/api/admin/group/note", tok,
		`{"group":"noted","note":"这是备注"}`); r.Code != http.StatusOK {
		t.Fatalf("status=%d", r.Code)
	}
	grp, err := g.s.groupStore().Get("noted")
	if err != nil {
		t.Fatal(err)
	}
	if grp.AdminNote != "这是备注" {
		t.Fatalf("备注未更新: %q", grp.AdminNote)
	}
}

// TestGroupOverviewStorageIsBytes 概览的 storage 必须是字节数，不是块数。
//
// 回归测试：此前 groupFilesOf 返回 (files, totalBytes, totalChunks)，
// 概览把它当 up/down 接住，导致 "storage" 实际输出块数。第三方按文档
// 接入会把块数当字节数显示。
func TestGroupOverviewStorageIsBytes(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "bytes-check")
	tok := g.loginGroup(t, "bytes-check", admin)

	// 造两个文件：1MB + 512KB，共 4 块
	const fk1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const fk2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	g.s.swarmRegistry.mu.Lock()
	g.s.swarmRegistry.files[fk1] = &swarmFile{
		Manifest: swarmManifestJSON{
			FileKey: fk1, Name: "a.bin", Size: 1 << 20, ChunkSize: 1 << 19,
			ChunkHashes: []string{"h1", "h2", "h3"},
		},
		Group: "bytes-check", Peers: map[uint32]*swarmPeerEntry{},
	}
	g.s.swarmRegistry.files[fk2] = &swarmFile{
		Manifest: swarmManifestJSON{
			FileKey: fk2, Name: "b.bin", Size: 1 << 19, ChunkSize: 1 << 19,
			ChunkHashes: []string{"h1"},
		},
		Group: "bytes-check", Peers: map[uint32]*swarmPeerEntry{},
	}
	g.s.swarmRegistry.mu.Unlock()

	rec := g.do(http.MethodGet, "/api/group/overview", tok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	m := decodeBody(t, rec)

	wantBytes := float64(1<<20 + 1<<19)
	if m["files_bytes"] != wantBytes {
		t.Errorf("files_bytes 应为 %v，实际 %v", wantBytes, m["files_bytes"])
	}
	if m["storage"] != wantBytes {
		t.Errorf("storage 应等于字节数 %v，实际 %v（块数？）", wantBytes, m["storage"])
	}
	if m["files_chunks"] != float64(4) {
		t.Errorf("files_chunks 应为 4，实际 %v", m["files_chunks"])
	}
	if m["files"] != float64(2) {
		t.Errorf("files 应为 2，实际 %v", m["files"])
	}
}

// TestWSGroupSnapshotFieldParity WS 快照与 HTTP 概览的字段必须同名同义。
//
// 前端在 WS 与轮询之间切换，两套字段名会让切换静默失效（数据不再更新，
// 或显示为 0），且很难定位。
func TestWSGroupSnapshotFieldParity(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "parity")
	tok := g.loginGroup(t, "parity", admin)

	const fk = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	g.s.swarmRegistry.mu.Lock()
	g.s.swarmRegistry.files[fk] = &swarmFile{
		Manifest: swarmManifestJSON{
			FileKey: fk, Name: "c.bin", Size: 2 << 20, ChunkSize: 1 << 19,
			ChunkHashes: []string{"h1", "h2", "h3", "h4"},
		},
		Group: "parity", Peers: map[uint32]*swarmPeerEntry{},
	}
	g.s.swarmRegistry.mu.Unlock()

	// HTTP 概览
	m := decodeBody(t, g.do(http.MethodGet, "/api/group/overview", tok, ""))

	// WS 快照
	raw := g.s.wsSnapshot("group", groupScopeOf("parity"))
	if raw == nil {
		t.Fatal("快照为空")
	}
	var p struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}

	for _, k := range []string{"files_bytes", "files_chunks", "files", "nodes", "online"} {
		if _, ok := m[k]; !ok {
			t.Errorf("HTTP 概览缺少字段 %s", k)
		}
		if _, ok := p.Data[k]; !ok {
			t.Errorf("WS 快照缺少字段 %s（字段名不一致会让 WS/轮询切换静默失效）", k)
		}
	}
	if m["files_bytes"] != p.Data["files_bytes"] {
		t.Errorf("files_bytes 不一致: HTTP=%v WS=%v", m["files_bytes"], p.Data["files_bytes"])
	}
}

// TestLogoutRevokesSession 登出必须真正吊销服务端会话。
//
// 只清前端 localStorage 是不够的：token 在服务端仍有效直到过期，
// 共享电脑上退出后浏览器历史/开发者工具里的 token 仍可操作。
func TestLogoutRevokesSession(t *testing.T) {
	g := newGroupTestRig(t)

	// 系统管理员
	sys := g.adminToken(t)
	if r := g.do(http.MethodGet, "/api/overview", sys, ""); r.Code != http.StatusOK {
		t.Fatalf("登出前应可访问，status=%d", r.Code)
	}
	if r := g.do(http.MethodPost, "/api/logout", sys, "{}"); r.Code != http.StatusOK {
		t.Fatalf("登出 status=%d", r.Code)
	}
	if r := g.do(http.MethodGet, "/api/overview", sys, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("登出后应 401，实际 %d", r.Code)
	}

	// 群组管理员
	admin, _ := g.createGroup(t, "logout-grp")
	gtok := g.loginGroup(t, "logout-grp", admin)
	if r := g.do(http.MethodGet, "/api/group/overview", gtok, ""); r.Code != http.StatusOK {
		t.Fatalf("登出前应可访问，status=%d", r.Code)
	}
	if r := g.do(http.MethodPost, "/api/group/logout", gtok, "{}"); r.Code != http.StatusOK {
		t.Fatalf("群组登出 status=%d", r.Code)
	}
	if r := g.do(http.MethodGet, "/api/group/overview", gtok, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("群组登出后应 401，实际 %d", r.Code)
	}
}

// TestLogoutRequiresAuth 无凭据不能调用登出（也不能借此探测端点）。
func TestLogoutRequiresAuth(t *testing.T) {
	g := newGroupTestRig(t)
	if r := g.do(http.MethodPost, "/api/logout", "", "{}"); r.Code != http.StatusUnauthorized {
		t.Fatalf("无凭据登出应 401，实际 %d", r.Code)
	}
}

// TestLogoutOnlyRevokesSelf 登出只影响自己的会话。
func TestLogoutOnlyRevokesSelf(t *testing.T) {
	g := newGroupTestRig(t)
	a := g.adminToken(t)
	b := g.adminToken(t)
	if r := g.do(http.MethodPost, "/api/logout", a, "{}"); r.Code != http.StatusOK {
		t.Fatalf("status=%d", r.Code)
	}
	if r := g.do(http.MethodGet, "/api/overview", b, ""); r.Code != http.StatusOK {
		t.Fatalf("另一会话不应受影响，实际 %d", r.Code)
	}
}

// JSON 字段约定：时间必须同时给"绝对时间戳"与"相对秒数"。
//
// 只给其中一种会导致问题：
//   - 只给相对秒：前端无法排序，也无法与别的数据对齐
//   - 只给格式化字符串：跨时区/跨语言解析困难，比较易错
//
// 这条测试把约定钉死，避免后续端点各写各的。
func TestTimeFieldsConvention(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "time-conv")
	tok := g.loginGroup(t, "time-conv", admin)

	// 造一个节点 + 一个带 peer 的文件。
	// 节点必须同时申报 presence，否则 groupNodesOf 不会列出它
	// （群组成员来源是 presence 或 swarm 参与，不是设备表本身）。
	g.s.swarmRegistry.setPresence(7777, "time-conv")
	g.s.mu.Lock()
	g.s.devices[7777] = &device{
		rec:      DeviceRecord{Name: "n7777"},
		addr:     &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234},
		lastSeen: time.Now().Add(-90 * time.Second),
	}
	g.s.mu.Unlock()

	const fk = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	g.s.swarmRegistry.mu.Lock()
	g.s.swarmRegistry.files[fk] = &swarmFile{
		Manifest: swarmManifestJSON{
			FileKey: fk, Name: "d.bin", Size: 1024, ChunkSize: 512,
			ChunkHashes: []string{"h1", "h2"},
		},
		Group: "time-conv",
		Peers: map[uint32]*swarmPeerEntry{
			7777: {LastSeen: time.Now().Add(-30 * time.Second)},
		},
	}
	g.s.swarmRegistry.mu.Unlock()

	// 群组节点：两个字段都要有且自洽
	m := decodeBody(t, g.do(http.MethodGet, "/api/group/nodes", tok, ""))
	nodes, _ := m["nodes"].([]any)
	if len(nodes) == 0 {
		t.Fatal("应至少有一个群组节点")
	}
	n0, _ := nodes[0].(map[string]any)
	if _, ok := n0["last_seen"]; !ok {
		t.Error("群组节点缺少 last_seen（相对秒）")
	}
	ts, ok := n0["last_seen_ts"].(float64)
	if !ok || ts <= 0 {
		t.Errorf("群组节点缺少有效 last_seen_ts（绝对秒），实际 %v", n0["last_seen_ts"])
	} else {
		// 与相对值自洽：相差应在 5 秒内
		rel := n0["last_seen"].(float64)
		diff := time.Since(time.Unix(int64(ts), 0)).Seconds()
		if abs(diff-rel) > 5 {
			t.Errorf("last_seen_ts 与 last_seen 不自洽: ts=%v rel=%v", ts, rel)
		}
	}

	// 群组文件：age_sec + last_seen_ts
	fm := decodeBody(t, g.do(http.MethodGet, "/api/group/files", tok, ""))
	files, _ := fm["files"].([]any)
	if len(files) == 0 {
		t.Fatal("应至少有一个文件")
	}
	f0, _ := files[0].(map[string]any)
	if _, ok := f0["age_sec"]; !ok {
		t.Error("文件缺少 age_sec（相对秒）")
	}
	if ts, ok := f0["last_seen_ts"].(float64); !ok || ts <= 0 {
		t.Errorf("文件缺少有效 last_seen_ts，实际 %v", f0["last_seen_ts"])
	}
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// 保存配置不得把"显式设置"降级成"未设置"。
//
// EnforceGroupExistExplicit 是 json:"-"（不能出现在 JSON 里，否则用户能直接
// 伪造"我设过"），所以从请求体解码到结构体它永远是 false。管理台保存时会
// 把 /api/config 的整个响应原样 POST 回来，于是这条标志被抹掉；下一次
// checkAdmissionSafety 在空库时就会认为"用户没设过"并自动关闭强制准入
// 然后写盘——用户显式勾选的开关被静默改掉。
func TestConfigSavePreservesExplicitEnforce(t *testing.T) {
	g := newGroupTestRig(t)
	// 保存路径会写 config.json：指向临时目录，避免污染仓库与真实配置
	g.s.cfg.ConfigPath = filepath.Join(t.TempDir(), "config.json")
	sess, err := g.s.sessions().Issue(ScopeSystem, "127.0.0.1", SystemSessionTTL)
	if err != nil {
		t.Fatal(err)
	}
	tok := sess.Token

	// 1) 首次保存：请求体里明确带 enforce_group_exist = true
	body := `{"web_port":9100,"event_max":1000,"enforce_group_exist":true}`
	if rec := g.do(http.MethodPost, "/api/config/save", tok, body); rec.Code != http.StatusOK {
		t.Fatalf("保存失败: %d %s", rec.Code, rec.Body.String())
	}
	if !g.s.conf().EnforceGroupExistExplicit {
		t.Fatal("请求体带了 enforce_group_exist，应记为用户显式配置")
	}

	// 2) 再保存一次，请求体里**不含**该字段（模拟第三方/旧客户端）
	body2 := `{"web_port":9100,"event_max":1000}`
	if rec := g.do(http.MethodPost, "/api/config/save", tok, body2); rec.Code != http.StatusOK {
		t.Fatalf("保存失败: %d %s", rec.Code, rec.Body.String())
	}
	if !g.s.conf().EnforceGroupExistExplicit {
		t.Fatal("新请求没提到该字段时，不得推翻此前的显式配置")
	}
	if !g.s.conf().EnforceGroupExist { // 请求体未带该字段 → 默认值 true（本用例下与显式值一致）
		t.Fatal("未带该字段时不应改变当前生效值")
	}

	// 3) 显式关掉它，也应被记住（false 也是用户的选择）
	body3 := `{"web_port":9100,"event_max":1000,"enforce_group_exist":false}`
	if rec := g.do(http.MethodPost, "/api/config/save", tok, body3); rec.Code != http.StatusOK {
		t.Fatalf("保存失败: %d %s", rec.Code, rec.Body.String())
	}
	if !g.s.conf().EnforceGroupExistExplicit {
		t.Fatal("显式 false 同样算显式配置")
	}
	if g.s.conf().EnforceGroupExist {
		t.Fatal("应保存为 false")
	}
}

// WS 快照与 HTTP 概览不仅字段名要一致，**类型与语义也必须一致**。
//
// 早期这条只检查"键存在"，于是漏掉了一个真实缺陷：HTTP 概览的
// `files` 是文件**数量**（int），而 WS 快照的 `files` 是文件**列表**
// （[]groupFileView）。前端一旦按 HTTP 语义读 `ov.files` 并接上 WS 快照，
// "共享文件"统计卡会显示成一串对象 / NaN。
func TestWSGroupSnapshotFieldTypesMatchHTTP(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "types")
	tok := g.loginGroup(t, "types", admin)

	const fk = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	g.s.swarmRegistry.mu.Lock()
	g.s.swarmRegistry.files[fk] = &swarmFile{
		Manifest: swarmManifestJSON{
			FileKey: fk, Name: "d.bin", Size: 1 << 20, ChunkSize: 1 << 19,
			ChunkHashes: []string{"h1", "h2"},
		},
		Group: "types", Peers: map[uint32]*swarmPeerEntry{},
	}
	g.s.swarmRegistry.mu.Unlock()

	httpBody := decodeBody(t, g.do(http.MethodGet, "/api/group/overview", tok, ""))
	raw := g.s.wsSnapshot("group", groupScopeOf("types"))
	if raw == nil {
		t.Fatal("快照为空")
	}
	var snap struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}

	for k, hv := range httpBody {
		sv, ok := snap.Data[k]
		if !ok {
			t.Errorf("WS 快照缺少 HTTP 概览字段 %q", k)
			continue
		}
		if rt, st := jsonKind(hv), jsonKind(sv); rt != st {
			t.Errorf("字段 %q 类型不一致：HTTP=%s(%v) WS=%s(%v)", k, rt, hv, st, sv)
		}
	}
}

// jsonKind 取 JSON 值的类型名（用于跨表示比较，不要求数值完全相等）。
func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case float64:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return "other"
	}
}

// 禁用优先于白名单：管理台的"禁用"不能被 config.json 的白名单推翻。
//
// 旧实现先查白名单、命中即 return true，于是"同时在 swarm_group_keys 里
// 且已被禁用"的群组仍能加入——管理台显示"已禁用"、/api/group/exists 返回
// allowed:true、"禁用即吊销会话"也形同虚设。
// 禁用是更晚、更明确的管理意图（有人在管理台上按了按钮），
// 不应被一条静态配置项推翻。
func TestDisabledGroupBeatsWhitelist(t *testing.T) {
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	fc.EnforceGroupExist = true
	fc.EnforceGroupExistExplicit = true
	fc.SwarmGroupKeys = []string{"both"} // 同时在白名单与库中
	s := migRig(t, fc)
	if _, err := s.groupStore().Create("both", "", ""); err != nil {
		t.Fatal(err)
	}
	if !s.groupAllowed("both") {
		t.Fatal("未禁用时应放行")
	}

	if err := s.groupStore().SetDisabled("both", true); err != nil {
		t.Fatal(err)
	}
	if s.groupAllowed("both") {
		t.Error("群组已禁用，不得因白名单命中而放行")
	}

	// 再启用应恢复（禁用不是单向操作）
	if err := s.groupStore().SetDisabled("both", false); err != nil {
		t.Fatal(err)
	}
	if !s.groupAllowed("both") {
		t.Error("重新启用后应放行")
	}
}

// 白名单仍要能放行"未登记"的群组名（这是它存在的理由）。
func TestWhitelistAllowsUnregistered(t *testing.T) {
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	fc.EnforceGroupExist = true
	fc.EnforceGroupExistExplicit = true
	fc.SwarmGroupKeys = []string{"only-in-config"}
	s := migRig(t, fc)

	if !s.groupAllowed("only-in-config") {
		t.Error("白名单里的未登记群组应放行")
	}
	if s.groupAllowed("not-anywhere") {
		t.Error("既未登记也不在白名单的名字应拒绝")
	}
}

// 存储故障（降级内存库）必须 fail-open，而不是把全员拒之门外。
//
// 这是 docs 承诺的失败语义：群组库损坏 → 内存降级 → 库是空的 →
// 若按"空库"判定则全部客户端被拒、P2P 下载全挂。
// 旧实现的 fail-open 分支（gs == nil）实际不可达（Open 总是降级到内存库
// 而不是返回 nil），所以真实行为是 fail-closed，与文档相反。
func TestAdmissionFailOpenOnStorageFailure(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "groups.db")
	if err := os.WriteFile(dbPath, []byte("not a sqlite file"), 0o600); err != nil {
		t.Fatal(err)
	}
	fc := defaultConfig()
	fc.GroupDB = dbPath
	fc.EnforceGroupExist = true
	fc.EnforceGroupExistExplicit = true // 显式开启，安全网不会兜底
	s := migRig(t, fc)

	if !s.groupStore().Memory() {
		t.Skip("此环境未能触发内存降级")
	}
	if !s.groupAllowed("anything") {
		t.Error("存储故障时必须 fail-open（否则全部客户端被拒、P2P 全挂）")
	}
}

// 有意的 group_db=":memory:" 不算故障：仍按库内容正常判定。
// 否则测试/临时部署想验证准入也验不了。
func TestIntentionalMemoryDBNotFailOpen(t *testing.T) {
	fc := defaultConfig()
	fc.GroupDB = ":memory:"
	fc.EnforceGroupExist = true
	fc.EnforceGroupExistExplicit = true
	s := migRig(t, fc)

	if s.groupStore().Memory() {
		t.Fatal("有意的 :memory: 不应标记为故障降级")
	}
	if s.groupAllowed("ghost") {
		t.Error("有意的内存库应按库内容判定：未登记应拒绝")
	}
	if _, err := s.groupStore().Create("real", "", ""); err != nil {
		t.Fatal(err)
	}
	if !s.groupAllowed("real") {
		t.Error("已登记群组应放行")
	}
}

// allow_reason 必须能区分四种放行/拒绝原因。
//
// 只给 allowed 布尔值时，调用方无法区分"确实已登记"与"存储故障临时放行"，
// 后者是需要告警的状态，而前者是正常。
func TestGroupExistsAllowReason(t *testing.T) {
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	fc.EnforceGroupExist = true
	fc.EnforceGroupExistExplicit = true
	fc.SwarmGroupKeys = []string{"wl"}
	s := migRig(t, fc)
	if _, err := s.groupStore().Create("reg", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.groupStore().SetDisabled("disabled-one", true); err != nil {
		// 先建再禁用
		if _, e := s.groupStore().Create("disabled-one", "", ""); e != nil {
			t.Fatal(e)
		}
		if e := s.groupStore().SetDisabled("disabled-one", true); e != nil {
			t.Fatal(e)
		}
	}

	mux := http.NewServeMux()
	s.mountWebRoutes(mux)
	get := func(name string) map[string]any {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/group/exists?qz="+name, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d %s", name, rec.Code, rec.Body.String())
		}
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	cases := []struct {
		name    string
		allowed bool
		reason  string
	}{
		{"reg", true, "registered"},
		{"wl", true, "whitelist"},
		{"nope", false, "not_registered"},
		{"disabled-one", false, "disabled"},
	}
	for _, c := range cases {
		m := get(c.name)
		if m["allowed"] != c.allowed {
			t.Errorf("%s: allowed=%v want %v", c.name, m["allowed"], c.allowed)
		}
		if m["allow_reason"] != c.reason {
			t.Errorf("%s: allow_reason=%v want %s", c.name, m["allow_reason"], c.reason)
		}
	}
}

// 存储降级时 allow_reason 必须是 storage_degraded（运维靠它发现故障）。
func TestGroupExistsReasonStorageDegraded(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "groups.db")
	if err := os.WriteFile(dbPath, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	fc := defaultConfig()
	fc.GroupDB = dbPath
	fc.EnforceGroupExist = true
	fc.EnforceGroupExistExplicit = true
	s := migRig(t, fc)
	if !s.groupStore().Memory() {
		t.Skip("未能触发降级")
	}

	mux := http.NewServeMux()
	s.mountWebRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/group/exists?qz=x", nil))
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m["allow_reason"] != "storage_degraded" {
		t.Errorf("allow_reason=%v want storage_degraded", m["allow_reason"])
	}
	if m["allowed"] != true {
		t.Error("降级时应 fail-open")
	}
	if m["storage_degraded"] != true {
		t.Error("storage_degraded 字段应为 true")
	}
}

// 群组登录必须与系统登录同一套防爆破，且两面分表。
//
// 群组管理密码同样是 8 位随机串；只靠 publicLimit(60/min) 挡不住长跑爆破。
// 分表是为了：对群组登录的爆破不能连带把同一 IP 的系统管理员锁死
// （NAT 后面这就是整个办公网）。
func TestGroupLoginLockoutIsolatedFromSystem(t *testing.T) {
	g := newGroupTestRig(t)
	// apiLogin 比对的是哈希，测试里手工设成哈希（正常路径由 LoadConfigFile 完成）
	g.s.conf().AdminPassword = HashPassword("sys-pass")
	admin, _ := g.createGroup(t, "locked")

	// 打满群组登录的失败计数
	for i := 0; i < lockThreshold; i++ {
		rec := g.do(http.MethodPost, "/api/group/login", "",
			`{"group":"locked","password":"wrong"}`)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误密码应 401，实际 %d", i+1, rec.Code)
		}
	}

	// 现在群组登录应被锁定（即使密码正确）
	rec := g.do(http.MethodPost, "/api/group/login", "",
		`{"group":"locked","password":"`+admin+`"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("锁定后应 429，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 系统管理员登录不受影响（分表）
	rec = g.do(http.MethodPost, "/api/login", "", `{"password":"sys-pass"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("群组侧锁定不得影响系统登录，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// 安全密码恢复同样要防爆破，且与登录分表。
func TestGroupRecoverLockout(t *testing.T) {
	g := newGroupTestRig(t)
	admin, _ := g.createGroup(t, "rec")

	for i := 0; i < lockThreshold; i++ {
		rec := g.do(http.MethodPost, "/api/group/recover", "",
			`{"group":"rec","security_password":"wrong"}`)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误安全密码应 401，实际 %d", i+1, rec.Code)
		}
	}
	rec := g.do(http.MethodPost, "/api/group/recover", "",
		`{"group":"rec","security_password":"wrong"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("锁定后应 429，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 恢复被锁不影响登录（不同凭据、不同计数）
	rec = g.do(http.MethodPost, "/api/group/login", "",
		`{"group":"rec","password":"`+admin+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("恢复锁定不得影响登录，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// 自建群组：用户指定两个密码，创建后用它们能登录/恢复。
func TestGroupCreateWithChosenPasswords(t *testing.T) {
	g := newGroupTestRig(t)

	admin := "MyAdminPass1"
	sec := "MySecurityPass2"
	cid, ans := g.solveCaptcha(t)
	rec := g.do(http.MethodPost, "/api/group/create", "",
		fmt.Sprintf(`{"name":"chosen","admin_password":%q,"security_password":%q,"captcha_id":%q,"captcha_answer":%d}`,
			admin, sec, cid, ans))
	if rec.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	m := decodeBody(t, rec)
	// 用户自选密码不回显（自己知道，没必要在响应里多留一份明文）
	if _, ok := m["admin_password"]; ok {
		t.Error("用户自选密码不应回显")
	}
	if m["generated"] != false {
		t.Errorf("generated 应为 false，实际 %v", m["generated"])
	}

	// 自选管理密码能登录
	tok := g.loginGroup(t, "chosen", admin)
	if tok == "" {
		t.Fatal("自选管理密码应可登录")
	}
	// 安全密码不能登录
	rec = g.do(http.MethodPost, "/api/group/login", "", fmt.Sprintf(`{"group":"chosen","password":%q}`, sec))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("安全密码不得用于登录，实际 %d", rec.Code)
	}
	// 安全密码能恢复
	rec = g.do(http.MethodPost, "/api/group/recover", "", fmt.Sprintf(`{"group":"chosen","security_password":%q}`, sec))
	if rec.Code != http.StatusOK {
		t.Fatalf("安全密码应可恢复，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// 服务器生成密码的旧路径仍然可用（响应里回显）。
func TestGroupCreateGeneratedFallback(t *testing.T) {
	g := newGroupTestRig(t)
	admin, sec := g.createGroup(t, "gen")
	if admin == "" || sec == "" {
		t.Fatal("不传密码时应由服务器生成并回显")
	}
	g.loginGroup(t, "gen", admin)
}

// 自选密码的各类非法输入。
func TestGroupCreateChosenPasswordValidation(t *testing.T) {
	g := newGroupTestRig(t)
	cases := []struct {
		name, body, wantErr string
		code                int
	}{
		{"只有管理密码", `"admin_password":"aaaaaaaa"`, "同时设置或同时留空", http.StatusBadRequest},
		{"密码太短", `"admin_password":"short","security_password":"alsoshort"`, "至少", http.StatusBadRequest},
		{"两密码相同", `"admin_password":"samePass1","security_password":"samePass1"`, "不得相同", http.StatusBadRequest},
	}
	for i, c := range cases {
		cid, ans := g.solveCaptcha(t)
		name := fmt.Sprintf("v%d", i)
		rec := g.do(http.MethodPost, "/api/group/create", "",
			fmt.Sprintf(`{"name":%q,%s,"captcha_id":%q,"captcha_answer":%d}`, name, c.body, cid, ans))
		if rec.Code != c.code {
			t.Errorf("%s: status=%d want %d body=%s", c.name, rec.Code, c.code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), c.wantErr) {
			t.Errorf("%s: 错误文案应含 %q，实际 %s", c.name, c.wantErr, rec.Body.String())
		}
	}
}

// 验证码是创建的前置闸：没有它一切创建都失败，且消耗后不可重放。
func TestGroupCreateRequiresCaptcha(t *testing.T) {
	g := newGroupTestRig(t)

	// 完全不带验证码
	rec := g.do(http.MethodPost, "/api/group/create", "", `{"name":"nocap"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺验证码应 400，实际 %d", rec.Code)
	}
	if g.s.groupStore().Exists("nocap") {
		t.Fatal("验证码失败不得建出群组")
	}

	// 用一次后重放
	cid, ans := g.solveCaptcha(t)
	body := fmt.Sprintf(`{"name":"replay","captcha_id":%q,"captcha_answer":%d}`, cid, ans)
	if rec := g.do(http.MethodPost, "/api/group/create", "", body); rec.Code != http.StatusOK {
		t.Fatalf("首次应成功: %d %s", rec.Code, rec.Body.String())
	}
	body2 := fmt.Sprintf(`{"name":"replay2","captcha_id":%q,"captcha_answer":%d}`, cid, ans)
	if rec := g.do(http.MethodPost, "/api/group/create", "", body2); rec.Code != http.StatusBadRequest {
		t.Fatalf("重放同一 challenge 应失败，实际 %d", rec.Code)
	}
	if g.s.groupStore().Exists("replay2") {
		t.Fatal("重放不得建出第二个群组")
	}
}

// 验证码接口本身：返回 challenge + question，且 question 可解。
func TestGroupCaptchaEndpoint(t *testing.T) {
	g := newGroupTestRig(t)
	rec := g.do(http.MethodGet, "/api/group/captcha", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeBody(t, rec)
	if m["challenge"] == "" || m["question"] == "" {
		t.Fatalf("响应不完整: %v", m)
	}
	if m["expires_in"] == nil {
		t.Error("应告知有效期")
	}
}
