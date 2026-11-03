package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSendFileHappyPath 发送一个多分片文件，验证：
// 接收端落盘内容 + 发送端 SendFile 返回的通道号 + 双端 OnFileDone 都成功。
//
// 此前 SendFile/sendFileSession/sendFileLoop/readFile/progress 在包内都是
// 0% 覆盖，只有 pkg/api 的 e2e 间接跑到；e2e 只证明"一切正常时能通"，
// 取消、中断、超时这些分支完全没人测。
func TestSendFileHappyPath(t *testing.T) {
	params := defaultTestParams(t)
	send, recv := newTestPair(t, params)

	// 文件大小跨多个 chunk（fileChunkSize 通常远小于 1MB）
	content := chunkedPayload(300 * 1024)
	src := mustWriteFile(t, t.TempDir(), "payload.bin", content)

	gotDone := make(chan FileResult, 1)
	recv.OnFileDone(func(r FileResult) { gotDone <- r })

	sendDone := make(chan FileResult, 1)
	send.OnFileDone(func(r FileResult) { sendDone <- r })

	ch, err := send.SendFile(src)
	if err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	if ch == 0 {
		t.Fatal("SendFile 返回通道 0（控制通道），文件必须用独立通道")
	}

	rr := waitFileDone(t, gotDone, 30*time.Second)
	if !rr.OK {
		t.Fatalf("接收端 OnFileDone 失败: %s", rr.Err)
	}
	if rr.Name != "payload.bin" {
		t.Errorf("接收端文件名 = %q, want payload.bin", rr.Name)
	}

	sres := waitFileDone(t, sendDone, 30*time.Second)
	if !sres.OK {
		t.Fatalf("发送端 OnFileDone 失败: %s", sres.Err)
	}
	if sres.FileID != ch {
		t.Errorf("发送端 FileID = %d, want %d", sres.FileID, ch)
	}

	// 落盘内容必须与源一致（这是端到端正确性的唯一硬指标）
	dst := filepath.Join(params.DownloadDir, "payload.bin")
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("读取接收文件: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("接收内容不一致: got %d 字节, want %d 字节", len(got), len(content))
	}

	// SHA-256 必须匹配（接收端自己算并比对过，这里再独立算一次）
	sum := sha256.Sum256(got)
	if hex.EncodeToString(sum[:]) != hex.EncodeToString(sha256Sum(content)) {
		t.Error("接收内容 SHA-256 与源不一致")
	}
}

func sha256Sum(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// TestSendFileRejectsNonRegular 文件不存在 / 是目录 / 群组会话都必须被拒，
// 且不消耗文件通道。
func TestSendFileRejectsNonRegular(t *testing.T) {
	params := defaultTestParams(t)
	send, _ := newTestPair(t, params)

	if _, err := send.SendFile(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Error("不存在的文件应报错")
	}

	dir := t.TempDir()
	if _, err := send.SendFile(dir); err == nil {
		t.Error("目录应被拒绝")
	}

	// 三个失败都不应留下已分配的通道
	send.fmu.Lock()
	leaked := len(send.sendFiles)
	send.fmu.Unlock()
	if leaked != 0 {
		t.Errorf("失败路径泄漏了 %d 个文件通道", leaked)
	}
}

// TestSendFileSessionClosed 会话已关闭时 SendFile 必须立即失败，
// 且不留下通道与文件句柄。
func TestSendFileSessionClosed(t *testing.T) {
	params := defaultTestParams(t)
	send, _ := newTestPair(t, params)

	src := mustWriteFile(t, t.TempDir(), "after-close.bin", chunkedPayload(1024))
	send.Close()

	if _, err := send.SendFile(src); err == nil {
		t.Fatal("会话关闭后 SendFile 应失败")
	}
	send.fmu.Lock()
	leaked := len(send.sendFiles)
	send.fmu.Unlock()
	if leaked != 0 {
		t.Errorf("关闭路径泄漏了 %d 个文件通道", leaked)
	}
}

// TestSendFileChannelExhaustion 通道耗尽时必须返回错误而不是 panic 或阻塞。
// 上限由 maxConnsPerSession 决定（64），这里直接占满再试。
func TestSendFileChannelExhaustion(t *testing.T) {
	params := defaultTestParams(t)
	send, _ := newTestPair(t, params)
	requireChannelCap(t, send, 64)

	// 上限由 getConn 执行（allocChannel 只发号、不检查容量）：
	// 用 getConn 真的建满 maxConnsPerSession 个连接，之后必须拒绝新通道。
	// 控制通道（0）已占用一个名额，所以还能建 maxConnsPerSession()-1 个。
	send.connsMu.Lock()
	base := len(send.conns)
	send.connsMu.Unlock()
	room := maxConnsPerSession() - base
	if room <= 0 {
		t.Fatalf("控制通道已占满配额: conns=%d cap=%d", base, maxConnsPerSession())
	}
	held := make([]uint16, 0, room)
	for i := 0; i < room; i++ {
		ch, err := send.allocChannel()
		if err != nil {
			t.Fatalf("第 %d 次 allocChannel 失败: %v", i, err)
		}
		if send.getConn(ch) == nil {
			t.Fatalf("第 %d 个通道（%d）不该被拒", i, ch)
		}
		held = append(held, ch)
	}

	// 满了之后再要一个新通道，getConn 必须返回 nil
	extra, err := send.allocChannel()
	if err != nil {
		t.Fatalf("allocChannel 不该失败（它不检查容量）: %v", err)
	}
	if send.getConn(extra) != nil {
		t.Fatal("通道数已满时 getConn 应返回 nil")
	}

	// SendFile 走同一路径，必须报"通道数已达上限"而不是 panic
	src := mustWriteFile(t, t.TempDir(), "no-channel.bin", chunkedPayload(64))
	_, sendErr := send.SendFile(src)
	if sendErr == nil {
		t.Fatal("通道耗尽后 SendFile 应失败")
	}
	if !strings.Contains(sendErr.Error(), "通道数已达上限") {
		t.Errorf("错误信息应指出上限而非会话关闭，实际: %v", sendErr)
	}

	for _, ch := range held {
		send.releaseFileChannel(ch)
	}
}
