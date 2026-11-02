package server

import (
	"sort"
	"strings"

	"p2p/pkg/groupstore"
)

// 存量群组迁移。
//
// 背景：`enforce_group_exist` 默认为 true（客户端加入前必须确认群组已登记）。
// 升级前的部署里，群组只是 tracker 内存中的一串名字，没有 SQLite 记录；
// 升级后这些群组会立刻被拒绝，正在使用的客户端全部连不上。
//
// 处理原则：**默认不阻断**。
//   - 启动时把 `swarm_group_keys`（旧白名单）导入 SQLite，使白名单平滑升级为
//     真实群组实体；
//   - 若开启强制准入、白名单为空、且库里一个群组都没有，说明很可能是"从旧版本
//     升级上来的开放部署"，此时**自动降级为不强制**并打印醒目警告，而不是让
//     所有客户端静默失败。
//
// 这两条都必须留下日志：自动降级是隐藏的行为改变，运维必须看得见。

// migrateLegacyGroups 把配置里的群组白名单导入群组库。
//
// 幂等：已存在的群组跳过（不覆盖既有管理密码）。
// 返回导入数量。
func (s *Server) migrateLegacyGroups() int {
	keys := s.conf().SwarmGroupKeys
	if len(keys) == 0 {
		return 0
	}
	gs := s.groupStore()
	if gs == nil {
		return 0
	}
	imported := 0
	for _, k := range keys {
		name := strings.TrimSpace(k)
		if name == "" {
			continue
		}
		if gs.Exists(name) {
			continue
		}
		// 用固定占位备注标记来源，便于运维区分"迁移来的"与"用户创建的"
		if _, err := gs.Create(name, "（由 config.json 的 swarm_group_keys 自动迁移）", "config-migration"); err == nil {
			imported++
			s.logf("迁移：群组 %q 已从 swarm_group_keys 导入群组库"+
				"（该群组尚无管理员密码，如需管理请在管理台重置）", name)
		}
	}
	return imported
}

// checkAdmissionSafety 在强制准入可能导致"全部客户端被拒"时自动降级。
//
// 触发条件（四者同时满足）：
//  1. enforce_group_exist 为 true；
//  2. 该值**不是**用户在 config.json 里显式设定的（EnforceGroupExistExplicit）；
//  3. swarm_group_keys 为空（没有白名单可以兜住）；
//  4. 群组库里一个群组都没有。
//
// 第 2 条是关键：用户明确写下 `"enforce_group_exist": true` 时，说明他就是要
// 强制准入，此时"库里没群组"是正常状态（还没建群），降级会违背其意图，也让
// 行为无法预测、无法测试。安全网只针对"沿用默认值、从旧版本升级上来"的部署。
//
// 这正是"从旧版本升级、从没用过群组管理台"的形态：此时强制准入没有任何
// 群组可供匹配，所有 swarm 相关请求都会 403。与其让用户面对无解的错误，
// 不如降级并明确告知如何恢复。
func (s *Server) checkAdmissionSafety() {
	if !s.conf().EnforceGroupExist {
		return
	}
	if s.conf().EnforceGroupExistExplicit {
		return // 用户明确选择了强制准入，尊重其意图
	}
	if len(s.conf().SwarmGroupKeys) > 0 {
		return // 白名单可兜底
	}
	gs := s.groupStore()
	if gs == nil {
		return
	}
	stats := gs.StatsOf()
	if stats.Total > 0 {
		return // 已有群组，准入真正生效
	}
	// 降级
	s.disableEnforceGroupExist()
	s.logf("警告：已启用 enforce_group_exist，但群组库为空且未配置 swarm_group_keys。")
	s.logf("警告：这会导致所有客户端无法加入任何群组，因此本次运行自动降级为不强制。")
	s.logf("警告：如需真正的准入控制，请先创建群组（管理台 → 群组 → 新建），")
	s.logf("警告：或把现有群组名写入 config.json 的 swarm_group_keys。")
}

// disableEnforceGroupExist 运行期关闭强制准入。
//
// 配置通过 atomic.Pointer 暴露给并发读取方，因此必须**复制**后替换，
// 不能原地改（原地改会与并发读产生数据竞争）。
// 这一项是"安全网"性质：为了不让服务整体不可用，运行期降级优于拒绝启动。
func (s *Server) disableEnforceGroupExist() {
	old := s.fcPtr.Load()
	if old == nil || !old.EnforceGroupExist {
		return
	}
	cp := *old
	cp.EnforceGroupExist = false
	s.fcPtr.Store(&cp)
}

// LegacyGroupReport 迁移报告（供管理台展示与排障）。
type LegacyGroupReport struct {
	Imported  int      `json:"imported"`
	Whitelist []string `json:"whitelist"`
	Enforced  bool     `json:"enforced"`
	Total     int      `json:"groups_total"`
}

// legacyReport 生成当前迁移状态。
func (s *Server) legacyReport() LegacyGroupReport {
	r := LegacyGroupReport{
		Whitelist: append([]string(nil), s.conf().SwarmGroupKeys...),
		Enforced:  s.conf().EnforceGroupExist,
	}
	sort.Strings(r.Whitelist)
	if gs := s.groupStore(); gs != nil {
		r.Total = gs.StatsOf().Total
	}
	return r
}

// 编译期确认 groupstore 已被本文件引用（避免跨文件重命名时静默失配）。
var _ = groupstore.ErrNotFound
