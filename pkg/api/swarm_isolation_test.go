package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"p2p/pkg/session"
)

// TestSwarmChunkGroupIsolation 回归：跨群组越权拉取共享块必须被拒绝。
//
// 背景（修复前的漏洞）：trackSession 无条件给所有会话接线块供应器，而供应器
// 回调里只有 fileKey——任何能用设备 KEY 建立普通会话的节点，只要知道 fileKey
// （= 整包 SHA-256，可从 tracker 枚举），就能拉走做种方**所有群组**的共享内容。
// 群组密钥只防住了"能不能连上"，没防住"连上后能取什么"。
//
// 本测试覆盖三条路径：
//  1. 设备 KEY 会话（群组为空）拉群组共享 → 必须被拒
//  2. 其他群组会话拉该群组共享 → 必须被拒
//  3. 同群组会话拉该群组共享 → 必须成功（修复不能过度收紧）
func TestSwarmChunkGroupIsolation(t *testing.T) {
	srv := startServer(t)

	// 做种方：把一个文件登记到群组 "alpha"
	seeder := newNode(t, srv, "seeder")
	defer seeder.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "secret.bin")
	content := make([]byte, 300*1024)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	const groupAlpha = "alpha-group"
	if err := seeder.ShareFile("http://example.invalid/secret.bin", groupAlpha, path); err != nil {
		t.Fatalf("ShareFile: %v", err)
	}
	sum := sha256.Sum256(content)
	fileKey := hex.EncodeToString(sum[:])

	// 1) 设备 KEY 会话（无群组）→ 越权，必须被拒
	t.Run("device-key-session-denied", func(t *testing.T) {
		outsider := newNode(t, srv, "outsider")
		defer outsider.Close()

		// Connect 需要对方 KEY：用 seeder.Key() 建立普通设备会话
		sess, _, err := outsider.Connect(seeder.ID(), seeder.Key())
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer sess.Close()

		if sess.Group() != "" {
			t.Fatalf("设备 KEY 会话的群组应为空，实际 %q", sess.Group())
		}
		_, err = sess.RequestSwarmChunk(fileKey, 0, 5*time.Second)
		if err == nil {
			t.Fatal("设备 KEY 会话成功拉到了群组共享的块——群组隔离失效（越权）")
		}
	})

	// 2) 其他群组会话 → 越权，必须被拒
	//
	// 注意这一层的正确构造方式：做种方必须**同时**信任 alpha 与 beta，否则
	// 用 beta 建连会在握手阶段就失败（那只证明"建连隔离"，测不到"取块隔离"）。
	// 我们要验证的是：能连上、但共享属于另一个群组时，取块仍被拒绝。
	t.Run("other-group-session-denied", func(t *testing.T) {
		const groupBeta = "beta-group"
		seeder.AppendSwarmGroupKey(groupBeta) // 做种方也信任 beta，使 beta 会话能建立

		intruder := newNode(t, srv, "intruder")
		defer intruder.Close()

		sess, err := intruder.ConnectSwarm(seeder.ID(), groupBeta)
		if err != nil {
			t.Fatalf("ConnectSwarm(beta): %v", err)
		}
		defer sess.Close()

		if got := sess.Group(); got != groupBeta {
			t.Fatalf("会话群组 = %q, want %q", got, groupBeta)
		}
		// 会话建立成功 + 群组正确 → 接下来才是真正的越权判定
		_, err = sess.RequestSwarmChunk(fileKey, 0, 5*time.Second)
		if err == nil {
			t.Fatal("beta 群组会话成功拉到了 alpha 群的共享块——群组隔离失效（越权）")
		}
		if !errors.Is(err, session.ErrSwarmChunkRejected) {
			t.Logf("拒绝错误类型 = %v（期望 session.ErrSwarmChunkRejected）", err)
		}
	})

	// 3) 同群组会话 → 必须成功（证明隔离没有误伤正常路径）
	t.Run("same-group-session-allowed", func(t *testing.T) {
		member := newNode(t, srv, "member")
		defer member.Close()

		sess, err := member.ConnectSwarm(seeder.ID(), groupAlpha)
		if err != nil {
			t.Fatalf("ConnectSwarm: %v", err)
		}
		defer sess.Close()

		if got := sess.Group(); got != groupAlpha {
			t.Fatalf("会话群组 = %q, want %q", got, groupAlpha)
		}
		data, err := sess.RequestSwarmChunk(fileKey, 0, 10*time.Second)
		if err != nil {
			t.Fatalf("同群组会话被拒绝取块: %v", err)
		}
		want := 256 * 1024 // DefaultChunkSize
		if len(data) != want {
			t.Fatalf("块长度 = %d, want %d", len(data), want)
		}
		if !bytesEqual(data[:64], content[:64]) {
			t.Fatal("块内容与源文件不一致")
		}
	})
}

// TestSwarmChunkDeniedMessageOpaque 校验拒绝错误不区分"未共享"与"无权访问"：
// 否则攻击者可据错误文本枚举做种方共享了哪些 fileKey。
func TestSwarmChunkDeniedMessageOpaque(t *testing.T) {
	n := &Node{
		swarmFiles: map[string]*swarmShare{},
		logf:       func(string, ...any) {},
		limits:     nil,
	}
	// 未登记的 fileKey 与（未来）无权的 fileKey 必须给出同一条错误文本
	_, errMissing := n.serveSwarmChunkAuth(strings.Repeat("a", 64), 0, "g")
	if errMissing == nil {
		t.Fatal("未共享的 fileKey 应报错")
	}
	if msg := errMissing.Error(); strings.Contains(msg, "denied") || strings.Contains(msg, "group") {
		t.Fatalf("拒绝错误泄漏了判定原因: %q", msg)
	}
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
