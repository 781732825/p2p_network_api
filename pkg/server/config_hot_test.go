package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
)

// TestConfigHotSemanticsCoverAllFields 保证 hot/restart 两张表覆盖所有
// FileConfig 字段。
//
// 为什么必须测：这张表是"保存后哪些生效"的唯一真源，新增配置字段时若漏登记，
// 前端就永远不知道该提示"需重启"——而漏登记不会让任何功能失败，只会让人
// 反复重启或误以为没生效。这类"知识表腐烂"只能靠反射比对来盯。
func TestConfigHotSemanticsCoverAllFields(t *testing.T) {
	known := knownConfigFields()
	if len(known) == 0 {
		t.Fatal("knownConfigFields 返回空（反射失效？）")
	}

	registered := make(map[string]string, len(hotConfigFields)+len(restartConfigFields))
	for _, f := range hotConfigFields {
		registered[f] = "hot"
	}
	for _, f := range restartConfigFields {
		registered[f] = "restart"
	}

	var missing, extra []string
	for _, f := range known {
		if _, ok := registered[f]; !ok {
			missing = append(missing, f)
		}
	}
	for f := range registered {
		found := false
		for _, k := range known {
			if k == f {
				found = true
				break
			}
		}
		if !found {
			extra = append(extra, f)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)

	if len(missing) > 0 {
		t.Errorf("以下字段未在 hotConfigFields / restartConfigFields 登记，"+
			"前端将无法告知用户是否需要重启:\n  %v", missing)
	}
	if len(extra) > 0 {
		t.Errorf("以下字段在这两张表里但 FileConfig 没有对应 json tag"+
			"（拼写错误或字段已删）:\n  %v", extra)
	}

	// 同一字段不能既热生效又需重启
	seen := make(map[string]bool)
	for _, f := range hotConfigFields {
		seen[f] = true
	}
	for _, f := range restartConfigFields {
		if seen[f] {
			t.Errorf("字段 %q 同时出现在 hot 与 restart 表里", f)
		}
	}
}

// TestApplyReportOnlyReportsChangedFiles 只报告实际变化的字段。
//
// 什么都没改时必须返回空列表——否则管理员保存一次就会被提示
// "以下 10 项需要重启"，而实际一项都没变。
func TestApplyReportOnlyReportsChangedFiles(t *testing.T) {
	old := defaultConfig()
	cur := *old // 完全相同的副本

	rep := applyReport(old, &cur)
	if len(rep.Applied) != 0 || len(rep.NeedRestart) != 0 {
		t.Fatalf("未改任何字段却报告了变更: applied=%v restart=%v",
			rep.Applied, rep.NeedRestart)
	}
}

// TestApplyReportClassifiesCorrectly 验证分类正确。
//
// 这是核心断言：改 min_api_version（热）与改 port（需重启）必须分开报告。
// 此前管理台对两者都说"需要重启"，改 min_api_version 的人会以为没生效。
func TestApplyReportClassifiesCorrectly(t *testing.T) {
	old := defaultConfig()
	cur := *old
	cur.MinAPIVer = old.MinAPIVer + 1 // 热生效
	cur.Port = old.Port + 1           // 需重启

	rep := applyReport(old, &cur)
	if !containsStr(rep.Applied, "min_api_version") {
		t.Errorf("min_api_version 应出现在 Applied，实际 %v", rep.Applied)
	}
	if !containsStr(rep.NeedRestart, "port") {
		t.Errorf("port 应出现在 NeedRestart，实际 %v", rep.NeedRestart)
	}
	if containsStr(rep.Applied, "port") {
		t.Error("port 不该出现在 Applied")
	}
	if containsStr(rep.NeedRestart, "min_api_version") {
		t.Error("min_api_version 不该出现在 NeedRestart")
	}
}

// TestApplyReportGroupsCoverBothTables 分组说明必须与两张表一致。
//
// 前端直接用 Groups 渲染，如果它与 hot/restart 表不一致，
// 用户看到的分组说明就是错的。
func TestApplyReportGroupsCoverBothTables(t *testing.T) {
	rep := applyReport(nil, nil)
	if len(rep.Groups) != 2 {
		t.Fatalf("期望 2 个分组，实际 %d", len(rep.Groups))
	}

	groupOf := func(label string) map[string]bool {
		m := make(map[string]bool)
		for _, g := range rep.Groups {
			if g.Label == label {
				for _, f := range g.Fields {
					m[f] = true
				}
			}
		}
		return m
	}
	hotGroup := groupOf("保存后立即生效")
	restartGroup := groupOf("需要重启才生效")

	for _, f := range hotConfigFields {
		if !hotGroup[f] {
			t.Errorf("hot 字段 %q 不在「保存后立即生效」分组里", f)
		}
	}
	for _, f := range restartConfigFields {
		if !restartGroup[f] {
			t.Errorf("restart 字段 %q 不在「需要重启才生效」分组里", f)
		}
	}
	if len(hotGroup) != len(hotConfigFields) {
		t.Errorf("热生效分组有 %d 项，hotConfigFields 有 %d 项",
			len(hotGroup), len(hotConfigFields))
	}
	if len(restartGroup) != len(restartConfigFields) {
		t.Errorf("需重启分组有 %d 项，restartConfigFields 有 %d 项",
			len(restartGroup), len(restartConfigFields))
	}
}

// TestApplyReportSliceFieldsDetected 切片字段（如 swarm_group_keys）的变更
// 必须被反射比较捕捉到——这正是手写比较最容易漏的一类。
func TestApplyReportSliceFieldsDetected(t *testing.T) {
	old := defaultConfig()
	cur := *old
	cur.SwarmGroupKeys = []string{"team-a", "team-b"}

	rep := applyReport(old, &cur)
	if !containsStr(rep.Applied, "swarm_group_keys") {
		t.Errorf("swarm_group_keys 的变更未被检测到: %v", rep.Applied)
	}

	// 同内容不同底层数组：值相等就不算变更
	cur2 := *old
	cur2.SwarmGroupKeys = append([]string(nil), old.SwarmGroupKeys...)
	rep2 := applyReport(old, &cur2)
	if containsStr(rep2.Applied, "swarm_group_keys") {
		t.Error("内容相同的切片不该算变更（reflect.DeepEqual 语义）")
	}
}

// TestApplyReportExplicitFlagNotReported EnforceGroupExistExplicit 是
// `json:"-"`，它不该出现在任何报告里（它是内部状态，不是用户可见配置）。
func TestApplyReportExplicitFlagNotReported(t *testing.T) {
	old := defaultConfig()
	cur := *old
	cur.EnforceGroupExistExplicit = !old.EnforceGroupExistExplicit

	rep := applyReport(old, &cur)
	for _, f := range append(rep.Applied, rep.NeedRestart...) {
		if f == "enforce_group_exist_explicit" || f == "-" {
			t.Errorf("内部状态字段不该出现在报告里: %q", f)
		}
	}
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// 防止 reflect 的值比较被意外替换成语义不同的实现
var _ = reflect.DeepEqual

// TestConfigSaveReportsApplySemantics 端到端验证 /api/config/save 的响应
// 里带 apply 报告，且分类正确。
//
// 这条是本次修复的验收点：改 min_api_version 必须报"已生效"，
// 改 port 必须报"需重启"。
func TestConfigSaveReportsApplySemantics(t *testing.T) {
	maxN := 100
	lt := newLifetimeStats()
	s := &Server{
		logf:          func(string, ...any) {},
		events:        newLifetimeEventLog(maxN, lt.runID, &lt.eventSeq),
		closed:        make(chan struct{}),
		saveMu:        sync.Mutex{},
		swarmRegistry: newSwarmRegistry(),
	}
	tmp := t.TempDir()
	s.cfg.ConfigPath = filepath.Join(tmp, "config.json")
	t.Cleanup(func() { s.closeGroupStore() })

	base := defaultConfig()
	s.fcPtr.Store(base)
	if err := SaveConfigFile(s.cfg.ConfigPath, base); err != nil {
		t.Fatalf("初始化配置: %v", err)
	}

	saved := *base
	saved.MinAPIVer = base.MinAPIVer + 1
	saved.Port = base.Port + 1
	body, _ := json.Marshal(&saved)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/config/save", bytes.NewReader(body))
	s.apiConfigSave(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK    bool              `json:"ok"`
		Apply configApplyReport `json:"apply"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应: %v (body=%s)", err, rec.Body.String())
	}
	if !resp.OK {
		t.Fatal("ok 应为 true")
	}
	if !containsStr(resp.Apply.Applied, "min_api_version") {
		t.Errorf("min_api_version 应在 applied 里，实际 %v", resp.Apply.Applied)
	}
	if !containsStr(resp.Apply.NeedRestart, "port") {
		t.Errorf("port 应在 need_restart 里，实际 %v", resp.Apply.NeedRestart)
	}
	if len(resp.Apply.Groups) != 2 {
		t.Errorf("应返回 2 个分组说明，实际 %d", len(resp.Apply.Groups))
	}
}

// TestConfigSaveNoChangeReportsNothing 保存但无变更时不该吓唬用户。
func TestConfigSaveNoChangeReportsNothing(t *testing.T) {
	maxN := 100
	lt := newLifetimeStats()
	s := &Server{
		logf:          func(string, ...any) {},
		events:        newLifetimeEventLog(maxN, lt.runID, &lt.eventSeq),
		closed:        make(chan struct{}),
		saveMu:        sync.Mutex{},
		swarmRegistry: newSwarmRegistry(),
	}
	tmp := t.TempDir()
	s.cfg.ConfigPath = filepath.Join(tmp, "config.json")
	t.Cleanup(func() { s.closeGroupStore() })

	base := defaultConfig()
	s.fcPtr.Store(base)
	if err := SaveConfigFile(s.cfg.ConfigPath, base); err != nil {
		t.Fatalf("初始化配置: %v", err)
	}

	body, _ := json.Marshal(base)
	rec := httptest.NewRecorder()
	s.apiConfigSave(rec, httptest.NewRequest(http.MethodPost, "/api/config/save", bytes.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var resp struct {
		Apply configApplyReport `json:"apply"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Apply.NeedRestart) != 0 {
		t.Errorf("原样保存不该报告需重启字段: %v", resp.Apply.NeedRestart)
	}
}
