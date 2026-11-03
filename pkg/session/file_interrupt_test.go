package session

import (
	"strings"
	"testing"
	"time"
)

// TestSendFileInterruptedBySessionClose 传输中途会话关闭：发送端必须收到
// 失败结果（不是永久挂起），且通道被回收。
//
// sendFileLoop 里 `case <-s.closed: finish(false, "session closed")` 这条
// 分支此前完全没有测试——它是最容易被改坏的一条（协程与 channel 的生命周期）。
func TestSendFileInterruptedBySessionClose(t *testing.T) {
	params := defaultTestParams(t)
	send, recv := newTestPair(t, params)

	// 足够大，保证关闭时传输尚未结束
	content := chunkedPayload(4 * 1024 * 1024)
	src := mustWriteFile(t, t.TempDir(), "big.bin", content)

	sendDone := make(chan FileResult, 1)
	send.OnFileDone(func(r FileResult) { t.Logf("send OnFileDone: %+v", r); sendDone <- r })

	ch, err := send.SendFile(src)
	if err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	if ch == 0 {
		t.Fatal("通道 0 不该用于文件")
	}
	// 接收端回调必须注册，否则发送方永远收不到 CtrlDone，
	// 只能等到 pendingResult 的 5 分钟超时。
	recvDone := make(chan FileResult, 1)
	recv.OnFileDone(func(r FileResult) { t.Logf("recv OnFileDone: %+v", r); recvDone <- r })

	// 等数据真的开始流动（协商完成、fileSend 已登记），再关闭。
	// 否则可能在 prepFail 路径上关闭——那时 UnfinishedFiles 为空是
	// **正确行为**，测试却会误判成"续传失效"（-race 下确实偶发过）。
	//
	// 注意不能关接收端：sendFileLoop 等的是本端 s.closed，对端消失只会
	// 让它一直等到 pendingResult 超时（5 分钟起，按文件大小伸缩）。
	// 那个超时是被设计出来的，不适合在单测里验证。
	waitTransferStarted(t, recv)
	t.Log("closing send session")
	send.Close()
	t.Log("closed")

	r := waitFileDone(t, sendDone, 10*time.Second)
	if r.OK {
		t.Fatal("会话关闭后发送不该报成功")
	}
	if r.Err == "" {
		t.Error("失败结果必须带原因")
	}

	// 中断的文件**故意保留**在 sendFiles 里：api 层的自动重连会在会话
	// 关闭后调用 UnfinishedFiles() 决定续传谁（api.go:1196）。删掉会让
	// "断线自动续传"整体失效。这里验证它确实被记录下来。
	got := send.UnfinishedFiles()
	if len(got) != 1 {
		t.Fatalf("中断文件应保留 1 条供续传，实际 %d 条: %v", len(got), got)
	}
	if !strings.HasSuffix(got[0], "big.bin") {
		t.Errorf("续传清单里的路径 = %q", got[0])
	}
}

// TestUnfinishedFilesTracksInterrupted 被中断的文件必须留在 UnfinishedFiles
// 里供自动续传，已完成的必须移出。
func TestUnfinishedFilesTracksInterrupted(t *testing.T) {
	params := defaultTestParams(t)
	send, recv := newTestPair(t, params)

	if got := send.UnfinishedFiles(); len(got) != 0 {
		t.Fatalf("新会话不该有未完成文件: %v", got)
	}

	// 先跑完一个正常文件，确认成功的不进 UnfinishedFiles
	small := mustWriteFile(t, t.TempDir(), "ok.bin", chunkedPayload(4096))
	done := make(chan FileResult, 2)
	recv.OnFileDone(func(r FileResult) { done <- r })
	send.OnFileDone(func(r FileResult) { done <- r })
	if _, err := send.SendFile(small); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	// 等两端的完成回调（接收端 + 发送端）
	for i := 0; i < 2; i++ {
		select {
		case r := <-done:
			if !r.OK {
				t.Fatalf("小文件传输失败: %s", r.Err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("小文件完成回调超时")
		}
	}
	if got := send.UnfinishedFiles(); len(got) != 0 {
		t.Fatalf("成功的文件不该进 UnfinishedFiles: %v", got)
	}

	// 再跑一个大文件并在中途关闭发送端（同上：必须关本端才会触发 finish(false)）
	big := mustWriteFile(t, t.TempDir(), "interrupted.bin", chunkedPayload(8*1024*1024))
	if _, err := send.SendFile(big); err != nil {
		t.Fatalf("SendFile(big): %v", err)
	}
	waitTransferStarted(t, recv)
	send.Close()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if len(send.UnfinishedFiles()) == 1 {
			// 已记录中断（含路径），供重连后自动续传
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("中断后未记录到 UnfinishedFiles（自动续传会失效）")
}

// TestSendFileProgressMonotonic 进度回调必须单调递增且不超过总大小。
// progress() 此前 0% 覆盖。
func TestSendFileProgressMonotonic(t *testing.T) {
	params := defaultTestParams(t)
	send, recv := newTestPair(t, params)

	const size = 2 * 1024 * 1024
	content := chunkedPayload(size)
	src := mustWriteFile(t, t.TempDir(), "progress.bin", content)

	var samples []FileProgress
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	send.OnFileProgress(func(p FileProgress) {
		<-mu
		samples = append(samples, p)
		mu <- struct{}{}
	})

	done := make(chan FileResult, 2)
	recv.OnFileDone(func(r FileResult) { done <- r })
	send.OnFileDone(func(r FileResult) { done <- r })

	if _, err := send.SendFile(src); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	for i := 0; i < 2; i++ {
		select {
		case r := <-done:
			if !r.OK {
				t.Fatalf("传输失败: %s", r.Err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("完成回调超时")
		}
	}

	<-mu
	if len(samples) == 0 {
		t.Fatal("没有收到任何进度回调")
	}
	var prev int64 = -1
	for i, p := range samples {
		if p.Total != int64(size) {
			t.Errorf("第 %d 条进度 Total = %d, want %d", i, p.Total, size)
		}
		if p.Done < prev {
			t.Errorf("第 %d 条进度倒退: %d -> %d", i, prev, p.Done)
		}
		if p.Done > int64(size) {
			t.Errorf("第 %d 条进度超出总大小: %d > %d", i, p.Done, size)
		}
		if p.Speed < 0 {
			t.Errorf("第 %d 条进度速度为负: %f", i, p.Speed)
		}
		if p.Name != "progress.bin" {
			t.Errorf("第 %d 条进度文件名 = %q", i, p.Name)
		}
		prev = p.Done
	}
	if last := samples[len(samples)-1]; last.Done != int64(size) {
		t.Errorf("最后一条进度 Done = %d, want %d", last.Done, size)
	}
}

// TestSendFileRateLimitApplied 限速钩子必须按分块被调用，且累计字节等于文件大小。
// sendFileLoop 里 `if s.p.RateLimit != nil { s.p.RateLimit(true, n) }` 这条
// 分支此前无测试。
func TestSendFileRateLimitApplied(t *testing.T) {
	params := defaultTestParams(t)
	// 注意：两端共用同一个 Params，接收端也会调用本钩子（upload=false）。
	// 这里只统计发送方向，同时验证接收端确实传了 false。
	var upTotal int64
	var upCalls, downCalls int
	params.RateLimit = func(upload bool, n int) {
		if upload {
			upTotal += int64(n)
			upCalls++
		} else {
			downCalls++
		}
	}
	send, recv := newTestPair(t, params)

	const size = 512 * 1024
	src := mustWriteFile(t, t.TempDir(), "limited.bin", chunkedPayload(size))

	done := make(chan FileResult, 2)
	recv.OnFileDone(func(r FileResult) { done <- r })
	send.OnFileDone(func(r FileResult) { done <- r })

	if _, err := send.SendFile(src); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	for i := 0; i < 2; i++ {
		select {
		case r := <-done:
			if !r.OK {
				t.Fatalf("传输失败: %s", r.Err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("完成回调超时")
		}
	}

	if upCalls == 0 {
		t.Fatal("发送方向限速钩子一次都没被调用")
	}
	if upTotal != int64(size) {
		t.Errorf("发送方向累计字节 = %d, want %d", upTotal, size)
	}
	if downCalls == 0 {
		t.Error("接收方向也应调用限速钩子（upload=false）")
	}
}

// TestSendFileEmptyFile 空文件必须能正常传完（不卡在读循环的 EOF 边界）。
func TestSendFileEmptyFile(t *testing.T) {
	params := defaultTestParams(t)
	send, recv := newTestPair(t, params)

	src := mustWriteFile(t, t.TempDir(), "empty.bin", nil)

	done := make(chan FileResult, 2)
	recv.OnFileDone(func(r FileResult) { done <- r })
	send.OnFileDone(func(r FileResult) { done <- r })

	if _, err := send.SendFile(src); err != nil {
		t.Fatalf("SendFile(空文件): %v", err)
	}
	for i := 0; i < 2; i++ {
		select {
		case r := <-done:
			if !r.OK {
				t.Fatalf("空文件传输失败: %s", r.Err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("空文件完成回调超时")
		}
	}
}

// TestSendFileGroupSessionRejected 群组会话不能传文件（免设备 KEY 的会话
// 只有块通道权限）。这条闸门在 SendFile 入口，此前靠 e2e 间接覆盖。
func TestSendFileGroupSessionRejected(t *testing.T) {
	s := &Session{}
	s.group.Store("some-group")
	_, err := s.SendFile("/etc/hosts")
	if err == nil {
		t.Fatal("群组会话调 SendFile 应被拒绝")
	}
	if !strings.Contains(err.Error(), "群组") {
		t.Errorf("错误信息应说明群组会话限制，实际: %v", err)
	}
}
