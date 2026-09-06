package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"p2p/pkg/natdisco"
	"p2p/pkg/secure"
)

// TestIdentityFresh 每次启动获得全新 ID/KEY（一次性临时身份），且导出 blob 内容一致。
func TestIdentityFresh(t *testing.T) {
	srv := startServer(t)
	a := newNode(t, srv, "id-a")
	defer a.Close()
	b := newNode(t, srv, "id-b")
	defer b.Close()

	if a.ID() == 0 || b.ID() == 0 {
		t.Fatal("zero ID")
	}
	if a.ID() == b.ID() {
		t.Fatalf("duplicate ID %d across fresh nodes", a.ID())
	}
	if a.Key() == "" || b.Key() == "" {
		t.Fatal("empty KEY")
	}

	var st nodeState
	if err := json.Unmarshal(a.ExportIdentity(), &st); err != nil {
		t.Fatalf("export blob: %v", err)
	}
	if st.ID != a.ID() || st.Key != a.Key() {
		t.Fatal("export blob mismatch")
	}
}

// TestIdentityNoFile 库模式不在磁盘生成任何状态文件。
func TestIdentityNoFile(t *testing.T) {
	dir := t.TempDir()
	cwd, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(cwd)

	n, err := StartNode(Config{Server: startServer(t), LocalPort: nextNodePort(), Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".state") || e.Name() == "config.json" {
			t.Fatalf("unexpected file created: %s", e.Name())
		}
	}
}

// TestKeyLength KEY 长度可配（4~8）且字符集合规。
func TestKeyLength(t *testing.T) {
	for _, n := range []int{4, 6, 8, 2, 99} {
		k := secure.GenerateKey(n)
		want := n
		if want < 4 {
			want = 4
		}
		if want > 8 {
			want = 8
		}
		if len(k) != want {
			t.Fatalf("len(%d) = %d", n, len(k))
		}
	}
}

// TestV6Candidates 候选地址包含 IPv6（回环/本机 v6），且按优先级排序。
func TestV6Candidates(t *testing.T) {
	cands := natdisco.LocalCandidates(12345)
	hasV6Loopback, hasV4Loopback := false, false
	var lastPri int
	for _, c := range cands {
		pri := natdisco.CandPriority(c.IP)
		if pri < lastPri {
			t.Fatalf("candidates not sorted by priority")
		}
		lastPri = pri
		if c.IP.To4() == nil && c.IP.IsLoopback() {
			hasV6Loopback = true
		}
		if c.IP.To4() != nil && c.IP.IsLoopback() {
			hasV4Loopback = true
		}
	}
	if !hasV4Loopback {
		t.Fatal("missing v4 loopback candidate")
	}
	if !hasV6Loopback {
		t.Fatal("missing v6 loopback candidate")
	}
}
