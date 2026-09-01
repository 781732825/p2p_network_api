package api

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"p2p/pkg/secure"
)

func hexDecode(s string) ([]byte, error) { return hex.DecodeString(s) }

// secureHexKeypair 生成 ed25519 密钥对（十六进制存储）。
func secureHexKeypair() (pubHex, privHex string) {
	pub, priv := secure.GenerateSigningKeypair()
	return hex.EncodeToString(pub), hex.EncodeToString(priv)
}

func jsonMarshal(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") }

// deriveDeviceIdentity 由设备标识文本确定性派生完整身份：
// seed = SHA256("p2p-identity|" + text) → Ed25519 密钥对（ed25519 支持由种子重建），
// KEY/Salt 同样从种子派生。同一文本在任何机器、任何时间都得到同一身份。
func deriveDeviceIdentity(deviceKey string, keyLen int) nodeState {
	seed := sha256.Sum256([]byte("p2p-identity|" + deviceKey))
	priv := ed25519.NewKeyFromSeed(seed[:])
	pubB := []byte(priv[32:]) // PrivateKey = seed(32B) || pub(32B)
	privB := []byte(priv)

	keyHash := sha256.Sum256([]byte("p2p-key|" + deviceKey))
	const charset = "abcdefghjkmnpqrstuvwxyz23456789"
	if keyLen < 4 {
		keyLen = 4
	}
	if keyLen > 8 {
		keyLen = 8
	}
	key := make([]byte, keyLen)
	for i := 0; i < keyLen; i++ {
		key[i] = charset[int(keyHash[i])%len(charset)]
	}
	salt := sha256.Sum256([]byte("p2p-salt|" + deviceKey))

	return nodeState{
		ID:   0, // 注册后由服务器分配（确定性派生：同公钥取回同 ID）
		Key:  string(key),
		Salt: hex.EncodeToString(salt[:16]),
		Pub:  hex.EncodeToString(pubB),
		Priv: hex.EncodeToString(privB),
		Name: "",
	}
}
