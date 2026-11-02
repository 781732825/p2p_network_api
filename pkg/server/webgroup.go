package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"p2p/pkg/groupstore"
)

// 群组管理员 API。
//
// 与超级管理员（config.json 的 admin_password）是两套独立凭据：
//   - 超级管理员：管理整台服务器（设备、配置、重启、所有群组）
//   - 群组管理员：只管理自己创建的群组（查看节点/文件、删除文件）
//
// 这样"其他软件作者"可以管理自己的群组，而无需拿到服务器管理员密码——
// 后者的权限远大于群组管理，不该分发给任何第三方。

// mountGroupAdminRoutes 注册群组管理员端点。
func (s *Server) mountGroupAdminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/group/create", s.publicLimit(postOnly(s.apiGroupCreate)))
	// 人机校验（验证码）：公开创建端点每次都要付代价。
	// 它是公开的（无法要求先登录），所以必须能匿名取题。
	mux.HandleFunc("/api/group/captcha", s.publicLimit(s.apiGroupCaptcha))
	// 存在性查询：客户端加入群组前的前置校验。公开只读（不含任何成员数据），
	// 否则客户端无法在付出整包哈希/网络代价前得到明确答案。
	mux.HandleFunc("/api/group/exists", s.publicLimit(s.apiGroupExists))
	mux.HandleFunc("/api/group/login", s.publicLimit(postOnly(s.apiGroupLogin)))
	mux.HandleFunc("/api/group/logout", s.groupAuth(postOnly(s.apiGroupLogout)))
	mux.HandleFunc("/api/group/overview", s.groupAuth(s.apiGroupOverview))
	mux.HandleFunc("/api/group/nodes", s.groupAuth(s.apiGroupNodes))
	mux.HandleFunc("/api/group/files", s.groupAuth(s.apiGroupFiles))
	mux.HandleFunc("/api/group/file/delete", s.groupAuth(postOnly(s.apiGroupFileDelete)))
	mux.HandleFunc("/api/group/password", s.groupAuth(postOnly(s.apiGroupPasswordReset)))
	// 安全密码通道：这两条不需要现有会话（recover 就是"忘记密码"路径），
	// 因此走 publicLimit 限速而不是 groupAuth。
	mux.HandleFunc("/api/group/recover", s.publicLimit(postOnly(s.apiGroupRecover)))
	mux.HandleFunc("/api/group/security", s.groupAuth(postOnly(s.apiGroupSecurityChange)))
}

// groupScope 群组管理作用域：从 token 解析出的群组 + 该会话的原始 token。
type groupScope struct {
	Group *groupstore.Group
	Token string
}

// groupAuth 群组管理员鉴权中间件。
//
// token 来源：`X-Group-Token` 头（HTTP）或 `?token=` 查询参数（WS/EventSource
// 这类无法自定义头的场景）。不使用超级管理员的 X-Auth-Token，两条通道互不越权。
func (s *Server) groupAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		gs := s.groupStore()
		if gs == nil {
			http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
			return
		}
		token := r.Header.Get("X-Group-Token")
		if token == "" {
			token = r.URL.Query().Get("token")
		}
		if token == "" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		// 统一会话存储：作用域 "group:<name>"。与系统会话共用一张表，
		// 因此"重置密码吊销该群组全部会话"只需 RevokeScope 一次调用。
		sess, err := s.sessions().Lookup(token)
		if err != nil {
			http.Error(w, `{"error":"会话无效或已过期"}`, http.StatusUnauthorized)
			return
		}
		name, isGroup := scopeIsGroup(sess.Scope)
		if !isGroup {
			// 系统管理员 token 不走群组端点：作用域必须严格匹配，
			// 否则"只管理某个群组"的凭据边界形同虚设。
			http.Error(w, `{"error":"需要群组管理凭据"}`, http.StatusForbidden)
			return
		}
		g, err := gs.Get(name)
		if err != nil {
			http.Error(w, `{"error":"群组不存在"}`, http.StatusUnauthorized)
			return
		}
		ctx := &groupScope{Group: g, Token: token}
		next(w, r.WithContext(withGroupScope(r.Context(), ctx)))
	}
}

type groupScopeKey struct{}

func withGroupScope(ctx context.Context, gs *groupScope) context.Context {
	return context.WithValue(ctx, groupScopeKey{}, gs)
}

// groupStore 返回群组存储实例（未启用时 nil）。
func (s *Server) groupStore() *groupstore.Store {
	s.groupStoreMu.RLock()
	st := s.groupDB
	s.groupStoreMu.RUnlock()
	if st != nil {
		return st
	}
	return s.openGroupStore()
}

// scopeFrom 从请求上下文取群组作用域（groupAuth 已保证非 nil）。
func scopeFrom(r *http.Request) *groupScope {
	if v, ok := r.Context().Value(groupScopeKey{}).(*groupScope); ok {
		return v
	}
	return nil
}

// apiGroupCreate 创建群组，返回**一次性明文管理密码**。
//
// 不需要超级管理员登录：群组是开放的命名空间，谁先创建谁管理。
// 若某群组名已被占用，创建失败——这防止别人抢注你正在使用的群组名
// 并拿到它的管理权。
// minGroupPasswordLen 自建群组时两个密码的长度下限。
//
// 8 位与 groupstore 对"修改安全密码"的要求保持一致（ErrWeakSecurity 的文案）。
// 为什么不要求更严：群组管理密码是低权限凭据（只管一个群组的展示面），
// 且部署方可用 group_create_key 控制谁能建群。真正敏感的是系统管理员密码，
// 那个由 config.json 管理且强度由运维决定。
const minGroupPasswordLen = 8

func (s *Server) apiGroupCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string `json:"name"`
		Note      string `json:"note"`
		CreateKey string `json:"create_key"`
		// 自选密码（管理台"自建群组"表单）。两者都留空时回退到服务器随机生成，
		// 保持既有 API 调用方向后兼容。
		AdminPassword    string `json:"admin_password"`
		SecurityPassword string `json:"security_password"`
		// 人机校验
		CaptchaID     string `json:"captcha_id"`
		CaptchaAnswer int    `json:"captcha_answer"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	req.Name = strings.TrimSpace(req.Name)

	// 1) 人机校验。放在最前面：未通过验证码的请求不应消耗创建密钥比对、
	// 数据库写入与事件记录。
	//
	// 为什么必须有：本端点无需登录（第一次用的人还没有账号），
	// 仅靠静态 group_create_key 挡不住"密钥泄漏后无限制建群"。
	if !s.captchas().Verify(req.CaptchaID, s.clientIP(r), req.CaptchaAnswer) {
		http.Error(w, `{"error":"验证码错误或已过期，请刷新后重试"}`, http.StatusBadRequest)
		return
	}

	// 2) 创建准入：配置了 group_create_key 时必须匹配。
	//
	// 为什么需要它：群组名是全局命名空间且先到先得。若完全开放，任何人都能
	// 抢先注册 myapp / cs-group 这类通用名并持有其管理权，真正的作者反而
	// 建不了自己的群组。用常数时间比较避免通过响应时间逐字节试探。
	if want := s.conf().GroupCreateKey; want != "" {
		if subtle.ConstantTimeCompare([]byte(req.CreateKey), []byte(want)) != 1 {
			s.addEvent(Event{
				Kind: "keyfail", Text: "创建群组被拒：创建密钥错误",
				Status: "failure", Result: "group_create_denied",
				ActorAddr: s.clientIP(r),
			})
			http.Error(w, `{"error":"创建密钥错误"}`, http.StatusForbidden)
			return
		}
	}

	// 3) 自选密码校验（两者要么都给，要么都不给）
	hasAdmin := req.AdminPassword != ""
	hasSecurity := req.SecurityPassword != ""
	if hasAdmin != hasSecurity {
		http.Error(w, `{"error":"管理密码与安全密码必须同时设置或同时留空（留空则由服务器生成）"}`, http.StatusBadRequest)
		return
	}
	if hasAdmin {
		if len(req.AdminPassword) < minGroupPasswordLen || len(req.SecurityPassword) < minGroupPasswordLen {
			http.Error(w, fmt.Sprintf(`{"error":"两个密码都至少 %d 位"}`, minGroupPasswordLen), http.StatusBadRequest)
			return
		}
		// 双密码模型的前提：两者不同。相同就等于只有一个密码，
		// "安全密码不能登录"这条隔离没有任何意义。
		if req.AdminPassword == req.SecurityPassword {
			http.Error(w, `{"error":"管理密码与安全密码不得相同"}`, http.StatusBadRequest)
			return
		}
	}

	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}

	var created *groupstore.Created
	var err error
	if hasAdmin {
		created, err = gs.CreateEx(req.Name, strings.TrimSpace(req.Note), s.clientIP(r),
			req.AdminPassword, req.SecurityPassword)
	} else {
		created, err = gs.Create(req.Name, strings.TrimSpace(req.Note), s.clientIP(r))
	}
	switch {
	case errors.Is(err, groupstore.ErrInvalidID):
		http.Error(w, `{"error":"群组名不合法（1~128 字符，不含首尾空白与控制字符）"}`, http.StatusBadRequest)
		return
	case errors.Is(err, groupstore.ErrSamePassword):
		http.Error(w, `{"error":"管理密码与安全密码不得相同"}`, http.StatusBadRequest)
		return
	case errors.Is(err, groupstore.ErrWeakSecurity):
		http.Error(w, `{"error":"密码不能为空"}`, http.StatusBadRequest)
		return
	case errors.Is(err, groupstore.ErrExists):
		http.Error(w, `{"error":"群组名已被占用"}`, http.StatusConflict)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	g := created.Group
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("创建群组 %s", g.Name),
		Status: "completed", Result: "group_created", Group: g.Name,
		ActorAddr: s.clientIP(r),
	})
	// 密码的回显策略：
	//   - 服务器生成的 → 必须回显（不给出就丢失了，服务器只存哈希）
	//   - 用户自选的   → 不回显（用户自己知道；无必要在响应里多留一份明文）
	resp := map[string]any{
		"ok": true, "group": g.Name,
		"generated": !hasAdmin,
	}
	if hasAdmin {
		resp["notice"] = "群组已创建。管理密码用于登录群组后台，安全密码仅用于重置管理密码（不能登录）。"
	} else {
		resp["admin_password"] = created.Admin
		resp["security_password"] = created.Security
		resp["notice"] = "请妥善保存：管理密码用于登录群组后台，安全密码仅用于重置管理密码（不能登录）。" +
			"服务器不保留明文，两者丢失只能由系统管理员强制重置。"
	}
	writeJSON(w, resp)
}

// apiGroupLogin 管理员登录，签发群组管理会话。
// groupGuardKey 群组侧失败锁定的键。
//
// 必须与系统管理员登录**分表**（前缀不同），否则对群组登录的爆破会连带把
// 同一 IP 的系统管理员一起锁死——在 NAT 后面这是整个办公网。
// 分表后两个面各自计数，一个面被打不影响另一个面。
func groupGuardKey(ip string) string { return "group|" + ip }

func (s *Server) apiGroupLogin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	key := groupGuardKey(ip)
	// 与 /api/login 同一套防爆破：群组管理密码同样是一次性随机串，
	// 仅靠 publicLimit(60/min) 挡不住长跑爆破。
	if s.loginGuard.locked(key) {
		http.Error(w, `{"error":"失败次数过多，已临时锁定"}`, http.StatusTooManyRequests)
		return
	}
	var req struct {
		Group    string `json:"group"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}
	// 优先按"群组 + 密码"校验；密码错误与群组不存在返回同一错误，
	// 避免把"哪些群组名存在"变成可枚举的信息。
	g, err := gs.Verify(strings.TrimSpace(req.Group), req.Password)
	if err != nil {
		// 登录失败也要记录：管理员账号被暴力破解时要能事后发现
		s.addEvent(Event{
			Kind: "keyfail", Text: fmt.Sprintf("群组管理员登录失败: %s", req.Group),
			Status: "failure", Result: "group_login_failed", Group: req.Group,
			ActorAddr: s.clientIP(r),
		})
		if justLocked := s.loginGuard.fail(key); justLocked {
			s.addEvent(Event{
				Kind: "system", Text: fmt.Sprintf("群组登录锁定生效: %s", ip),
				Status: "rejected", Result: "locked", ActorAddr: ip,
				Error: "too many group login failures",
			})
		}
		http.Error(w, `{"error":"群组名或管理密码错误"}`, http.StatusUnauthorized)
		return
	}
	s.loginGuard.success(key)
	sess, err := s.sessions().Issue(groupScopeOf(g.Name), s.clientIP(r), SystemSessionTTL)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	token, exp := sess.Token, sess.ExpiresAt
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("群组管理员登录: %s", g.Name),
		Status: "completed", Result: "group_login", Group: g.Name,
		ActorAddr: s.clientIP(r),
	})
	writeJSON(w, map[string]any{
		"ok": true, "token": token,
		"group": g.Name, "note": g.AdminNote,
		"expires_at": exp.Unix(),
	})
}

// apiGroupLogout 注销当前群组管理会话。
func (s *Server) apiGroupLogout(w http.ResponseWriter, r *http.Request) {
	sc := scopeFrom(r)
	gs := s.groupStore()
	if sc == nil || gs == nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	_ = s.sessions().Revoke(sc.Token)
	writeJSON(w, map[string]bool{"ok": true})
}

// groupAllowed 判断群组是否允许加入（准入控制）。
//
// 三层来源，任一命中即放行：
//  1. enforce_group_exist=false：闭合开关，回到旧行为（任意群组名可用）。
//  2. swarm_group_keys 白名单：服务器运营方在配置里显式信任的群组，
//     视为已登记——否则升级后存量白名单部署会被立刻锁死。
//  3. SQLite 中已登记的群组。
//
// 为什么需要这道闸：此前 setPresence 接受任意字符串，任何人都能宣称
// 自己属于一个不存在的群组，管理台的群组视图因此没有可信成员来源。
// groupAllowed 判定群组是否可加入（准入控制）。
//
// 判定顺序（重要，不要随意调换）：
//
//  1. enforce_group_exist 关闭 → 放行（回到旧行为）
//  2. 群组库**已有明确结论**时以库为准：登记且未禁用 → 放行；已禁用 → **拒绝**
//  3. 库里查不到 → 看 swarm_group_keys 白名单
//  4. 存储故障 → fail-open 放行（见下）
//
// 为什么"禁用"必须排在白名单之前：
// 旧实现先检查白名单，命中就 return true，导致系统管理员对一个同时存在于
// swarm_group_keys 里的群组按"禁用"完全无效——管理台显示"已禁用"，
// /api/group/exists 却返回 allowed:true，而且"禁用即邵销会话"的设计被绕过。
// 禁用是**更晚、更明确**的管理意图（有人在管理台按了按钮），
// 不应被一条静态配置项推翻。白名单的语义收敛为"允许未登记的群组名"，
// 而不是"让已禁用的群组重新生效"。
func (s *Server) groupAllowed(group string) bool {
	if group == "" {
		return false
	}
	if !s.conf().EnforceGroupExist {
		return true
	}

	gs := s.groupStore()
	if gs == nil {
		// 存储彻底不可用（连内存降级都失败）：不阻断信令。
		// 群组管理是附属能力，用"拒绝全部"来惩罚它会把信令一起拖下水。
		return true
	}

	// 库在内存模式下意味着磁盘上的库打不开（损坏/无权限/满）。
	// 此时库里的数据是**空的**，拿它做准入判定等于把"存储故障"
	// 放大成"全部客户端被拒、P2P 下载全挂"。
	// 这是 fail-open 的真正触发点（gs == nil 在实践中几乎不可达，
	// 因为 groupstore.Open 总是降级到内存库而不是返回 nil）。
	if gs.Memory() {
		return true
	}

	switch err := gs.Admission(group); {
	case err == nil:
		return true // 已登记且未禁用
	case errors.Is(err, groupstore.ErrDisabled):
		return false // 被管理员禁用：白名单不能推翻
	case errors.Is(err, groupstore.ErrNotFound):
		// 未登记 → 落到白名单判断
	default:
		// 查询出错（库忙/IO 错误）：与"存储故障"同等对待，fail-open。
		// fail-closed 会让一次瞬时 SQLITE_BUSY 拒掉整批正在握手的客户端。
		return true
	}

	for _, k := range s.conf().SwarmGroupKeys {
		if strings.TrimSpace(k) == group {
			return true
		}
	}
	return false
}

// groupNodeView 群组内节点视图。
//
// 时间字段遵循本包统一约定（见 docs/05「JSON 字段约定」）：
//   - *_ts  ：绝对时间，Unix 秒（UTC），机器可读，适合比较与排序
//   - last_seen：相对秒数（-1 = 从未），供直接展示"多久之前"
//
// 两个都给是刻意的：只给相对值会让前端无法排序，只给绝对值又要在
// 每个展示点重复算差值。
type groupNodeView struct {
	ID         uint32 `json:"id"`
	Name       string `json:"name"`
	Online     bool   `json:"online"`
	LastSeen   int64  `json:"last_seen"`    // 相对秒数（-1 = 从未）
	LastSeenTS int64  `json:"last_seen_ts"` // 绝对 Unix 秒（0 = 从未）
	Addr       string `json:"addr,omitempty"`
	Uploaded   uint64 `json:"uploaded"`
	Swarm      bool   `json:"swarm"` // 是否参与过该群组的 swarm
}

// apiGroupOverview 群组概况（管理员登录后的首屏）。
func (s *Server) apiGroupOverview(w http.ResponseWriter, r *http.Request) {
	sc := scopeFrom(r)
	if sc == nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	g := sc.Group
	nodes := s.groupNodesOf(g.Name)
	var online int
	for _, n := range nodes {
		if n.Online {
			online++
		}
	}
	st := s.groupFilesOf(g.Name)
	var p2pUp, p2pDown uint64
	if s.swarmRegistry != nil {
		p2pUp, p2pDown, _ = s.swarmRegistry.groupCreditSnapshot(g.Name)
	}
	writeJSON(w, map[string]any{
		"group":        g.Name,
		"note":         g.AdminNote,
		"created_at":   g.CreatedAt.Unix(),
		"created_by":   g.CreatedBy,
		"nodes":        len(nodes),
		"online":       online,
		"files":        len(st.Files),
		"files_bytes":  st.TotalBytes,
		"files_chunks": st.TotalChunks,
		"p2p_upload":   p2pUp,
		"p2p_download": p2pDown,
		// storage 与 files_bytes 同义，保留是为了兼容已接入的调用方；
		// 新代码应使用 files_bytes（与 WS 快照同名）。
		"storage": st.TotalBytes,
	})
}

// apiGroupNodes 群组内节点列表（管理员视角）。
func (s *Server) apiGroupNodes(w http.ResponseWriter, r *http.Request) {
	sc := scopeFrom(r)
	if sc == nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	writeJSON(w, map[string]any{
		"group": sc.Group.Name,
		"nodes": s.groupNodesOf(sc.Group.Name),
	})
}

// groupNodesOf 汇总群组节点：管理台设备表 ∩ 该群组 presence。
func (s *Server) groupNodesOf(group string) []groupNodeView {
	swarmNodes := map[uint32]bool{}
	if s.swarmRegistry != nil {
		for _, id := range s.swarmRegistry.presenceNodes(group) {
			swarmNodes[id] = true
		}
	}
	bySeeder := map[uint32]uint64{}
	if s.swarmRegistry != nil {
		_, _, bySeeder = s.swarmRegistry.groupCreditSnapshot(group)
	}

	s.mu.Lock()
	type snap struct {
		id       uint32
		name     string
		online   bool
		lastSeen time.Time
		addr     string
	}
	list := make([]snap, 0, len(s.devices))
	for id, d := range s.devices {
		if !swarmNodes[id] {
			continue
		}
		online := d.addr != nil && time.Since(d.lastSeen) <= offlineAfter
		addr := ""
		if d.addr != nil {
			addr = d.addr.String()
		}
		list = append(list, snap{id: id, name: d.rec.Name, online: online, lastSeen: d.lastSeen, addr: addr})
	}
	s.mu.Unlock()

	out := make([]groupNodeView, 0, len(list))
	for _, it := range list {
		last, lastTS := int64(-1), int64(0)
		if !it.lastSeen.IsZero() {
			last = int64(time.Since(it.lastSeen).Seconds())
			lastTS = it.lastSeen.Unix()
		}
		out = append(out, groupNodeView{
			ID: it.id, Name: it.name, Online: it.online,
			LastSeen: last, LastSeenTS: lastTS,
			Addr: it.addr, Uploaded: bySeeder[it.id], Swarm: true,
		})
	}
	sortNodesByOnline(out)
	return out
}

func sortNodesByOnline(nodes []groupNodeView) {
	for i := 1; i < len(nodes); i++ {
		for j := i; j > 0; j-- {
			a, b := nodes[j-1], nodes[j]
			// 在线优先 → 上传量大的优先
			if a.Online != b.Online {
				if b.Online {
					nodes[j-1], nodes[j] = b, a
					continue
				}
				break
			}
			if a.Uploaded >= b.Uploaded {
				break
			}
			nodes[j-1], nodes[j] = b, a
		}
	}
}

// groupFileView 群组内文件视图。
type groupFileView struct {
	FileKey  string `json:"file_key"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Chunks   int    `json:"chunks"`
	Peers    int    `json:"peers"`
	Seeders  int    `json:"seeders"` // 拥有全部块的节点数（真正能供整包的）
	AvgAvail int    `json:"avg_avail"`
	Uploaded uint64 `json:"uploaded"`
	URL      string `json:"url,omitempty"`
	// AgeSec：最近有活动的距今秒数（不是"登记时长"——swarmFile 不保留登记时刻）
	AgeSec int64 `json:"age_sec"`
	// LastSeenTS：最近活动绝对时间（Unix 秒，0 = 从无 peer）
	LastSeenTS int64 `json:"last_seen_ts"`
}

// apiGroupFiles 群组内共享文件列表。
func (s *Server) apiGroupFiles(w http.ResponseWriter, r *http.Request) {
	sc := scopeFrom(r)
	if sc == nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	st := s.groupFilesOf(sc.Group.Name)
	writeJSON(w, map[string]any{"group": sc.Group.Name, "files": st.Files})
}

// groupStats 群组文件汇总。
//
// 用结构体而不是多返回值：此前是 (files, totalBytes int64, totalChunks uint64)，
// 调用处以 up/down 命名接住，导致概览接口把"块数"当成"存储量"输出。
// 具名字段让这种错误在编译期就不可能发生。
type groupStats struct {
	Files       []groupFileView
	TotalBytes  int64
	TotalChunks uint64
}

// groupFilesOf 汇总群组文件清单。
func (s *Server) groupFilesOf(group string) groupStats {
	if s.swarmRegistry == nil {
		return groupStats{}
	}
	var st groupStats
	now := time.Now()
	for _, sf := range s.swarmRegistry.listAll() {
		if sf.Group != group {
			continue
		}
		full := len(sf.Manifest.ChunkHashes)
		seeders := 0
		for _, p := range sf.Peers {
			// 位图逐位判定"拥有全部块"：ChunkCount 字段来自对端自报，
			// 单独使用可被虚报；位图是块请求的客观结果。
			if countBits(p.Bitmap) >= full {
				seeders++
			}
		}
		name := sf.Manifest.Name
		if name == "" && sf.Manifest.URL != "" {
			parts := strings.Split(sf.Manifest.URL, "/")
			name = parts[len(parts)-1]
		}
		f := groupFileView{
			FileKey: sf.Manifest.FileKey, Name: name,
			Size: sf.Manifest.Size, Chunks: full,
			Peers: len(sf.Peers), Seeders: seeders,
			URL: sf.Manifest.URL,
		}
		// swarmFile 不保留登记时刻，只能给"最近活动距今"，
		// 管理台文案需与之匹配（不叫"登记时长"）
		var newest time.Time
		for _, pr := range sf.Peers {
			if pr.LastSeen.After(newest) {
				newest = pr.LastSeen
			}
		}
		if !newest.IsZero() {
			f.AgeSec = int64(now.Sub(newest).Seconds())
			f.LastSeenTS = newest.Unix()
		}
		st.Files = append(st.Files, f)
		st.TotalBytes += sf.Manifest.Size
		st.TotalChunks += uint64(full)
	}
	return st
}

// apiGroupFileDelete 管理员删除自己群组内的某个文件登记。
//
// 只删 tracker 上的登记（其他节点因此不再被告知该源），不触碰任何节点磁盘
// 上的文件——服务器没有、也不该有这种能力。
func (s *Server) apiGroupFileDelete(w http.ResponseWriter, r *http.Request) {
	sc := scopeFrom(r)
	if sc == nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		FileKey string `json:"file_key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || req.FileKey == "" {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	if s.swarmRegistry == nil {
		http.Error(w, `{"error":"swarm 未启用"}`, http.StatusServiceUnavailable)
		return
	}
	// 归属校验：只能删自己群组的文件。缺了这一步，任何群组管理员
	// 都能删掉别人群组的登记。
	sf, ok := s.swarmRegistry.getPeers(req.FileKey)
	if !ok {
		http.Error(w, `{"error":"文件不存在"}`, http.StatusNotFound)
		return
	}
	if sf.Group != sc.Group.Name {
		http.Error(w, `{"error":"该文件不属于当前群组"}`, http.StatusForbidden)
		return
	}
	if !s.swarmRegistry.remove(req.FileKey) {
		http.Error(w, `{"error":"删除失败"}`, http.StatusNotFound)
		return
	}
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("群组 %s 删除文件登记 %.16s", sc.Group.Name, req.FileKey),
		Status: "completed", Result: "group_file_deleted", Group: sc.Group.Name,
		ActorAddr: s.clientIP(r),
	})
	writeJSON(w, map[string]bool{"ok": true})
}

// apiGroupPasswordReset 重置本群组的管理密码（旧会话全部失效）。
func (s *Server) apiGroupPasswordReset(w http.ResponseWriter, r *http.Request) {
	sc := scopeFrom(r)
	gs := s.groupStore()
	if sc == nil || gs == nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	pass, err := gs.ResetPassword(sc.Group.Name)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	_ = s.sessions().RevokeScope(groupScopeOf(sc.Group.Name))
	// 重置会吊销全部会话（含当前这个），管理员需要用新密码重新登录。
	writeJSON(w, map[string]any{
		"ok": true, "admin_password": pass,
		"notice": "管理密码已重置，所有已登录的管理会话已失效，请用新密码重新登录",
	})
}

// apiGroupRecover 用安全密码重置管理密码。
//
// 这条路径**不需要已有会话**——它存在的意义正是"管理密码忘了"。
// 因此它是攻击面：必须限速（publicLimit）+ 统一错误文案（不区分
// "群组不存在"与"安全密码错误"，否则可枚举群组）。
// 成功后吊销该群组全部既有会话：旧管理密码持有者必须立刻失效。
// recoverGuardKey 安全密码恢复的失败锁定键。
//
// 与登录分开（后缀不同）：恢复用的是**安全密码**，与登录用的管理密码是
// 两个独立凭据。共用计数会让"攻击者刷恢复"把物主锁在登录外。
func recoverGuardKey(ip string) string { return "recover|" + ip }

func (s *Server) apiGroupRecover(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	key := recoverGuardKey(ip)
	if s.loginGuard.locked(key) {
		http.Error(w, `{"error":"失败次数过多，已临时锁定"}`, http.StatusTooManyRequests)
		return
	}
	var req struct {
		Group    string `json:"group"`
		Security string `json:"security_password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	req.Group = strings.TrimSpace(req.Group)
	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}
	newAdmin, err := gs.RecoverAdmin(req.Group, req.Security)
	if err != nil {
		// 失败也记账：安全密码被暴力尝试时必须能事后发现
		s.addEvent(Event{
			Kind: "keyfail", Text: fmt.Sprintf("群组安全密码校验失败: %s", req.Group),
			Status: "failure", Result: "group_recover_failed", Group: req.Group,
			ActorAddr: s.clientIP(r),
		})
		// 统一文案：不区分"群组不存在"、"无安全密码"、"安全密码错"
		if justLocked := s.loginGuard.fail(key); justLocked {
			s.addEvent(Event{
				Kind: "system", Text: fmt.Sprintf("群组恢复锁定生效: %s", ip),
				Status: "rejected", Result: "locked", ActorAddr: ip,
				Error: "too many group recover failures",
			})
		}
		http.Error(w, `{"error":"群组名或安全密码错误"}`, http.StatusUnauthorized)
		return
	}
	s.loginGuard.success(key)
	_ = s.sessions().RevokeScope(groupScopeOf(req.Group))
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("群组 %s 通过安全密码重置管理密码", req.Group),
		Status: "completed", Result: "group_recovered", Group: req.Group,
		ActorAddr: s.clientIP(r),
	})
	writeJSON(w, map[string]any{
		"ok": true, "group": req.Group,
		"admin_password": newAdmin,
		"notice":         "管理密码已重置，原管理密码与所有已登录会话立即失效",
	})
}

// apiGroupSecurityChange 修改安全密码（需要旧安全密码，且需已登录）。
func (s *Server) apiGroupSecurityChange(w http.ResponseWriter, r *http.Request) {
	sc := scopeFrom(r)
	gs := s.groupStore()
	if sc == nil || gs == nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		Old string `json:"old_security_password"`
		New string `json:"new_security_password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	switch err := gs.ChangeSecurity(sc.Group.Name, req.Old, req.New); {
	case errors.Is(err, groupstore.ErrBadSecurity):
		http.Error(w, `{"error":"旧安全密码错误"}`, http.StatusUnauthorized)
		return
	case errors.Is(err, groupstore.ErrWeakSecurity):
		http.Error(w, `{"error":"新安全密码至少 8 个字符"}`, http.StatusBadRequest)
		return
	case errors.Is(err, groupstore.ErrNoSecurity):
		http.Error(w, `{"error":"该群组未设置安全密码"}`, http.StatusConflict)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("群组 %s 修改安全密码", sc.Group.Name),
		Status: "completed", Result: "group_security_changed", Group: sc.Group.Name,
		ActorAddr: s.clientIP(r),
	})
	// 修改安全密码不吊销管理会话：两者是不同凭据，改安全密码
	// 不应把正在工作的管理员踢下线。
	writeJSON(w, map[string]bool{"ok": true})
}

// apiGroupExists 群组存在性查询（供客户端加入前的前置校验）。
//
// 只返回布尔值：不泄漏成员、文件等任何群组内容，因此可以公开。
// 判定规则与 groupAllowed 完全一致——否则会出现"客户端以为存在、
// 服务端拒绝"的矛盾答案。
func (s *Server) apiGroupExists(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("qz"))
	if name == "" {
		http.Error(w, `{"error":"qz required"}`, http.StatusBadRequest)
		return
	}
	if len(name) > maxGroupNameLen {
		http.Error(w, `{"error":"qz too long"}`, http.StatusBadRequest)
		return
	}
	// allow_reason 解释 allowed 为什么是这个值。
	//
	// 没有它，客户端只知道"能/不能"，无法区分"确实已登记"、"白名单放行"、
	// "准入关闭"与"存储故障 fail-open"——而最后一种需要告警。
	gs := s.groupStore()
	reason := "registered"
	switch {
	case !s.conf().EnforceGroupExist:
		reason = "open_mode" // 准入关闭：任意群组名都可用
	case gs == nil || gs.Memory():
		reason = "storage_degraded" // fail-open：库不可用，不阻断信令
	default:
		if err := gs.Admission(name); err != nil {
			if errors.Is(err, groupstore.ErrDisabled) {
				reason = "disabled"
			} else if errors.Is(err, groupstore.ErrNotFound) {
				reason = "whitelist" // 未登记；能否放行看白名单，下面修正
				if !s.groupAllowed(name) {
					reason = "not_registered"
				}
			} else {
				reason = "query_error"
			}
		}
	}
	writeJSON(w, map[string]any{
		"group": name,
		// allowed 是"现在能否加入"的权威答案。
		"allowed":      s.groupAllowed(name),
		"allow_reason": reason,
		// registered 是"是否真的在库里登记过"，与 allowed 分开返回，
		// 便于管理台区分"开放模式放行"和"确实已创建"。
		"registered":       gs != nil && gs.Exists(name),
		"enforce":          s.conf().EnforceGroupExist,
		"storage_degraded": gs != nil && gs.Memory(),
	})
}
