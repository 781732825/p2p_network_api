package swarm

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadTaskLifecycle(t *testing.T) {
	tk := &DownloadTask{URL: "http://x/f.bin"}
	if tk.State() != "" || tk.Err() != nil {
		t.Fatal("fresh task should be idle")
	}
	tk.SetProgress(DownloadProgress{ChunkDone: 2, ChunkTotal: 10, P2PChunks: 1, HTTPChunks: 1})
	if p := tk.Progress(); p.ChunkDone != 2 || p.P2PChunks != 1 {
		t.Fatal("progress writeback broken")
	}
	tk.setState("running", nil)
	if tk.State() != "running" {
		t.Fatal("state not set")
	}
	// running 非终态：不得触发 OnComplete（曾因误触发产生虚假"完成"）
	// 回调在独立 goroutine 触发：计数用原子变量，等待用轮询而非裸 sleep（race 安全）
	var fired atomic.Int32
	tk.OnComplete = func(error) { fired.Add(1) }
	tk.setState("running", nil)
	if fired.Load() != 0 {
		t.Fatal("OnComplete fired on non-terminal state")
	}
	tk.setState("error", errCancelled)
	deadline := time.Now().Add(2 * time.Second)
	for fired.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if fired.Load() != 1 || tk.Err() != errCancelled {
		t.Fatal("terminal OnComplete not fired")
	}
	tk.Cancel() // 已结束，不应重复触发
	if fired.Load() != 1 {
		t.Fatal("OnComplete fired twice")
	}
}

var errCancelled = errTest{}

type errTest struct{}

func (errTest) Error() string { return "test" }

func TestDownloadCancelStopsWorker(t *testing.T) {
	// Cancel 后 Run 应快速返回 cancelled（用一个无 HTTP 源、无 peer 的任务）
	tk := &DownloadTask{URL: "http://127.0.0.1:1/nope.bin", OutputPath: tempOut(t)}
	tk.Cancel()
	done := make(chan error, 1)
	go func() { done <- DownloadFile(tk, 1, nil) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop download")
	}
}

func tempOut(t *testing.T) string {
	t.Helper()
	return t.TempDir() + "/out.bin"
}

// TestDownloadFileInvalidSHA 回归：短/非十六进制 SHA256 必须被入口拒绝而非
// 在展示层 [:12] 切片处 panic（外部输入可触发进程级崩溃）。
func TestDownloadFileInvalidSHA(t *testing.T) {
	for _, bad := range []string{"abc", "", "z" + strings.Repeat("z", 63), "0123456789abcdef0123456789ABCDEF0123456789abcdef0123456789abcde"} {
		if bad == "" {
			continue // 空走 URL 必填校验，另测
		}
		task := &DownloadTask{SHA256: bad, OutputPath: filepath.Join(t.TempDir(), "x.bin")}
		err := DownloadFile(task, 1, nil)
		if err == nil {
			t.Fatalf("SHA256=%q 应被拒绝", bad)
		}
		if task.state != "error" {
			t.Fatalf("task.state=%q, want error", task.state)
		}
	}
	// 空且无 URL：另一类错误
	task := &DownloadTask{OutputPath: filepath.Join(t.TempDir(), "x.bin")}
	if err := DownloadFile(task, 1, nil); err == nil {
		t.Fatal("空 SHA + 空 URL 应报错")
	}
}
