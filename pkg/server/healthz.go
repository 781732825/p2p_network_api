package server

import (
	"encoding/json"
	"net/http"
	"runtime"
	"time"

	"p2p/pkg/buildinfo"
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

	body := map[string]any{
		"ok":         true,
		"status":     "up",
		"run_id":     s.runID,
		"uptime_sec": uptime,
		"go_version": runtime.Version(),
	}
	body["version"] = buildinfo.Version
	if buildinfo.Commit != "" {
		body["commit"] = buildinfo.Commit
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}
