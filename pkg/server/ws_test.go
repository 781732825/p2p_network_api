package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// WebSocket 通道测试。
//
// 重点验证四件事：
//  1. 票据一次性、会过期、频道不匹配不能用；
//  2. 群组通道只能拿到本群组数据（越权隔离）；
//  3. 无票据/错作用域一律拒绝；
//  4. 慢客户端被丢弃而不是拖垮广播。

// wsTestServer 起一个带 WS 路由的 httptest 服务器。
func wsTestServer(t *testing.T) (*groupTestRig, *httptest.Server) {
	t.Helper()
	g := newGroupTestRig(t)
	srv := httptest.NewServer(g.mux)
	t.Cleanup(srv.Close)
	return g, srv
}

func wsURL(srv *httptest.Server, path, ticket string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + path + "?ticket=" + ticket
}

// issueTicket 用凭据换取票据。
func issueTicket(t *testing.T, g *groupTestRig, token string) (ticket, channel string) {
	t.Helper()
	rec := g.do(http.MethodPost, "/api/ws-ticket", token, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("签发票据 status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeBody(t, rec)
	ticket, _ = m["ticket"].(string)
	channel, _ = m["channel"].(string)
	if ticket == "" {
		t.Fatal("票据为空")
	}
	return ticket, channel
}

// TestWSTicketRequiresAuth 无凭据不能签发票据。
func TestWSTicketRequiresAuth(t *testing.T) {
	g, _ := wsTestServer(t)
	rec := g.do(http.MethodPost, "/api/ws-ticket", "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无凭据应 401，实际 %d", rec.Code)
	}
}

// TestWSTicketChannelByScope 票据频道由凭据作用域决定。
func TestWSTicketChannelByScope(t *testing.T) {
	g, _ := wsTestServer(t)
	g.createGroup(t, "ws-group")
	admin, _ := g.createGroup(t, "ws-group2")
	grpTok := g.loginGroup(t, "ws-group2", admin)

	sysTok := g.adminToken(t)
	if _, ch := issueTicket(t, g, sysTok); ch != "admin" {
		t.Fatalf("系统凭据应得 admin 频道，实际 %q", ch)
	}
	if _, ch := issueTicket(t, g, grpTok); ch != "group" {
		t.Fatalf("群组凭据应得 group 频道，实际 %q", ch)
	}
}

// TestWSTicketIsSingleUse 票据只能用一次。
func TestWSTicketIsSingleUse(t *testing.T) {
	g := newGroupTestRig(t)
	tk, _ := issueTicket(t, g, g.adminToken(t))

	// 第一次消费成功
	scope, ok := g.s.wsTickets().consume(tk, "admin")
	if !ok || scope != ScopeSystem {
		t.Fatalf("首次使用应成功，ok=%v scope=%q", ok, scope)
	}
	// 第二次失败
	if _, ok := g.s.wsTickets().consume(tk, "admin"); ok {
		t.Fatal("票据必须一次性，第二次使用应失败")
	}
}

// TestWSTicketChannelMismatch 票据不能跨频道使用。
func TestWSTicketChannelMismatch(t *testing.T) {
	g := newGroupTestRig(t)
	tk, _ := issueTicket(t, g, g.adminToken(t))

	if _, ok := g.s.wsTickets().consume(tk, "group"); ok {
		t.Fatal("admin 票据不得用于 group 频道")
	}
	// 且已被消费掉
	if _, ok := g.s.wsTickets().consume(tk, "admin"); ok {
		t.Fatal("跨频道尝试后票据应已作废")
	}
}

// TestWSTicketExpires 过期票据不可用。
func TestWSTicketExpires(t *testing.T) {
	ts := newWSTicketStore()
	tk, err := ts.issue(ScopeSystem, "admin")
	if err != nil {
		t.Fatal(err)
	}
	// 直接把创建时间推早
	ts.mu.Lock()
	v := ts.ticket[tk]
	v.created = time.Now().Add(-2 * wsTicketTTL)
	ts.ticket[tk] = v
	ts.mu.Unlock()

	if _, ok := ts.consume(tk, "admin"); ok {
		t.Fatal("过期票据应失效")
	}
}

// TestWSRejectsMissingTicket 无票据握手被拒。
func TestWSRejectsMissingTicket(t *testing.T) {
	_, srv := wsTestServer(t)
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/admin"
	_, resp, err := websocket.DefaultDialer.Dial(u, nil)
	if err == nil {
		t.Fatal("无票据应握手失败")
	}
	if resp != nil && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", resp.StatusCode)
	}
}

// TestWSAdminReceivesSnapshot 系统管理员连上后收到快照。
func TestWSAdminReceivesSnapshot(t *testing.T) {
	g, srv := wsTestServer(t)
	tk, _ := issueTicket(t, g, g.adminToken(t))

	c, _, err := websocket.DefaultDialer.Dial(wsURL(srv, "/ws/admin", tk), nil)
	if err != nil {
		t.Fatalf("握手失败: %v", err)
	}
	defer func() { _ = c.Close() }()

	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msg, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("读取首帧失败: %v", err)
	}
	var p struct {
		Type string         `json:"type"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(msg, &p); err != nil {
		t.Fatalf("首帧不是 JSON: %s", msg)
	}
	if p.Type != "snapshot" {
		t.Fatalf("首帧类型应为 snapshot，实际 %q", p.Type)
	}
	if _, ok := p.Data["overview"]; !ok {
		t.Fatal("admin 快照应含 overview")
	}
}

// TestWSGroupSnapshotIsolated 群组通道只推送本群组数据。
func TestWSGroupSnapshotIsolated(t *testing.T) {
	g, srv := wsTestServer(t)
	adminA, _ := g.createGroup(t, "ws-iso-a")
	g.createGroup(t, "ws-iso-b")
	tokA := g.loginGroup(t, "ws-iso-a", adminA)

	tk, _ := issueTicket(t, g, tokA)
	c, _, err := websocket.DefaultDialer.Dial(wsURL(srv, "/ws/group", tk), nil)
	if err != nil {
		t.Fatalf("握手失败: %v", err)
	}
	defer func() { _ = c.Close() }()

	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msg, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("读取首帧失败: %v", err)
	}
	var p struct {
		Data struct {
			Group string `json:"group"`
		} `json:"data"`
	}
	if err := json.Unmarshal(msg, &p); err != nil {
		t.Fatalf("首帧不是 JSON: %s", msg)
	}
	if p.Data.Group != "ws-iso-a" {
		t.Fatalf("群组通道应只推送 ws-iso-a，实际 %q", p.Data.Group)
	}
}

// TestWSGroupRejectsSystemScope 系统凭据不能连群组频道。
func TestWSGroupRejectsSystemScope(t *testing.T) {
	g := newGroupTestRig(t)
	// 直接给一个 admin 频道的票据，试图用在 group 端点
	tk, err := g.s.wsTickets().issue(ScopeSystem, "admin")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ws/group?ticket="+tk, nil)
	g.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("频道不匹配应 401，实际 %d", rec.Code)
	}
}

// TestWSHubDropsSlowClients 慢客户端被丢弃，不影响其它连接。
func TestWSHubDropsSlowClients(t *testing.T) {
	h := newWSHub()
	slow := newWSConn(nil, ScopeSystem, "admin")
	fast := newWSConn(nil, ScopeSystem, "admin")
	if !h.add(slow, "1.1.1.1") || !h.add(fast, "2.2.2.2") {
		t.Fatal("登记失败")
	}
	// 灌满 slow 的队列（不启动写协程，模拟卡住的客户端）
	for i := 0; i < wsWriteQueue; i++ {
		slow.enqueue([]byte("x"))
	}
	// 再投递应失败
	if slow.enqueue([]byte("y")) {
		t.Fatal("队列满时应返回 false")
	}
	// fast 仍可接收
	if !fast.enqueue([]byte("z")) {
		t.Fatal("健康连接应仍可接收")
	}
}

// TestWSHubConnectionLimits 连接数上限生效。
func TestWSHubConnectionLimits(t *testing.T) {
	h := newWSHub()
	// 单 IP 上限
	for i := 0; i < wsMaxConnsPerIP; i++ {
		if !h.add(newWSConn(nil, ScopeSystem, "admin"), "9.9.9.9") {
			t.Fatalf("第 %d 个连接不应被拒", i+1)
		}
	}
	if h.add(newWSConn(nil, ScopeSystem, "admin"), "9.9.9.9") {
		t.Fatal("超过单 IP 上限应被拒")
	}
	// 其它 IP 仍可连
	if !h.add(newWSConn(nil, ScopeSystem, "admin"), "8.8.8.8") {
		t.Fatal("其它 IP 不应受影响")
	}
}

// TestWSCheckOrigin 跨站 WebSocket 劫持防护。
func TestWSCheckOrigin(t *testing.T) {
	mk := func(origin, host string) bool {
		r := httptest.NewRequest(http.MethodGet, "/ws/admin", nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		return upgrader.CheckOrigin(r)
	}
	if !mk("", "example.com") {
		t.Fatal("无 Origin（非浏览器客户端）应放行")
	}
	if !mk("https://example.com", "example.com") {
		t.Fatal("同源应放行")
	}
	if mk("https://evil.com", "example.com") {
		t.Fatal("跨站 Origin 必须拒绝")
	}
	if mk("http://example.com:8080", "example.com") {
		t.Fatal("端口/主机不一致必须拒绝")
	}
}

// TestWSTicketRateLimited 票据签发受限流保护。
//
// 该端点需要有效凭据，但签发是纯内存操作：不限流时一个脚本可以用合法
// token 无限签票把 map 撑大。这里用一个独立的限流器验证包装生效。
func TestWSTicketRateLimited(t *testing.T) {
	g := newGroupTestRig(t)
	tok := g.adminToken(t)

	// 限流器存在时，连续大量请求应出现 429
	var got429 bool
	for i := 0; i < 200; i++ {
		rec := g.do(http.MethodPost, "/api/ws-ticket", tok, "")
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("连续 200 次票据签发未触发限流（webRL 未生效？）")
	}
}
