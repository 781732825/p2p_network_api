package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"p2p/pkg/groupstore"
)

// 系统管理员群组管理端点（全群组视角）。
//
// 与群组管理员端点的区别在于**权限边界**：
//   - 系统管理员在这里能做群组管理员的全部操作，还能禁用/删除群组、
//     强制重置密码（不需要安全密码）、改备注。
//   - 群组管理员的 token 访问本组端点一律 403，防止越权扩散。

// mountAdminGroupRoutes 注册系统管理员群组端点（挂 s.auth，作用域 system）。
func (s *Server) mountAdminGroupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/admin/groups", s.auth(s.apiAdminGroups))
	mux.HandleFunc("/api/admin/group/disable", s.auth(postOnly(s.apiAdminGroupDisable)))
	mux.HandleFunc("/api/admin/group/enable", s.auth(postOnly(s.apiAdminGroupEnable)))
	mux.HandleFunc("/api/admin/group/delete", s.auth(postOnly(s.apiAdminGroupDelete)))
	mux.HandleFunc("/api/admin/group/reset-password", s.auth(postOnly(s.apiAdminGroupResetPassword)))
	mux.HandleFunc("/api/admin/group/note", s.auth(postOnly(s.apiAdminGroupNote)))
}

// adminGroupView 系统管理员看到的群组条目（含运行期统计）。
type adminGroupView struct {
	Name      string `json:"name"`
	Note      string `json:"note"`
	CreatedAt int64  `json:"created_at"`
	CreatedBy string `json:"created_by"`
	Disabled  bool   `json:"disabled"`
	// 运行期统计（非持久化）
	Nodes     int    `json:"nodes"`
	Online    int    `json:"online"`
	Files     int    `json:"files"`
	FilesSize int64  `json:"files_size"`
	P2PUp     uint64 `json:"p2p_upload"`
	P2PDown   uint64 `json:"p2p_download"`
}

// apiAdminGroups 列出全部群组，附带每个群组的运行期统计。
//
// 统计口径与群组管理员端点完全一致（复用 groupNodesOf / groupFilesOf），
// 否则系统管理员与群组管理员会看到不同的数字，互相（以及用户）都无法解释。
func (s *Server) apiAdminGroups(w http.ResponseWriter, r *http.Request) {
	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}
	groups, err := gs.List()
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}

	// 关键词过滤在服务端完成：群组可能很多，前端传全量再筛会浪费带宽
	kw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))

	out := make([]adminGroupView, 0, len(groups))
	for _, g := range groups {
		if kw != "" && !strings.Contains(strings.ToLower(g.Name), kw) &&
			!strings.Contains(strings.ToLower(g.AdminNote), kw) {
			continue
		}
		v := adminGroupView{
			Name: g.Name, Note: g.AdminNote,
			CreatedAt: g.CreatedAt.Unix(), CreatedBy: g.CreatedBy,
			Disabled: g.Disabled,
		}
		nodes := s.groupNodesOf(g.Name)
		v.Nodes = len(nodes)
		for _, n := range nodes {
			if n.Online {
				v.Online++
			}
		}
		st := s.groupFilesOf(g.Name)
		v.Files, v.FilesSize = len(st.Files), st.TotalBytes
		if s.swarmRegistry != nil {
			v.P2PUp, v.P2PDown, _ = s.swarmRegistry.groupCreditSnapshot(g.Name)
		}
		out = append(out, v)
	}

	// 汇总值单独给出：前端概览卡片不必再遍历求和
	var totalNodes, totalOnline, totalFiles int
	var totalSize int64
	var totalUp, totalDown uint64
	for _, v := range out {
		totalNodes += v.Nodes
		totalOnline += v.Online
		totalFiles += v.Files
		totalSize += v.FilesSize
		totalUp += v.P2PUp
		totalDown += v.P2PDown
	}

	stats := gs.StatsOf()
	writeJSON(w, map[string]any{
		"groups": out,
		"total":  len(out),
		"storage": map[string]any{
			"groups_total":    stats.Total,
			"groups_disabled": stats.Disabled,
			"nodes":           totalNodes,
			"online":          totalOnline,
			"files":           totalFiles,
			"files_size":      totalSize,
			"p2p_upload":      totalUp,
			"p2p_download":    totalDown,
		},
		"memory_mode": gs.Memory(),
	})
}

// adminGroupReq 系统管理员群组操作的统一请求体。
type adminGroupReq struct {
	Group string `json:"group"`
	Note  string `json:"note"`
}

func decodeAdminGroupReq(w http.ResponseWriter, r *http.Request) (*adminGroupReq, bool) {
	var req adminGroupReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return nil, false
	}
	req.Group = strings.TrimSpace(req.Group)
	if req.Group == "" {
		http.Error(w, `{"error":"group required"}`, http.StatusBadRequest)
		return nil, false
	}
	return &req, true
}

// adminGroupErr 把 groupstore 错误映射为 HTTP 响应。
func adminGroupErr(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, groupstore.ErrNotFound):
		http.Error(w, `{"error":"群组不存在"}`, http.StatusNotFound)
	case errors.Is(err, groupstore.ErrClosed):
		http.Error(w, `{"error":"群组存储已关闭"}`, http.StatusServiceUnavailable)
	case err != nil:
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
	default:
		return false
	}
	return true
}

// apiAdminGroupDisable 禁用群组：客户端无法再加入，登记数据保留。
func (s *Server) apiAdminGroupDisable(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeAdminGroupReq(w, r)
	if !ok {
		return
	}
	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}
	if err := gs.SetDisabled(req.Group, true); adminGroupErr(w, err) {
		return
	}
	// 禁用即吊销该群组全部会话：否则已登录的管理员仍能继续操作
	_ = s.sessions().RevokeScope(groupScopeOf(req.Group))
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("系统管理员禁用群组 %s", req.Group),
		Status: "completed", Result: "group_disabled", Group: req.Group,
		ActorAddr: s.clientIP(r),
	})
	writeJSON(w, map[string]bool{"ok": true})
}

// apiAdminGroupEnable 恢复被禁用的群组。
func (s *Server) apiAdminGroupEnable(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeAdminGroupReq(w, r)
	if !ok {
		return
	}
	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}
	if err := gs.SetDisabled(req.Group, false); adminGroupErr(w, err) {
		return
	}
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("系统管理员启用群组 %s", req.Group),
		Status: "completed", Result: "group_enabled", Group: req.Group,
		ActorAddr: s.clientIP(r),
	})
	writeJSON(w, map[string]bool{"ok": true})
}

// apiAdminGroupDelete 删除群组及其全部登记。
//
// 这是**不可逆**操作：同时清除 SQLite 记录、该群组的 swarm 登记与会话。
// 不触碰任何节点磁盘上的文件——服务器没有这种能力，也不该有。
func (s *Server) apiAdminGroupDelete(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeAdminGroupReq(w, r)
	if !ok {
		return
	}
	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}
	if err := gs.Delete(req.Group); adminGroupErr(w, err) {
		return
	}
	// 清掉该群组在 tracker 上的全部登记，否则残留条目会一直出现在文件列表里
	removed := 0
	if s.swarmRegistry != nil {
		for _, sf := range s.swarmRegistry.listAll() {
			if sf.Group == req.Group {
				if s.swarmRegistry.remove(sf.Manifest.FileKey) {
					removed++
				}
			}
		}
	}
	_ = s.sessions().RevokeScope(groupScopeOf(req.Group))
	s.addEvent(Event{
		Kind:   "manage",
		Text:   fmt.Sprintf("系统管理员删除群组 %s（连带 %d 条文件登记）", req.Group, removed),
		Status: "completed", Result: "group_deleted", Group: req.Group,
		ActorAddr: s.clientIP(r),
	})
	writeJSON(w, map[string]any{"ok": true, "removed_files": removed})
}

// apiAdminGroupResetPassword 强制重置管理密码（不需要安全密码）。
func (s *Server) apiAdminGroupResetPassword(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeAdminGroupReq(w, r)
	if !ok {
		return
	}
	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}
	pass, err := gs.ForceResetAdmin(req.Group)
	if adminGroupErr(w, err) {
		return
	}
	_ = s.sessions().RevokeScope(groupScopeOf(req.Group))
	s.addEvent(Event{
		Kind: "manage", Text: fmt.Sprintf("系统管理员强制重置群组 %s 的管理密码", req.Group),
		Status: "completed", Result: "group_force_reset", Group: req.Group,
		ActorAddr: s.clientIP(r),
	})
	writeJSON(w, map[string]any{
		"ok": true, "group": req.Group, "admin_password": pass,
		"notice": "管理密码已强制重置，该群组全部已登录会话已失效",
	})
}

// apiAdminGroupNote 修改群组备注。
func (s *Server) apiAdminGroupNote(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeAdminGroupReq(w, r)
	if !ok {
		return
	}
	gs := s.groupStore()
	if gs == nil {
		http.Error(w, `{"error":"群组存储不可用"}`, http.StatusServiceUnavailable)
		return
	}
	if err := gs.SetNote(req.Group, req.Note); adminGroupErr(w, err) {
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
