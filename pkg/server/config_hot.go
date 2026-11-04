// 配置热生效语义：区分「保存即生效」与「需要重启」。
//
// 为什么单独一个文件：这个知识此前只存在于代码里（谁读 conf()、谁只在启动
// 时读一次），而管理台一律提示"保存后需要重启"。结果是两个方向的误导：
//
//   - 管理员改了 min_api_version，看到"需重启"就以为没生效 → 反复重启
//   - 管理员以为重启前不改行为 → 实际上客户端立刻开始被拒
//
// 维护约定：新增配置字段时，必须在 hotFields 或 restartFields 里登记。
// `TestConfigHotSemanticsCoverAllFields` 会反射比对 FileConfig 的 json tag，
// 漏登记直接失败——这样这张表不会随字段增加而腐烂。
package server

import (
	"reflect"
	"sort"
	"strings"
)

// configFieldGroup 一组应用时机相同的配置字段。
//
// 字段名用 json tag（与 config.json / API 一致），便于前端直接展示。
type configFieldGroup struct {
	// Label 给用户看的中文说明
	Label string `json:"label"`
	// Fields 该组包含的 json 字段名
	Fields []string `json:"fields"`
}

// configApplyReport 一次配置保存的实际效果。
//
// 为什么由服务端判定而不是前端硬编码：哪些字段热生效取决于服务端
// **运行期是否读 conf()**，那是实现细节，会随代码演进而变。放在服务端
// 才能保证文案永远与实际行为一致。
type configApplyReport struct {
	// Applied 保存后立即生效的字段
	Applied []string `json:"applied"`
	// NeedRestart 需要重启才生效的字段
	NeedRestart []string `json:"need_restart"`
	// Groups 按应用时机分组的中文说明（供前端直接渲染）
	Groups []configFieldGroup `json:"groups"`
}

// hotConfigFields 保存后立即生效的字段。
//
// 判据：该字段在运行期被 `s.conf().X` 读取（每次读都取最新的原子指针），
// 或保存路径显式做了热应用（如 EventMax 走 events.SetMax）。
var hotConfigFields = []string{
	"min_api_version",        // 信令注册/握手/swarm 写端点每次都读
	"min_ver_msg",            // 与 min_api_version 同处读取（低版本拒绝文案）
	"sig_secure",             // 每个信令包都判
	"sig_replay",             // 同上
	"sig_replay_min",         // 窗口计算时读
	"api_secret",             // 信封校验时读
	"swarm_group_keys",       // swarm 鉴权每次读
	"max_devices",            // 注册时读
	"metrics_enabled",        // 采样时读
	"metrics_interval_min",   // 采样时读
	"metrics_max",            // 采样时读
	"credit_same_ip",         // credit 记账时读
	"upload_reset_days",      // 周期滚动时读（保存路径还重置锚点）
	"memory_cleanup_enabled", // 清理协程每轮读
	"memory_cleanup_hours",   // 同上
	"event_max",              // 保存路径显式 events.SetMax
	"admin_password",         // 登录时读哈希
	"enforce_group_exist",    // 准入判定时读
	"group_create_key",       // 建群时读
	"trusted_proxies",        // clientIP 每次读
}

// restartConfigFields 需要重启才生效的字段。
//
// 判据：该字段只在启动路径被读取一次（监听端口、TLS 证书、数据库路径、
// 注册表容量、观测端口、第二 IP）。
var restartConfigFields = []string{
	"port",             // net.ListenUDP 只做一次
	"web_port",         // http.Server.Addr 建一次
	"web_enabled",      // 是否挂载路由在启动时决定
	"tls_cert",         // loadTLSConfig 建一次
	"tls_key",          // 同上
	"group_db",         // SQLite 打开一次
	"tcp_observe",      // 观测监听起一次
	"ip2",              // 第二 IP 绑定一次
	"swarm_max_files",  // 注册表容量建表时固定
	"swarm_max_chunks", // 同上
}

// applyReport 计算本次保存的效果。
//
// old 是保存前的配置，cur 是保存后的。只有**实际变化**的字段才进报告：
// 什么都没改时不该提示"这些需要重启"。
func applyReport(old, cur *FileConfig) configApplyReport {
	changed := changedConfigFields(old, cur)

	var applied, needRestart []string
	hot := make(map[string]bool, len(hotConfigFields))
	for _, f := range hotConfigFields {
		hot[f] = true
	}
	restart := make(map[string]bool, len(restartConfigFields))
	for _, f := range restartConfigFields {
		restart[f] = true
	}
	for _, f := range changed {
		switch {
		case hot[f]:
			applied = append(applied, f)
		case restart[f]:
			needRestart = append(needRestart, f)
		}
	}
	return configApplyReport{
		Applied:     applied,
		NeedRestart: needRestart,
		Groups: []configFieldGroup{
			{
				Label: "保存后立即生效",
				Fields: []string{
					"min_api_version", "min_ver_msg", "sig_secure", "sig_replay",
					"sig_replay_min", "api_secret", "swarm_group_keys",
					"max_devices", "metrics_enabled", "metrics_interval_min",
					"metrics_max", "credit_same_ip", "upload_reset_days",
					"memory_cleanup_enabled", "memory_cleanup_hours", "event_max",
					"admin_password", "enforce_group_exist", "group_create_key",
					"trusted_proxies",
				},
			},
			{
				Label: "需要重启才生效",
				Fields: []string{
					"port", "web_port", "web_enabled", "tls_cert", "tls_key",
					"group_db", "tcp_observe", "ip2",
					"swarm_max_files", "swarm_max_chunks",
				},
			},
		},
	}
}

// changedConfigFields 返回 old 与 cur 之间实际变化的字段（json tag 名）。
//
// 用反射而不是逐字段手写：手写会随字段增加而腐烂，而反射自动覆盖新字段。
// 只比较**导出且带 json tag** 的字段（`EnforceGroupExistExplicit` 是
// `json:"-"`，它记录"是否显式配置过"，不是用户可见的配置值，不参与比较）。
func changedConfigFields(old, cur *FileConfig) []string {
	if old == nil || cur == nil {
		return nil
	}
	var out []string
	ov := reflect.ValueOf(old).Elem()
	cv := reflect.ValueOf(cur).Elem()
	t := ov.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name == "" {
			continue
		}
		if !reflect.DeepEqual(ov.Field(i).Interface(), cv.Field(i).Interface()) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// knownConfigFields 返回 FileConfig 里所有可配置字段的 json tag 名。
// 供测试比对"每个字段都在 hot/restart 表里登记过"。
func knownConfigFields() []string {
	t := reflect.TypeOf(FileConfig{})
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name != "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
