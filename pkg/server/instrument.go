package server

import (
	"net/http"
	"time"
)

// slowRequestThreshold 超过这个耗时的请求会被记录。
//
// 取值依据：管理台正常端点都是内存读，通常 <10ms；/api/devices、/api/swarm/files
// 这类 O(设备数/清单数) 端点在设备很多时才可能变慢。/healthz 与 tracker 也有各自的
// 高频轮询。1s 足以把"真正有问题"和"正常抖动"分开，又不会在设备数上千时被刷屏。
const slowRequestThreshold = time.Second

// statusRecorder 记录响应状态码与写出字节数（不改变响应语义）。
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.status = http.StatusOK
		r.wrote = true
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

// Flush 透传（SSE/流式响应需要）。
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// instrument 请求级耗时与状态码观测。
//
// 目的：管理台有若干 O(设备数/清单数) 端点，设备或清单多时会变慢，但此前
// **完全没有**请求耗时数据——只能靠猜。这里只做观测，不改变任何响应行为。
//
// 记录策略：
//   - 慢请求（> slowRequestThreshold）一律记录，含方法/路径/状态/耗时；
//   - 5xx 一律记录（客户端拿到错误，运维需要知道）；
//   - 其余不记录（避免高频轮询把日志刷爆：/healthz 可能每秒多次）。
func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		elapsed := time.Since(start)

		slow := elapsed >= slowRequestThreshold
		serverErr := rec.status >= 500
		if !slow && !serverErr {
			return
		}
		// 路径不含查询串：避免把 token/file_key 写进日志
		s.logf("HTTP %s %s -> %d（%s, %d 字节）",
			r.Method, r.URL.Path, rec.status, elapsed.Round(time.Millisecond), rec.bytes)
	})
}
