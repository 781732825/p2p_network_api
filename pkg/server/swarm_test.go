package server

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSwarmRegisterAndPeers(t *testing.T) {
	sr := newSwarmRegistry()

	m := swarmManifestJSON{
		FileKey: "abc123", URL: "http://example.com/f.bin",
		Size: 1024, ChunkSize: 256,
		ChunkHashes: []string{"hash0", "hash1", "hash2", "hash3"},
	}
	sr.registerManifestErr(m, "test-group")
	// 单调取大语义：重复公告同一累计值不得累加（曾因 += 导致 ↓GB 天文数字）
	sr.announce("abc123", 1000, "1.1.1.1", []byte{0x03}, 0, 512, 2, 1)
	sr.announce("abc123", 1000, "1.1.1.1", []byte{0x03}, 0, 512, 2, 1)
	sr.announce("abc123", 1000, "1.1.1.1", []byte{0x03}, 300, 600, 3, 1)
	sr.announce("abc123", 1000, "1.1.1.1", []byte{0x03}, 100, 200, 1, 0) // 回退公告不得回退计数
	sr.announce("abc123", 2000, "2.2.2.2", []byte{0x0C}, 0, 768, 0, 3)

	sf, ok := sr.getPeers("abc123")
	if !ok {
		t.Fatal("swarm not found")
	}
	if len(sf.Peers) != 2 {
		t.Fatalf("expected 2 peers, got %d", len(sf.Peers))
	}
	p1000 := sf.Peers[1000]
	if p1000.Downloaded != 600 || p1000.Uploaded != 300 {
		t.Fatalf("monotonic accounting broken: up=%d down=%d", p1000.Uploaded, p1000.Downloaded)
	}
	if p1000.P2PChunks != 3 || p1000.HTTPChunks != 1 {
		t.Fatalf("chunk source counters broken: p2p=%d http=%d", p1000.P2PChunks, p1000.HTTPChunks)
	}
	p2000 := sf.Peers[2000]
	if p2000.HTTPChunks != 3 {
		t.Fatal("peer2000 http counter broken")
	}
	mm, ok := sr.getManifest("abc123")
	if !ok || len(mm.ChunkHashes) != 4 {
		t.Fatal("manifest mismatch")
	}
}

func TestLoginGuard(t *testing.T) {
	g := newLoginGuard()
	ip := "1.2.3.4"
	for i := 0; i < lockThreshold-1; i++ {
		if g.locked(ip) {
			t.Fatal("should not be locked yet")
		}
		g.fail(ip)
	}
	if g.locked(ip) {
		t.Fatal("should not be locked before threshold")
	}
	g.fail(ip)
	if !g.locked(ip) {
		t.Fatal("should be locked after threshold")
	}
	if g.locked("5.6.7.8") {
		t.Fatal("different IP should not be locked")
	}
}

func TestPasswordHash(t *testing.T) {
	h := HashPassword("test123")
	if len(h) != 64 {
		t.Fatalf("bad hash length: %d", len(h))
	}
	if !isPasswordHash(h) {
		t.Fatal("not recognized as hash")
	}
	if isPasswordHash("short") {
		t.Fatal("short string should not be hash")
	}
}

func TestLoadConfigFileFirstRun(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.json"

	// 首次运行：文件不存在 → 自动创建，默认密码 admin123 立即可登录（按哈希比对）
	fc, created, err := LoadConfigFile(path)
	if err != nil || !created {
		t.Fatalf("first load: created=%v err=%v", created, err)
	}
	if fc.AdminPassword != HashPassword("admin123") {
		t.Fatal("first run: in-memory password should be hashed admin123")
	}
	data, _ := os.ReadFile(path)
	var fc2 FileConfig
	if err := json.Unmarshal(data, &fc2); err != nil {
		t.Fatal(err)
	}
	if fc2.AdminPassword != HashPassword("admin123") {
		t.Fatal("first run: config.json should store hashed admin123")
	}

	// 二次加载：不再标记 created
	_, created2, err := LoadConfigFile(path)
	if err != nil || created2 {
		t.Fatalf("second load: created=%v err=%v", created2, err)
	}

	// 手工改成明文密码 → 加载时自动迁移为哈希，登录语义保持
	fc3 := defaultConfig()
	fc3.AdminPassword = "mypw123"
	SaveConfigFile(path, fc3)
	fc4, _, err := LoadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if fc4.AdminPassword != HashPassword("mypw123") {
		t.Fatal("plaintext password should migrate to hash on load")
	}
}

func TestPeerExpirySweep(t *testing.T) {
	old := peerExpiry
	peerExpiry = 60 * time.Millisecond
	defer func() { peerExpiry = old }()

	sr := newSwarmRegistry()
	sr.registerManifestErr(swarmManifestJSON{FileKey: "fk1", URL: "http://x/1"}, "g")
	sr.announce("fk1", 1, "9.9.9.9", []byte{1}, 0, 0, 0, 0)
	if sf, ok := sr.getPeers("fk1"); !ok || len(sf.Peers) != 1 {
		t.Fatal("peer should exist right after announce")
	}
	time.Sleep(120 * time.Millisecond)
	// 查询路径清扫：过期 peer 消失
	if sf, ok := sr.getPeers("fk1"); !ok || len(sf.Peers) != 0 {
		t.Fatal("expired peer should be swept on query")
	}
	// 另一节点公告时，也应顺带清掉过期节点
	sr.announce("fk1", 2, "9.9.9.8", []byte{2}, 0, 0, 0, 0)
	sf, _ := sr.getPeers("fk1")
	if _, alive := sf.Peers[1]; alive {
		t.Fatal("expired peer should be swept on announce")
	}
	if _, alive := sf.Peers[2]; !alive {
		t.Fatal("fresh peer should survive")
	}
}

func TestRegisterVersionCheck(t *testing.T) {
	// 判定：min==0 一律放行（初始发布默认值，不能拒绝任何客户端）
	cases := []struct {
		peer, min uint32
		want      bool
	}{
		{0, 0, true}, {1, 0, true}, {99, 0, true},
		{0, 1, false}, {1, 1, true}, {2, 1, true},
		{1, 2, false}, {2, 2, true},
	}
	for _, c := range cases {
		if got := protoAllowed(c.peer, c.min); got != c.want {
			t.Errorf("protoAllowed(%d,%d)=%v want %v", c.peer, c.min, got, c.want)
		}
	}
}

// 拒绝文案必须自带两个数字：被拒者要能回答"我差多少"。
//
// 此前 min_ver_msg 是纯静态串，默认文案不含任何数字——
// 被拒的人既不知道门槛是多少，也不知道自己是什么版本。
func TestProtoRejectMsgCarriesBothNumbers(t *testing.T) {
	msg := protoRejectMsg(1, 3, "")
	for _, want := range []string{"最低接入通信协议的版本是:3", "当前通信协议版本是:1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("文案缺少 %q，实际 %q", want, msg)
		}
	}
	if strings.HasPrefix(msg, " ") || strings.HasPrefix(msg, "：") {
		t.Errorf("无前缀时不应有前导空白/标点：%q", msg)
	}

	// 前缀非空时作为前缀拼接，数字句仍必须存在
	msg = protoRejectMsg(2, 5, "请升级到 v1.2 以上：")
	if !strings.HasPrefix(msg, "请升级到 v1.2 以上：") {
		t.Errorf("自定义前缀未生效：%q", msg)
	}
	for _, want := range []string{"版本是:5", "版本是:2"} {
		if !strings.Contains(msg, want) {
			t.Errorf("带前缀时仍须含数字句 %q，实际 %q", want, msg)
		}
	}
}
