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
	MaxDevices           int      `json:"max_devices"`            // 注册设备数上限（0 = 不限）
	MetricsEnabled       bool     `json:"metrics_enabled"`        // 指标时序采样开关（关闭后 P2P 统计页不再新增样本）
	MetricsInterval      int      `json:"metrics_interval_min"`   // 采样间隔（分钟，1~1440，默认 1）
	MetricsMax           int      `json:"metrics_max"`            // 指标采样保留条数（默认 1440）
	SwarmGroupKeys       []string `json:"swarm_group_keys"`       // swarm 群组密钥白名单（留空 = 开放模式，鉴权由客户端完成）
	MinAPIVer            uint32   `json:"min_api_version"`        // 客户端最低 API 协议版本（低于则拒绝注册）
	MinVerMsg            string   `json:"min_ver_msg"`            // 低版本拒绝时返回的错误信息
	UploadReset          string   `json:"upload_reset"`           // 旧版累计上传重置周期：none/daily/weekly/monthly（由 upload_reset_days 取代，保存时自动同步）
	UploadResetDays      int      `json:"upload_reset_days"`      // 累计上传清零周期（天）：0 = 不清零，N = 每 N 天的 0 点清零（不足一天按次日 0 点）
	CreditSameIP         bool     `json:"credit_same_ip"`         // 同 IP 互传是否计入累计上传（默认排除）
	SigSecure            bool     `json:"sig_secure"`             // 信令防篡改（HMAC 信封）
	SigReplay            bool     `json:"sig_replay"`             // 信令防重放（时间窗+nonce；需信封，开启任一开关客户端即自动携带）
	SigReplayMin         int      `json:"sig_replay_min"`         // 防重放时间窗（分钟）
	APISecret            string   `json:"api_secret"`             // 信令 HMAC 密钥（留空时开启安全开关自动生成；客户端自动获取，无需手工配置）
	MemoryCleanupEnabled bool     `json:"memory_cleanup_enabled"` // 定时清理内存开关
	MemoryCleanupHours   int      `json:"memory_cleanup_hours"`   // 自动清理间隔（小时，1~720，默认 24）

	// uploadResetDaysExplicit 配置文件中显式写了 upload_reset_days（临时加载标记，
	// 不序列化）：显式设置 0=不清零时，旧字段 upload_reset 不再参与换算覆盖。
	uploadResetDaysExplicit bool
}

// defaultConfig 默认配置。
func defaultConfig() *FileConfig {
	return &FileConfig{
		Port:                 9000,
		TCPObserve:           true,
		IP2:                  "",
		WebEnabled:           true,
		WebPort:              9100,
		AdminPassword:        "admin123",
		EventMax:             1000,
		MaxDevices:           0,
		MetricsEnabled:       true,
		MetricsInterval:      1,
		MetricsMax:           1440,
		SwarmGroupKeys:       nil,
		MinAPIVer:            1,
		MinVerMsg:            "版本号过低，请升级版本。升级地址：http://www.baidu.com",
		UploadReset:          "daily",
		UploadResetDays:      0, // 由 upload_reset 迁移：daily → 1
		SigReplayMin:         1440,
		MemoryCleanupEnabled: false,
		MemoryCleanupHours:   24,
	}
}

// SecurityOn 任一信令安全开关开启。
func (fc *FileConfig) SecurityOn() bool { return fc.SigSecure || fc.SigReplay }

// EffectiveResetDays 生效的累计上传清零天数（0 = 不清零）。
// 兼容旧版 upload_reset 字段：新字段缺省时按旧值换算。
func (fc *FileConfig) EffectiveResetDays() int {
	if fc.UploadResetDays > 0 {
		if fc.UploadResetDays > 3650 {
			return 3650
		}
		return fc.UploadResetDays
	}
	switch fc.UploadReset {
	case "daily":
		return 1
	case "weekly":
		return 7
	case "monthly":
		return 30
	}
	return 0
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
		if err := json.Unmarshal(data, fc); err != nil {
			return nil, false, fmt.Errorf("parse %s: %w", path, err)
		}
		// 兼容迁移：旧版 sig_secure 同时代表防篡改+防重放。配置里未显式写 sig_replay
		// 时继承 sig_secure，避免升级后防重放被静默关闭。
		var raw map[string]json.RawMessage
		if json.Unmarshal(data, &raw) == nil {
			if _, ok := raw["sig_replay"]; !ok && fc.SigSecure {
				fc.SigReplay = true
			}
			// 同理：显式写了 upload_reset_days 的新配置不受旧字段 upload_reset 换算影响
			//（否则手工设置 0=不清零会被残留的 "daily" 每次启动改回 1 天）
			fc.uploadResetDaysExplicit = false
			if _, ok := raw["upload_reset_days"]; ok {
				fc.uploadResetDaysExplicit = true
			}
		}
	}
	migrated := false
	if fc.AdminPassword != "" && !isPasswordHash(fc.AdminPassword) {
		fc.AdminPassword = HashPassword(fc.AdminPassword)
		migrated = true
	}
	if fc.UploadResetDays == 0 && !fc.uploadResetDaysExplicit {
		// 新配置（默认 upload_reset=daily → 1 天）与旧配置文件均按 upload_reset 换算；
		// 管理台保存时写入 upload_reset=days/none，带 upload_reset_days 的配置不会走到这里
		switch fc.UploadReset {
		case "daily":
			fc.UploadResetDays = 1
		case "weekly":
			fc.UploadResetDays = 7
		case "monthly":
			fc.UploadResetDays = 30
		}
	}
	if !created && fc.ensureAPISecret() {
		migrated = true // 手工编辑 config.json 开启安全但未填密钥：自动补生成
	}
	if created {
		if err := SaveConfigFile(path, fc); err != nil {
			return nil, false, fmt.Errorf("create default config: %w", err)
		}
	} else if migrated {
		SaveConfigFile(path, fc) // 写回失败不致命：内存中已是哈希
	}
	return fc, created, nil
}

// SaveConfigFile 原子写入配置（0600 权限，含管理密码）。
func SaveConfigFile(path string, fc *FileConfig) error {
	data, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
