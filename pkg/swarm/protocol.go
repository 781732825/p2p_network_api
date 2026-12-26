package swarm

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
)

// FileKey 由 URL 计算文件标识（同 URL 即同文件 swarm）。
// FileKey 文件标识 = 内容 SHA256（十六进制小写）。内容即身份：
// 相同内容无论来自哪个 URL 都属同一 swarm；不同内容天然隔离、互不污染。
func FileKey(sha256Hex string) string {
	return strings.ToLower(strings.TrimSpace(sha256Hex))
}

// shaPrefix 安全截取哈希前缀用于展示：长度不足时原样返回，
// 杜绝外部短输入（CLI/DLL 层）触发 slice 越界 panic 的进程级崩溃。
func shaPrefix(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[:n]
}

// validSHA256 校验是否为合法的 64 位十六进制 SHA256。
func validSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// GroupHMAC 群组鉴权：HMAC-SHA256(GroupKey, body)。
func GroupHMAC(groupKey string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(groupKey))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// 清单与登记的数据结构（JSON 序列化，客户端/服务器共用）。

// Manifest 文件清单（首下者登记）。
type Manifest struct {
	FileKey     string   `json:"file_key"`
	URL         string   `json:"url"`
	Name        string   `json:"name,omitempty"`  // 文件名（登记方提供，纯 P2P 共享时用于展示）
	Group       string   `json:"group,omitempty"` // 群组名（登记方申报；开放模式下仅作展示元数据）
	Size        int64    `json:"size"`
	ChunkSize   int64    `json:"chunk_size"`
	ChunkHashes []string `json:"chunk_hashes"` // 每块 SHA-256 hex
	SHA256      string   `json:"sha256"`       // 整包哈希（可选）
}

// PeerInfo swarm 内一个 peer 的登记信息。
type PeerInfo struct {
	NodeID     uint32 `json:"node_id"`
	Bitmap     []byte `json:"bitmap"`      // 块位图（每 bit 一块，1=有）
	ChunkCount int    `json:"chunk_count"` // 已有块数
	Uploaded   uint64 `json:"uploaded"`    // 累计 P2P 上传字节
	Downloaded uint64 `json:"downloaded"`  // 累计 P2P 下载字节
	LastSeen   string `json:"last_seen"`
}

// SwarmState 服务器端一个文件的完整 swarm 状态。
type SwarmState struct {
	Manifest  Manifest   `json:"manifest"`
	Peers     []PeerInfo `json:"peers"`
	ConnTotal uint64     `json:"conn_total"`
}

// TotalChunks 计算块总数。
func TotalChunks(size, chunkSize int64) int {
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	n := size / chunkSize
	if size%chunkSize > 0 {
		n++
	}
	return int(n)
}

// DefaultChunkSize 默认块大小 256KB。
const DefaultChunkSize = 256 * 1024

// SetBitmapBit 设置位图中第 idx 块。
// 返回值：可能的扩容后切片（调用方必须用返回值覆盖原切片；Go 无法在函数内
// 修改调用方的 slice header，旧版对短切片 append 只改局部参数，置位会丢失）。
func SetBitmapBit(bitmap []byte, idx int) []byte {
	if idx < 0 {
		return bitmap
	}
	byteIdx := idx / 8
	for len(bitmap) <= byteIdx {
		bitmap = append(bitmap, 0)
	}
	bitmap[byteIdx] |= 1 << uint(idx%8)
	return bitmap
}

// GetBitmapBit 读取位图中第 idx 块。
func GetBitmapBit(bitmap []byte, idx int) bool {
	byteIdx := idx / 8
	if byteIdx >= len(bitmap) {
		return false
	}
	return bitmap[byteIdx]&(1<<uint(idx%8)) != 0
}

// CountBitmapBits 统计位图中已置位的块数（断点续传进度用）。
func CountBitmapBits(bitmap []byte) int {
	n := 0
	for _, b := range bitmap {
		// 标准 popcount（避免依赖 math/bits 之外的额外导入）
		for b != 0 {
			n++
			b &= b - 1
		}
	}
	return n
}

// FormatChunkRequest 编码块请求：fileKey(32B raw) + chunkIndex(4B LE)。
func FormatChunkRequest(fileKeyHex string, chunkIndex int) ([]byte, error) {
	fk, err := hex.DecodeString(fileKeyHex)
	if err != nil || len(fk) != 32 {
		return nil, fmt.Errorf("bad file key")
	}
	out := make([]byte, 36)
	copy(out, fk)
	binary.LittleEndian.PutUint32(out[32:], uint32(chunkIndex))
	return out, nil
}

// ParseChunkRequest 解码块请求。
func ParseChunkRequest(data []byte) (fileKeyHex string, chunkIndex int, err error) {
	if len(data) < 36 {
		return "", 0, fmt.Errorf("too short")
	}
	fk := data[:32]
	idx := int(binary.LittleEndian.Uint32(data[32:]))
	return hex.EncodeToString(fk), idx, nil
}

// FormatChunkResponse 编码块响应：chunkIndex(4B LE) + dataLen(4B LE) + data。
// dataLen = 0 表示该块不可用。
func FormatChunkResponse(chunkIndex int, data []byte) []byte {
	out := make([]byte, 8+len(data))
	binary.LittleEndian.PutUint32(out[0:], uint32(chunkIndex))
	binary.LittleEndian.PutUint32(out[4:], uint32(len(data)))
	copy(out[8:], data)
	return out
}

// ParseChunkResponse 解码块响应。
func ParseChunkResponse(data []byte) (chunkIndex int, chunk []byte, err error) {
	if len(data) < 8 {
		return 0, nil, fmt.Errorf("too short")
	}
	idx := int(binary.LittleEndian.Uint32(data[0:]))
	dl := int(binary.LittleEndian.Uint32(data[4:]))
	if dl == 0 {
		return idx, nil, nil
	}
	if len(data) < 8+dl {
		return 0, nil, fmt.Errorf("truncated response")
	}
	return idx, data[8 : 8+dl], nil
}
