package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// FileConfig config.json 对应的服务器配置文件。
// 首次运行自动创建默认配置；Web 管理台可修改并在重启后生效。
type FileConfig struct {
	Port                 int      `json:"port"`                   // 主 UDP 端口（副端口 = port+1 用于 NAT 检测）
	TCPObserve           bool     `json:"tcp_observe"`            // TCP 观测端口（与主端口同号，供 TCP 回退候选）
	IP2                  string   `json:"ip2"`                    // 可选第二 IP（全锥/受限锥细分）
	WebEnabled           bool     `json:"web_enabled"`            // Web 管理台开关
	WebPort              int      `json:"web_port"`               // Web 管理台 HTTP 端口
	AdminPassword        string   `json:"admin_password"`         // 管理台密码的 SHA-256 hex（旧版明文加载时自动迁移）
	EventMax             int      `json:"event_max"`              // 事件历史保留条数
	MaxDevices           int      `json:"max_devices"`            // 注册设备数上限（0 = 不限；默认 1000）
	MetricsEnabled       bool     `json:"metrics_enabled"`        // 指标时序采样开关（关闭后 P2P 统计页不再新增样本）
	MetricsInterval      int      `json:"metrics_interval_min"`   // 采样间隔（分钟，1~1440，默认 1）
	MetricsMax           int      `json:"metrics_max"`            // 指标采样保留条数（默认 1440）
	SwarmGroupKeys       []string `json:"swarm_group_keys"`       // swarm 群组密钥白名单（留空 = 开放模式，鉴权由客户端完成）
	MinAPIVer            uint32   `json:"min_api_version"`        // 客户端最低 API 协议版本（低于则拒绝注册）
	MinVerMsg            string   `json:"min_ver_msg"`            // 低版本拒绝时返回的错误信息
	UploadResetDays      int      `json:"upload_reset_days"`      // 累计上传清零周期（天）：0 = 不清零，N = 每 N 天的 0 点清零（不足一天按次日 0 点）
	CreditSameIP         bool     `json:"credit_same_ip"`         // 同 IP 互传是否计入累计上传（默认排除）
	SigSecure            bool     `json:"sig_secure"`             // 信令防篡改（HMAC 信封）
	SigReplay            bool     `json:"sig_replay"`             // 信令防重放（时间窗+nonce；需信封，开启任一开关客户端即自动携带）
	SigReplayMin         int      `json:"sig_replay_min"`         // 防重放时间窗（分钟）
	APISecret            string   `json:"api_secret"`             // 信令 HMAC 密钥（留空时开启安全开关自动生成；客户端自动获取，无需手工配置）
	MemoryCleanupEnabled bool     `json:"memory_cleanup_enabled"` // 定时清理内存开关
	MemoryCleanupHours   int      `json:"memory_cleanup_hours"`   // 自动清理间隔（小时，1~720，默认 24）
	GroupDB              string   `json:"group_db"`               // 群组数据库路径（SQLite，留空 = config.json 同目录 groups.db）
	EnforceGroupExist    bool     `json:"enforce_group_exist"`    // 加入群组前校验群组是否存在（关闭 = 兼容旧行为：任意群组名可用）
	TLSCert              string   `json:"tls_cert"`               // TLS 证书路径（与 tls_key 同时非空才启用 HTTPS）
	TLSKey               string   `json:"tls_key"`                // TLS 私钥路径
	// 群组创建密钥：非空时 /api/group/create 要求请求携带匹配的 create_key。
	// 留空 = 任何人可创建群组（存在"抢注你想用的群组名"的风险）。
	GroupCreateKey string `json:"group_create_key"`

	// swarm 容量上限（0 = 用默认值）。开放模式下可无鉴权登记，必须设上限防内存耗尽；
	// 但合理的规模随部署而变（几台机器的内网 vs 上千节点的公网），所以做成可配。
	SwarmMaxFiles  int `json:"swarm_max_files"`  // 可登记的文件清单总数（默认 5000）
	SwarmMaxChunks int `json:"swarm_max_chunks"` // 单个清单的块数上限（默认 100000）
	// TrustedProxies 反向代理的信任来源（CIDR 列表）。
	//
	// 为什么需要：clientIP 默认只读连接的 RemoteAddr。走反代后所有请求的
	// RemoteAddr 都是反代地址，于是"按 IP"的所有机制退化为全局单桶：
	// 登录防爆破会因一个人的错误密码锁死全部用户，公开端点限流也会互相挤占。
	//
	// 安全约束（必须理解才能安全配置）：只有在 RemoteAddr **命中**本列表时才
	// 采信 X-Forwarded-For。否则任何人都能伪造该头绕过限流与封禁。
	// 留空（默认）= 完全不信任该头，行为与旧版一致。
	//
	// 取值：解析顺序从右往左，跳过命中本列表的跳数，取第一个非信任地址
	// （标准做法：右侧才是最近的代理追加的）。
	TrustedProxies []string `json:"trusted_proxies"`

	// EnforceGroupExistExplicit 记录 config.json 里是否**显式**写过
	// enforce_group_exist。用于区分"用户选定的 true"与"默认值 true"：
	// 准入安全网只在后者降级，绝不覆盖用户的明确选择。
	EnforceGroupExistExplicit bool `json:"-"`
}

// defaultConfig 默认配置。
func defaultConfig() *FileConfig {
	return &FileConfig{
		Port:            9000,
		TCPObserve:      true,
		IP2:             "",
		WebEnabled:      true,
		WebPort:         9100,
		AdminPassword:   "admin123",
		EventMax:        1000,
		MaxDevices:      1000,
		MetricsEnabled:  true,
		MetricsInterval: 1,
		MetricsMax:      1440,
		SwarmGroupKeys:  nil,
		SwarmMaxFiles:   defaultMaxSwarmEntries,
		SwarmMaxChunks:  defaultMaxManifestHashes,
		// 初始发布默认 0：不拒绝任何协议版本的客户端。
		// 提高它是运营决策（先铺开新客户端，再收紧门槛），不能靠默认值替用户决定。
		MinAPIVer: 0,
		// 默认空：拒绝文案由 protoRejectMsg 统一生成，自带两个数字。
		// 此前默认是"版本号过低，请升级到最新版本。"，与数字句拼接后会变成
		// "版本号过低，请升级到最新版本。版本过低，最低接入通信协议的版本是:5，..."
		// ——同一句话说两遍。只有运营想加自定义提示时才需要填。
		MinVerMsg:            "",
		UploadResetDays:      1,
		SigReplayMin:         1440,
		MemoryCleanupEnabled: false,
		MemoryCleanupHours:   24,
		GroupDB:              "",
		// 默认开启：群组必须先经"创建"才存在，否则任何人可凭任意字符串
		// 加入不存在的群组，管理台的群组视图也就失去意义。
		EnforceGroupExist: true,
		TLSCert:           "",
		TLSKey:            "",
	}
}

// SecurityOn 任一信令安全开关开启。
func (fc *FileConfig) SecurityOn() bool { return fc.SigSecure || fc.SigReplay }

// normalize 配置数值归一，加载与 Web 保存统一走此入口。
// 此前归一化只在 Web 保存路径做——手改 config.json 完全绕过：
// SigReplayMin 填大值会使 time.Duration 溢出、MetricsMax 无界等。
// 端口类不在此处（非法端口是响亮失败，且加载时无从取"现值"回退）。
func (fc *FileConfig) normalize() {
	if fc.UploadResetDays < 0 {
		fc.UploadResetDays = 0
	}
	if fc.UploadResetDays > 3650 {
		fc.UploadResetDays = 3650
	}
	// 防重放时间窗：≤0 回退默认；上限 1 年（时间窗本就应为分钟级，
	// 且远低于 time.Duration 溢出阈值）
	if fc.SigReplayMin <= 0 {
		fc.SigReplayMin = 1440
	}
	if fc.SigReplayMin > 525600 {
		fc.SigReplayMin = 525600
	}
	if fc.MetricsInterval < 1 {
		fc.MetricsInterval = 1
	}
	if fc.MetricsInterval > 1440 {
		fc.MetricsInterval = 1440
	}
	if fc.MetricsMax < 10 {
		fc.MetricsMax = 10
	}
	if fc.MetricsMax > 100000 {
		fc.MetricsMax = 100000
	}
	if fc.MemoryCleanupHours < 1 {
		fc.MemoryCleanupHours = 1
	}
	if fc.MemoryCleanupHours > 720 {
		fc.MemoryCleanupHours = 720
	}
	// 协议版本门槛：上限防误配（填 999999 会让所有客户端被拒，
	// 而错误文案里的数字本身没有上界意义）。0 = 不校验，合法。
	if fc.MinAPIVer > 1000 {
		fc.MinAPIVer = 1000
	}
	// 事件保留条数：负数归零（0=不限制是合法语义）；正数封顶防误配吞内存
	if fc.EventMax < 0 {
		fc.EventMax = 0
	}
	if fc.EventMax > 100000 {
		fc.EventMax = 100000
	}
	if fc.MaxDevices < 0 {
		fc.MaxDevices = 0
	}
	// swarm 容量：0/负数 → 默认值（不能留 0，否则一个文件都登记不了）；
	// 正数封顶防误配把内存吃光（清单块哈希按条目常驻）。
	if fc.SwarmMaxFiles <= 0 {
		fc.SwarmMaxFiles = defaultMaxSwarmEntries
	}
	if fc.SwarmMaxFiles > 100000 {
		fc.SwarmMaxFiles = 100000
	}
	if fc.SwarmMaxChunks <= 0 {
		fc.SwarmMaxChunks = defaultMaxManifestHashes
	}
	if fc.SwarmMaxChunks > 1000000 {
		fc.SwarmMaxChunks = 1000000
	}
}

// EffectiveResetDays 生效的累计上传清零天数（0 = 不清零）。
func (fc *FileConfig) EffectiveResetDays() int {
	if fc.UploadResetDays > 3650 {
		return 3650
	}
	return fc.UploadResetDays
}

// genAPISecret 生成随机信令密钥（32 位 hex）。
func genAPISecret() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ensureAPISecret 开启任一安全开关且未配置密钥时自动生成（返回是否新生成）。
func (fc *FileConfig) ensureAPISecret() bool {
	if fc.SecurityOn() && fc.APISecret == "" {
		fc.APISecret = genAPISecret()
		return true
	}
	return false
}

// HashPassword 管理台密码哈希（SHA-256 hex）。
func HashPassword(pw string) string {
	sum := sha256.Sum256([]byte("p2p-admin|" + pw))
	return hex.EncodeToString(sum[:])
}

func isPasswordHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// LoadConfigFile 读取 config.json；不存在时自动创建默认配置（默认密码 admin123）。
// 明文密码在加载时统一自动迁移为 SHA-256 哈希并写回——含首次生成的默认密码，
// 保证登录校验（按哈希比对）在首次运行即可用 admin123 登录。
func LoadConfigFile(path string) (*FileConfig, bool, error) {
	var fc *FileConfig
	created := false
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, false, err
		}
		fc, created = defaultConfig(), true
	} else {
		fc = defaultConfig()
		// 先探测哪些字段被显式配置：默认值填充后无法区分"未设置"与"设为默认值"。
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(data, &probe); err != nil {
			return nil, false, fmt.Errorf("parse %s: %w", path, err)
		}
		_, fc.EnforceGroupExistExplicit = probe["enforce_group_exist"]
		if err := json.Unmarshal(data, fc); err != nil {
			return nil, false, fmt.Errorf("parse %s: %w", path, err)
		}
		fc.normalize() // 手改配置同样过 clamp（此前只保护 Web 保存路径）
	}
	migrated := false
	if fc.AdminPassword != "" && !isPasswordHash(fc.AdminPassword) {
		fc.AdminPassword = HashPassword(fc.AdminPassword)
		migrated = true
	}
	if !created && fc.ensureAPISecret() {
		migrated = true // 手工编辑 config.json 开启安全但未填密钥：自动补生成
	}
	if created {
		if err := SaveConfigFile(path, fc); err != nil {
			return nil, false, fmt.Errorf("create default config: %w", err)
		}
	} else if migrated {
		_ = SaveConfigFile(path, fc) // 写回失败不致命：内存中已是哈希
	}
	return fc, created, nil
}

// SaveConfigFile 原子写入配置（0600 权限，含管理密码）。
// 写入后 fsync 再 rename：断电/崩溃不会留下空文件或半截 JSON。
func SaveConfigFile(path string, fc *FileConfig) error {
	data, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
