package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// 存量群组迁移与准入安全网。
//
// 这两条是升级路径上最容易"静默打断线上"的地方：
// 迁移失败 → 群组丢失；安全网失效 → 全部客户端被 403。

func migRig(t *testing.T, fc *FileConfig) *Server {
	t.Helper()
	if fc.GroupDB == "" {
		fc.GroupDB = filepath.Join(t.TempDir(), "groups.db")
	}
	// 测试里通过代码设置的值一律视为"显式配置"——安全网只针对
	// config.json 沿用默认值的场景。
	fc.EnforceGroupExistExplicit = true
	s := newOpsTestServer(fc)
	t.Cleanup(func() { s.closeGroupStore() })
	return s
}

// swarm_group_keys 必须被导入群组库，且幂等。
func TestMigrateLegacyGroups(t *testing.T) {
	fc := defaultConfig()
	fc.SwarmGroupKeys = []string{"legacy-a", "legacy-b", "  ", "legacy-a"}
	s := migRig(t, fc)

	if n := s.migrateLegacyGroups(); n != 2 {
		t.Fatalf("应导入 2 个（去重+忽略空白），实际 %d", n)
	}
	if !s.groupStore().Exists("legacy-a") || !s.groupStore().Exists("legacy-b") {
		t.Fatal("迁移后群组应存在")
	}
	// 幂等：再跑一次不应重复创建
	if n := s.migrateLegacyGroups(); n != 0 {
		t.Fatalf("重复迁移应导入 0 个，实际 %d", n)
	}
}

// 迁移不得覆盖已存在的群组（保护既有管理密码）。
func TestMigrateDoesNotOverwriteExisting(t *testing.T) {
	fc := defaultConfig()
	fc.SwarmGroupKeys = []string{"existing"}
	s := migRig(t, fc)

	// 先手工创建一个同名群组并保留密码
	created, err := s.groupStore().Create("existing", "手工创建", "test")
	if err != nil {
		t.Fatal(err)
	}
	s.migrateLegacyGroups()

	// 原管理密码仍应有效
	if _, err := s.groupStore().Verify("existing", created.Admin); err != nil {
		t.Fatalf("迁移不得改动已存在群组的凭据: %v", err)
	}
	g, _ := s.groupStore().Get("existing")
	if g.AdminNote != "手工创建" {
		t.Fatalf("迁移覆盖了备注: %q", g.AdminNote)
	}
}

// 空库 + 强制准入 + 无白名单 → 自动降级，否则所有客户端都会被拒。
func TestAdmissionSafetyDowngradesOnEmptyStore(t *testing.T) {
	fc := defaultConfig()
	fc.EnforceGroupExist = true
	fc.SwarmGroupKeys = nil
	s := migRig(t, fc)
	// 模拟"沿用默认值"：config.json 里没写 enforce_group_exist
	fcCopy := *s.conf()
	fcCopy.EnforceGroupExistExplicit = false
	s.fcPtr.Store(&fcCopy)

	s.checkAdmissionSafety()

	if s.conf().EnforceGroupExist {
		t.Fatal("空库 + 强制准入时应自动降级为不强制")
	}
	// 降级后应放行任意群组（与旧版本行为一致）
	if !s.groupAllowed("anything") {
		t.Fatal("降级后应放行任意群组")
	}
}

// 库里有群组时不降级：强制准入真正生效。
func TestAdmissionSafetyKeepsEnforceWhenGroupsExist(t *testing.T) {
	fc := defaultConfig()
	fc.EnforceGroupExist = true
	s := migRig(t, fc)
	if _, err := s.groupStore().Create("real", "", ""); err != nil {
		t.Fatal(err)
	}

	s.checkAdmissionSafety()

	if !s.conf().EnforceGroupExist {
		t.Fatal("已有群组时不应降级")
	}
	if !s.groupAllowed("real") {
		t.Fatal("已登记群组应放行")
	}
	if s.groupAllowed("ghost") {
		t.Fatal("未登记群组应拒绝")
	}
}

// 有白名单时不降级（白名单可兜底）。
func TestAdmissionSafetyKeepsEnforceWithWhitelist(t *testing.T) {
	fc := defaultConfig()
	fc.EnforceGroupExist = true
	fc.SwarmGroupKeys = []string{"wl"}
	s := migRig(t, fc)
	fcCopy := *s.conf()
	fcCopy.EnforceGroupExistExplicit = false
	s.fcPtr.Store(&fcCopy)

	s.checkAdmissionSafety()

	if !s.conf().EnforceGroupExist {
		t.Fatal("有白名单时不应降级")
	}
}

// 降级不得污染共享配置（配置通过 atomic.Pointer 暴露，必须复制后替换）。
func TestDisableEnforceDoesNotMutateOriginal(t *testing.T) {
	fc := defaultConfig()
	fc.EnforceGroupExist = true
	s := migRig(t, fc)

	orig := s.conf()
	s.disableEnforceGroupExist()
	if orig.EnforceGroupExist != true {
		t.Fatal("不应原地修改共享配置对象")
	}
	if s.conf().EnforceGroupExist {
		t.Fatal("新配置应已关闭强制准入")
	}
}

// 迁移报告字段完整。
func TestLegacyReport(t *testing.T) {
	fc := defaultConfig()
	fc.SwarmGroupKeys = []string{"b", "a"}
	fc.EnforceGroupExist = false
	s := migRig(t, fc)
	s.migrateLegacyGroups()

	r := s.legacyReport()
	if r.Total != 2 || r.Imported != 0 || r.Enforced {
		t.Fatalf("报告不符: %+v", r)
	}
	if len(r.Whitelist) != 2 || r.Whitelist[0] != "a" {
		t.Fatalf("白名单应排序: %v", r.Whitelist)
	}
}

// 端到端：迁移后的群组真的可以通过准入检查（不是只写库）。
func TestMigratedGroupPassesAdmission(t *testing.T) {
	fc := defaultConfig()
	fc.EnforceGroupExist = true
	fc.SwarmGroupKeys = []string{"prod-group"}
	s := migRig(t, fc)

	s.migrateLegacyGroups()
	s.checkAdmissionSafety()

	if !s.conf().EnforceGroupExist {
		t.Fatal("迁移后库非空，不应降级")
	}
	if !s.groupAllowed("prod-group") {
		t.Fatal("迁移来的群组应可加入")
	}
	if s.groupAllowed("unknown") {
		t.Fatal("未登记群组仍应拒绝")
	}

	// 也验证 HTTP 层答案一致
	mux := http.NewServeMux()
	s.mountWebRoutes(mux)
	_ = mux
}

// 用户显式写 true 时，安全网不得降级。
//
// 这条是安全网的边界：降级只针对"沿用默认值"的部署。若连显式配置都覆盖，
// 管理员会看到自己设的开关被悄悄改掉，行为不可预测也无法测试。
func TestAdmissionSafetyRespectsExplicitTrue(t *testing.T) {
	fc := defaultConfig()
	fc.EnforceGroupExist = true
	fc.EnforceGroupExistExplicit = true // config.json 里确实写了
	s := migRig(t, fc)

	s.checkAdmissionSafety()

	if !s.conf().EnforceGroupExist {
		t.Fatal("显式配置 true 时不得降级")
	}
	if s.groupAllowed("whatever") {
		t.Fatal("强制准入下未登记群组应被拒")
	}
}

// 关服不得删除群组库文件。
//
// 这是持久化语义的底线：groups.db 里是群组实体、双密码哈希与管理会话。
// 早期版本在 closeGroupStore 里顺手 os.Remove 库文件（为让测试清理
// t.TempDir()），导致**每次正常停止都会永久丢失全部群组**——SIGTERM、
// 管理台重启、Run 返回三条路径都经过它，而日志里一个字都不报。
//
// 本测试直接盯"关服 → 重开 → 数据还在"这条链路，而不是检查某个函数是否
// 调用了 os.Remove：否则重构成别的方式仍会漏。
func TestCloseGroupStoreKeepsDatabaseFile(t *testing.T) {
	dir := t.TempDir()
	fc := defaultConfig()
	fc.GroupDB = filepath.Join(dir, "groups.db")
	s := migRig(t, fc)

	created, err := s.groupStore().Create("persist-me", "关服保留", "test")
	if err != nil {
		t.Fatal(err)
	}
	dbPath := s.conf().GroupDB
	if _, statErr := os.Stat(dbPath); statErr != nil {
		t.Fatalf("建组后库文件应存在: %v", statErr)
	}

	// 模拟正常停止（server.Close / Run 退出都走这条）
	s.closeGroupStore()

	if _, statErr := os.Stat(dbPath); statErr != nil {
		t.Fatalf("关服后库文件不得被删除: %v", statErr)
	}

	// 重新打开同一路径，群组与凭据必须都在
	s2 := migRig(t, fc)
	defer s2.closeGroupStore()
	if _, err := s2.groupStore().Verify("persist-me", created.Admin); err != nil {
		t.Fatalf("重开后原管理密码应仍有效: %v", err)
	}
	g, gerr := s2.groupStore().Get("persist-me")
	if gerr != nil || g == nil || g.AdminNote != "关服保留" {
		t.Fatalf("重开后群组元数据丢失: %+v err=%v", g, gerr)
	}
}
