package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"p2p/pkg/server"
)

func TestSwarmCreditUpdatesDeviceUpload(t *testing.T) {
	udpPort := int(27000 + atomic.AddInt32(&testPortCounter, 1)*4)
	webPort := udpPort + 2
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := map[string]any{
		"port": udpPort, "web_port": webPort, "web_enabled": true, "enforce_group_exist": false,
		"upload_reset": "none", "upload_reset_days": 0, "credit_same_ip": true,
	}
	cfgBytes, _ := json.Marshal(cfg)
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int, 1)
	inst := make(chan *server.Server, 1)
	go func() {
		_ = server.Run(server.Config{
			Instance: func(s *server.Server) { inst <- s }, Port: udpPort, ConfigPath: cfgPath, Ready: func(p int) { ready <- p }, Logf: func(string, ...any) {}})
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("server start timeout")
	}
	t.Cleanup(func() {
		select {
		case s := <-inst:
			s.Close() // 释放 SQLite 等资源，否则 Windows 上 TempDir 无法清理
		case <-time.After(time.Second):
		}
	})

	data := make([]byte, 600*1024)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	var httpDown atomic.Bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if httpDown.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		http.ServeContent(w, r, "credit.bin", time.Now(), bytes.NewReader(data))
	}))
	defer source.Close()

	seed, err := StartNode(Config{
		Server:     fmt.Sprintf("127.0.0.1:%d", udpPort),
		TrackerURL: fmt.Sprintf("http://127.0.0.1:%d", webPort),
		Name:       "credit-seed", DownloadDir: t.TempDir(), Logf: func(string, ...any) {},
		LocalPort: nextNodePort(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Close()
	src := filepath.Join(t.TempDir(), "credit.bin")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := seed.ShareFile(source.URL+"/credit.bin", "credit-group", src); err != nil {
		t.Fatal(err)
	}

	leech, err := StartNode(Config{
		Server:     fmt.Sprintf("127.0.0.1:%d", udpPort),
		TrackerURL: fmt.Sprintf("http://127.0.0.1:%d", webPort),
		Name:       "credit-leech", DownloadDir: t.TempDir(), Logf: func(string, ...any) {},
		LocalPort: nextNodePort(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leech.Close()
	httpDown.Store(true)
	out := filepath.Join(t.TempDir(), "out.bin")
	task := &DownloadTask{URL: source.URL + "/credit.bin", GroupKey: "credit-group", SHA256: sumHex, OutputPath: out}
	// 进度回调由多个下载 worker 并发触发：读取需持锁（race 安全）
	var progMu sync.Mutex
	var progress DownloadProgress
	task.OnProgress = func(p DownloadProgress) {
		progMu.Lock()
		progress = p
		progMu.Unlock()
	}
	if err := leech.DownloadFile(task); err != nil {
		t.Fatalf("P2P download: %v", err)
	}
	progMu.Lock()
	gotP2P, gotHTTP := progress.P2PChunks, progress.HTTPChunks
	progMu.Unlock()
	if gotP2P == 0 || gotHTTP != 0 {
		t.Fatalf("expected all P2P chunks, got p2p=%d http=%d", gotP2P, gotHTTP)
	}

	var group struct {
		Devices []struct {
			ID       uint32 `json:"id"`
			Uploaded uint64 `json:"uploaded"`
		} `json:"devices"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/group?qz=credit-group&page=1&size=100", webPort))
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&group)
			resp.Body.Close()
			for _, d := range group.Devices {
				if d.ID == seed.ID() && d.Uploaded >= uint64(len(data)) {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("seed device upload not updated: %+v", group.Devices)
}
