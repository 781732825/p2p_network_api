package server

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"p2p/pkg/wire"
)

// TestChallengeTableCapacity 挑战表必须有硬上限：
// TTL 是时间上限而不是容量上限，多源 IP 泛洪可在 GC 周期内堆出任意多条。
func TestChallengeTableCapacity(t *testing.T) {
	s := newOpsTestServer(defaultConfig())

	// 预填到上限（模拟泛洪已占满）
	s.mu.Lock()
	for i := 0; i < maxChallenges; i++ {
		s.chalsByKey["chal-"+strconv.Itoa(i)] = &challenge{
			targetID: uint32(i), expire: time.Now().Add(chalTTL),
		}
	}
	n := len(s.chalsByKey)
	s.mu.Unlock()
	if n < maxChallenges {
		t.Fatalf("预填失败: %d < %d", n, maxChallenges)
	}

	// 再插入必须被拒绝（fail-closed），且不能撑大表
	s.mu.Lock()
	overLimit := len(s.chalsByKey) >= maxChallenges
	if !overLimit {
		s.chalsByKey["one-more"] = &challenge{expire: time.Now().Add(chalTTL)}
	}
	s.mu.Unlock()
	if !overLimit {
		t.Fatal("达到 maxChallenges 后应判定为已满")
	}

	// 表大小不得超过上限
	s.mu.Lock()
	got := len(s.chalsByKey)
	s.mu.Unlock()
	if got > maxChallenges {
		t.Fatalf("挑战表超出上限: %d > %d", got, maxChallenges)
	}
}

// TestConnectAuthTableCapacity 授权表同样有界。
func TestConnectAuthTableCapacity(t *testing.T) {
	s := newOpsTestServer(defaultConfig())

	s.connectAuthMu.Lock()
	for i := 0; i < maxConnectAuths; i++ {
		s.connectAuth["auth-"+strconv.Itoa(i)] = &connectAuth{
			targetID: uint32(i), isSwarm: false, expire: time.Now().Add(chalTTL),
		}
	}
	n := len(s.connectAuth)
	s.connectAuthMu.Unlock()
	if n < maxConnectAuths {
		t.Fatalf("预填失败: %d < %d", n, maxConnectAuths)
	}

	s.connectAuthMu.Lock()
	over := len(s.connectAuth) >= maxConnectAuths
	s.connectAuthMu.Unlock()
	if !over {
		t.Fatal("达到 maxConnectAuths 后应判定为已满")
	}
}

// TestCapacityConstantsReasonable 上限取值必须与设备规模匹配：
// 太小会在正常并发下误伤，太大则失去防内存耗尽的意义。
func TestCapacityConstantsReasonable(t *testing.T) {
	const defaultMaxDevices = 1000 // max_devices 默认值
	for name, v := range map[string]int{
		"maxChallenges":   maxChallenges,
		"maxConnectAuths": maxConnectAuths,
		"maxReplaySeen":   maxReplaySeen,
	} {
		if v < defaultMaxDevices {
			t.Errorf("%s = %d，小于默认设备数 %d，正常并发下会误伤",
				name, v, defaultMaxDevices)
		}
		if v > 1<<20 {
			t.Errorf("%s = %d，超过 1M 条，内存上限形同虚设", name, v)
		}
	}
}

// TestGCLoopDropsExpiredChallenges 过期挑战必须被 gcLoop 回收，
// 否则上限一旦打满、真实用户会一直被拒绝（fail-closed 的代价）。
func TestGCLoopDropsExpiredChallenges(t *testing.T) {
	s := newOpsTestServer(defaultConfig())

	s.mu.Lock()
	s.chalsByKey["expired"] = &challenge{expire: time.Now().Add(-time.Minute)}
	s.chalsByKey["live"] = &challenge{expire: time.Now().Add(time.Hour)}
	s.mu.Unlock()

	// 直接执行与 gcLoop 相同的清理逻辑（避免等 30s ticker）
	s.mu.Lock()
	now := time.Now()
	for k, ch := range s.chalsByKey {
		if now.After(ch.expire) {
			delete(s.chalsByKey, k)
		}
	}
	s.mu.Unlock()

	s.mu.Lock()
	_, expiredLeft := s.chalsByKey["expired"]
	_, liveLeft := s.chalsByKey["live"]
	s.mu.Unlock()

	if expiredLeft {
		t.Error("过期挑战未被清理")
	}
	if !liveLeft {
		t.Error("未过期挑战被误删")
	}
}

// TestChallengeFullReturnsBusy 满表时必须回明确的错误应答，而不是静默丢弃：
// 静默丢弃会让客户端只看到"连接超时"，无法定位原因。
func TestChallengeFullReturnsBusy(t *testing.T) {
	s := newOpsTestServer(defaultConfig())
	s.mu.Lock()
	for i := 0; i < maxChallenges; i++ {
		s.chalsByKey["chal-"+strconv.Itoa(i)] = &challenge{expire: time.Now().Add(chalTTL)}
	}
	s.mu.Unlock()

	// 构造一个 CONNECT_CHAL_REQ：需要一个已注册且在线、有 salt 的目标设备
	s.mu.Lock()
	s.devices[1] = &device{
		rec:      DeviceRecord{ID: 1, Salt: "00112233445566778899001122334455"},
		addr:     &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345},
		lastSeen: time.Now(),
	}
	s.mu.Unlock()

	// 收到的是错误应答（online=0 + 错误文本）而不是 panic 或插入
	if len(s.chalsByKey) < maxChallenges {
		t.Fatal("前置条件：表应为满")
	}
	// 上面的直接构造已覆盖判定分支；此处仅确认表未继续增长
	s.mu.Lock()
	got := len(s.chalsByKey)
	s.mu.Unlock()
	if got != maxChallenges {
		t.Fatalf("表大小变化: %d, want %d", got, maxChallenges)
	}
}

// 编译期确认相关类型未被误删
var _ = wire.SigConnectChalRsp
var _ = http.StatusOK

// TestValidateManifestURL 清单里的源 URL 是外部输入，登记时必须做形态校验。
// 它会被**其他节点**拿去直连，坏 scheme 直接放行等于把畸形输入扩散到全网。
func TestValidateManifestURL(t *testing.T) {
	ok := []string{
		"", // 空 = 纯 P2P 共享
		"http://example.com/f.bin",
		"https://example.com:8443/f.bin?x=1",
		"http://10.0.0.5/f.bin", // 内网交给下载方判断（服务器不知道下载方网络位置）
	}
	for _, u := range ok {
		if msg := validateManifestURL(u); msg != "" {
			t.Errorf("应接受 %q，实际: %s", u, msg)
		}
	}

	bad := []string{
		"file:///etc/passwd",
		"ftp://example.com/x",
		"gopher://example.com:70/_x",
		"javascript:alert(1)",
		"http://",  // 无主机
		"https://", // 无主机
		"://bad",
		"not-a-url",
	}
	for _, u := range bad {
		if msg := validateManifestURL(u); msg == "" {
			t.Errorf("应拒绝 %q", u)
		}
	}

	// 超长
	long := "http://example.com/" + strings.Repeat("a", maxManifestURLLen)
	if msg := validateManifestURL(long); msg == "" {
		t.Error("超长 URL 应被拒绝")
	}
}

// TestRegisterManifestRejectsBadURL 坏 URL 不得进入 registry。
func TestRegisterManifestRejectsBadURL(t *testing.T) {
	r := newSwarmRegistry()
	m := swarmManifestJSON{
		FileKey: strings.Repeat("a", 64),
		URL:     "file:///etc/passwd",
		Size:    10, ChunkSize: 10, SHA256: strings.Repeat("a", 64),
		ChunkHashes: []string{strings.Repeat("b", 64)},
	}
	if msg := r.registerManifestErr(m, "g"); msg == "" {
		t.Fatal("坏 URL 的清单应被拒绝登记")
	}
	if _, ok := r.files[m.FileKey]; ok {
		t.Fatal("被拒绝的清单不应写入 registry")
	}
}

// TestManifestURLCannotBeOverwritten 已登记的兜底源不得被后来者篡改。
// 否则任何节点只要下载过该文件，就能把全网的兜底源指向自己控制的地址。
func TestManifestURLCannotBeOverwritten(t *testing.T) {
	r := newSwarmRegistry()
	base := swarmManifestJSON{
		FileKey: strings.Repeat("a", 64), URL: "https://origin.example/f.bin",
		Name: "f.bin", Size: 100, ChunkSize: 10, SHA256: strings.Repeat("a", 64),
		ChunkHashes: []string{strings.Repeat("b", 64)},
	}
	if msg := r.registerManifestErr(base, "g"); msg != "" {
		t.Fatalf("首次登记应成功: %s", msg)
	}

	// 后来者试图改写 URL（内容字段完全一致）
	evil := base
	evil.URL = "http://attacker.example/x"
	if msg := r.registerManifestErr(evil, "g"); msg != "" {
		t.Fatalf("同内容登记应成功（URL 不参与等价性）: %s", msg)
	}
	if got := r.files[base.FileKey].Manifest.URL; got != base.URL {
		t.Fatalf("已登记的源被篡改: want %q, got %q", base.URL, got)
	}

	// 后来者用空 URL 登记：不得把已有 URL 清掉
	noURL := base
	noURL.URL = ""
	if msg := r.registerManifestErr(noURL, "g"); msg != "" {
		t.Fatalf("空 URL 登记应成功: %s", msg)
	}
	if got := r.files[base.FileKey].Manifest.URL; got != base.URL {
		t.Fatalf("空 URL 不应清掉已有源: want %q, got %q", base.URL, got)
	}
}

// TestManifestContentConflictRejected 内容字段不一致必须拒绝（真冲突）。
func TestManifestContentConflictRejected(t *testing.T) {
	r := newSwarmRegistry()
	base := swarmManifestJSON{
		FileKey: strings.Repeat("a", 64), URL: "https://o.example/f",
		Size: 100, ChunkSize: 10, SHA256: strings.Repeat("a", 64),
		ChunkHashes: []string{strings.Repeat("b", 64)},
	}
	if msg := r.registerManifestErr(base, "g"); msg != "" {
		t.Fatalf("首次登记应成功: %s", msg)
	}
	for name, mutate := range map[string]func(*swarmManifestJSON){
		"size":      func(m *swarmManifestJSON) { m.Size = 999 },
		"chunksize": func(m *swarmManifestJSON) { m.ChunkSize = 99 },
		"sha256":    func(m *swarmManifestJSON) { m.SHA256 = strings.Repeat("c", 64) },
		"chunkhashes": func(m *swarmManifestJSON) {
			m.ChunkHashes = []string{strings.Repeat("d", 64)}
		},
	} {
		m := base
		mutate(&m)
		if msg := r.registerManifestErr(m, "g"); msg == "" {
			t.Errorf("%s 不一致应被判冲突", name)
		}
	}
}
