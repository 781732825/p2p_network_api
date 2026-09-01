package swarm

import (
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
	fired := 0
	tk.OnComplete = func(error) { fired++ }
	tk.setState("running", nil)
	if fired != 0 {
		t.Fatal("OnComplete fired on non-terminal state")
	}
	tk.setState("error", errCancelled)
	time.Sleep(50 * time.Millisecond) // OnComplete 为异步触发
	if fired != 1 || tk.Err() != errCancelled {
		t.Fatal("terminal OnComplete not fired")
	}
	tk.Cancel() // 已结束，不应重复触发
	if fired != 1 {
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
