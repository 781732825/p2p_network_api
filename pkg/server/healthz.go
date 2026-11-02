package server

import (
	"encoding/json"
	"net/http"
	"runtime"
	"time"

	"p2p/pkg/buildinfo"
	"p2p/pkg/wire"
)

// healthzHandler 健康检查端点（GET /healthz）。
//
// 设计约束：
//   - **无需鉴权**：为负载均衡 / k8s probe / 外部监控设计，不能要求 Token。
//   - **不泄漏敏感信息**：仅返回存活状态、运行时长与构建信息，不含设备数、
//     KEY、地址、配置等任何可能与业务相关的数据。
//   - **不阻塞**：不取管理台锁、不触发 GC、不做磁盘与网络 I/O，可高频轮询。
//   - **两个 mux 都挂**：管理台与 tracker-only 模式下都可用（后者更需要在
//     没有管理台时也能被探活）。
//
// 语义与 /api/overview 的区别：overview 是给人看的业务快照（需鉴权），
// healthz 只回答"进程是否还在正常服务 HTTP"。
func (s *Server) healthzHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	uptime := int64(0)
	startedAt := s.startedAt
	if s.lifetime != nil && !s.lifetime.startedAt.IsZero() {
		startedAt = s.lifetime.startedAt
	}
	if !startedAt.IsZero() {
		uptime = int64(time.Since(startedAt).Seconds())
	}

	// 群组存储状态：不做磁盘 I/O，只读已有的降级标志（Memory() 是纯内存读）。
	//
	// 为什么必须暴露：库损坏时服务器仍能正常处理信令，但群组数据不持久、
	// 准入临时 fail-open。这些是"需要人介入"的状态，而 healthz 是最常被
	// 监控系统消费的端点——只写日志等于没人知道。
	groupStorage, degraded := s.groupStorageState()
	body := map[string]any{
		"ok":            true,
		"status":        "up",
		"run_id":        s.runID,
		"uptime_sec":    uptime,
		"go_version":    runtime.Version(),
		"group_storage": groupStorage,
	}
	body["version"] = buildinfo.Version
	// proto 便于监控/运维确认"这套部署讲的是哪个协议版本"；
	// min_proto 是当前门槛（0 = 不限制），与 docs/03 的校验矩阵对应。
	body["proto"] = wire.ProtocolVersion
	body["min_proto"] = s.conf().MinAPIVer
	if buildinfo.Commit != "" {
		body["commit"] = buildinfo.Commit
	}
	if degraded {
		// 降级时进程仍"活着"，但不应被当作健康实例继续接流量。
		// 区分 liveness 与 readiness 的路由在下面处理。
		body["degraded"] = true
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	// liveness vs readiness 分离（用 ?ready=1 区分）：
	//
	//   - 默认（liveness）：库降级时仍返回 200。进程确实在正常服务信令，
	//     若这里返回 5xx，k8s 会反复重启一个"其实还能干活"的实例，
	//     而重启并不会修好坏掉的库文件——只会让群组数据从内存里也消失。
	//   - ?ready=1（readiness）：库降级返回 503，把实例摘出流量。
	//     这才是"不该让新请求进来"的正确表达。
	//
	// 不区分的话只有两种坏选择：要么 5xx（误杀+重启循环），要么 200（监控看不见）。
	status := http.StatusOK
	if degraded && r.URL.Query().Get("ready") != "" {
		status = http.StatusServiceUnavailable
		body["ok"] = false
		body["status"] = "degraded"
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// groupStorageState 报告群组库状态。返回 (状态字符串, 是否降级)。
//
// 语义：
//   - "ok"       ：磁盘库正常
//   - "degraded" ：磁盘库打不开，当前跑在内存库（重启丢群组，准入 fail-open）
//   - "unused"   ：群组功能未启用（无存储实例）
//
// 注意 groupStore() 会惰性打开库：healthz 被高频轮询，不能在这里触发打开
// （那会在 healthz 路径上做磁盘 I/O，违反本端点的"不阻塞"约束）。
// 所以只读已经存在的实例。
func (s *Server) groupStorageState() (string, bool) {
	s.groupStoreMu.RLock()
	st := s.groupDB
	s.groupStoreMu.RUnlock()
	if st == nil {
		return "unused", false
	}
	if st.Memory() {
		return "degraded", true
	}
	return "ok", false
}
