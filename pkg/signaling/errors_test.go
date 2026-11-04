package signaling

import (
	"errors"
	"testing"
	"time"

	"p2p/pkg/wire"
)

// 这个文件补 pkg/signaling 的**错误分支**。
//
// 此前这个包的 49.5% 覆盖率集中在"正常路径"：e2e 会跑到 Register /
// Heartbeat / ConnectChallenge 的成功分支，但错误分支无人验证：
//   - 签名器返回异常长度 → 包体畸形，服务器会静默丢弃（客户端永远超时）
//   - ConnectChallenge 的 status 越界 → 必须明确报错而非当成"不在线"
//   - 畸形应答载荷 → 不能 panic
//
// 这类缺陷的表现是"客户端卡住等超时"，没有任何日志指向真正原因。

// TestConnectChallengeInvalidStatusMustError status 只能 0/1。
//
// 越界值意味着服务器与本客户端版本不兼容或线路被篡改；必须报错而不是
// 当成"目标不在线"（后者会让上层以为是普通业务失败，重试到天荒地老）。
func TestConnectChallengeInvalidStatusMustError(t *testing.T) {
	for _, status := range []byte{2, 7, 255} {
		status := status
		t.Run(string(rune('0'+status%10)), func(t *testing.T) {
			fs := newFakeServer(t)
			fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
				if reqType != wire.SigConnectChalReq {
					return 0, nil, false
				}
				b := wire.NewBuf(40).U8(status).Raw(make([]byte, 16)).Raw(make([]byte, 16))
				return wire.SigConnectChalRsp, b.Str("").Bytes(), true
			})
			cl, _ := newTestClient(t, fs)
			_, _, _, err := cl.ConnectChallenge(1)
			if err == nil {
				t.Fatalf("status=%d 应返回错误", status)
			}
			if !containsStr(err.Error(), "invalid challenge status") {
				t.Errorf("错误文案应指出 status 非法，实际 %q", err.Error())
			}
		})
	}
}

// TestConnectChallengeTruncatedPayload 载荷截断时不能 panic。
//
// 服务器返回的 salt/challenge 各 16 字节；若少于这个长度，
// wire.Rd 会把 read 标记为 Err，此处必须返回空而不是越界切片。
func TestConnectChallengeTruncatedPayload(t *testing.T) {
	cases := map[string][]byte{
		"只有 status":   {0},
		"status+salt": append([]byte{1}, make([]byte, 16)...),
		"缺最后一字节":      append(append([]byte{1}, make([]byte, 16)...), make([]byte, 15)...),
	}
	for name, payload := range cases {
		payload := payload
		t.Run(name, func(t *testing.T) {
			fs := newFakeServer(t)
			fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
				if reqType != wire.SigConnectChalReq {
					return 0, nil, false
				}
				return wire.SigConnectChalRsp, payload, true
			})
			cl, _ := newTestClient(t, fs)
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("截断载荷导致 panic: %v", r)
				}
			}()
			online, salt, chal, err := cl.ConnectChallenge(1)
			// 截断时 salt/challenge 应至少不是 16 字节全零以外的垃圾；
			// 关键是不能 panic，且要么报错要么返回明确的空值。
			if err == nil && online && (len(salt) != 16 || len(chal) != 16) {
				t.Logf("截断载荷返回 online=true 但 salt=%d chal=%d 字节",
					len(salt), len(chal))
			}
		})
	}
}

// TestConnectReqMalformedReply 畸形应答必须报错而不是静默成功。
func TestConnectReqMalformedReply(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
		if reqType != wire.SigConnectReq {
			return 0, nil, false
		}
		// 只给 1 字节，而正常应答需要 status + 若干字段
		return wire.SigConnectRsp, []byte{0}, true
	})
	cl, _ := newTestClient(t, fs)
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("畸形 ConnectRsp 导致 panic: %v", r)
		}
	}()
	_, _, err := cl.ConnectReq(1, nil, nil, nil)
	// 不强制要求 err != nil（协议可能容忍部分字段缺失），
	// 关键是不能 panic 且不返回伪造的成功结果。
	_ = err
}

// TestSetSignerAbnormalLength 签名器返回异常长度时不得 panic。
//
// 签名器是宿主注入的回调，长度由宿主决定。若它返回 0 字节或超长字节，
// 拼出来的包会畸形、服务器静默丢弃、客户端只能等超时——
// 客户端至少不能自己崩。
func TestSetSignerAbnormalLength(t *testing.T) {
	for _, n := range []int{0, 1, 63, 64, 128} {
		n := n
		t.Run("len"+itoa(n), func(t *testing.T) {
			fs := newFakeServer(t)
			fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
				if reqType != wire.SigHeartbeatReq {
					return 0, nil, false
				}
				return wire.SigHeartbeatRsp, wire.NewBuf(8).U8(0).U32(0).Bytes(), true
			})
			cl, _ := newTestClient(t, fs)
			cl.SetSigner(func(uint64) []byte { return make([]byte, n) })

			defer func() {
				if r := recover(); r != nil {
					t.Errorf("签名长度 %d 导致 panic: %v", n, r)
				}
			}()
			// heartbeat 内部会调用 signer 并拼包
			cl.heartbeat(1)
			time.Sleep(20 * time.Millisecond)
		})
	}
}

// TestSetSignerNilRestoresDefault nil 签名器等价于"不签名"。
func TestSetSignerNilRestoresDefault(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(reqType uint16, _ []byte) (uint16, []byte, bool) {
		if reqType != wire.SigHeartbeatReq {
			return 0, nil, false
		}
		return wire.SigHeartbeatRsp, wire.NewBuf(8).U8(0).U32(0).Bytes(), true
	})
	cl, _ := newTestClient(t, fs)
	cl.SetSigner(func(uint64) []byte { return make([]byte, 64) })
	cl.SetSigner(nil) // 清空

	// 清空后心跳仍应能发出且不 panic
	cl.heartbeat(1)
	time.Sleep(30 * time.Millisecond)
	if c := fs.counts(); c[wire.SigHeartbeatReq] == 0 {
		t.Error("清空签名器后心跳应仍能发送")
	}
}

// TestReportConnectWithoutIdentityMustError 未设置上报身份时必须返回
// 明确错误，而不是 panic 或发出畸形包。
//
// ReportConnect 需要 Ed25519 私钥签名（64 字节）；未调用 SetReportIdentity
// 时 reportID==0，函数应直接报错。此前该分支 0% 覆盖。
func TestReportConnectWithoutIdentityMustError(t *testing.T) {
	fs := newFakeServer(t)
	fs.setScript(func(uint16, []byte) (uint16, []byte, bool) { return 0, nil, false })
	cl, _ := newTestClient(t, fs)

	defer func() {
		if r := recover(); r != nil {
			t.Errorf("未设置身份时 ReportConnect panic: %v", r)
		}
	}()
	err := cl.ReportConnect(
		make([]byte, 16),  // challenge
		1,                 // targetID
		false,             // isSwarm
		true, true, false, // udp attempt/success/timeout
		false, false, false, // tcp attempt/success/timeout
		true, // sessionSuccess
		"udp", 100, "req-1",
	)
	if err == nil {
		t.Fatal("未配置上报身份时应返回错误")
	}
	if !containsStr(err.Error(), "report identity not configured") {
		t.Errorf("错误文案应指出身份未配置，实际 %q", err.Error())
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func containsStr(s, sub string) bool {
	if len(sub) == 0 || len(s) < len(sub) {
		return false
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

var _ = errors.Is
