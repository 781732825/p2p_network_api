package signaling

import (
	"errors"
	"net"
	"testing"

	"p2p/pkg/wire"
)

// 回归：signaling 包此前近零单测（仅 1 个非 fuzz 测试）。
// 这里覆盖连接应答解析、服务器拒绝错误映射与探测子类型校验。

func TestDecodeConnectResponseErrorPath(t *testing.T) {
	// 服务器拒绝：非空 msg 即错误
	_, _, err := decodeConnectResponse(wire.NewBuf(16).Str("no such device").Bytes())
	if err == nil || err.Error() != "no such device" {
		t.Fatalf("err = %v, want server message", err)
	}
	// msg 后还有尾随字节 = 畸形
	_, _, err = decodeConnectResponse(wire.NewBuf(16).Str("boom").U8(1).Bytes())
	if err == nil {
		t.Fatal("trailing bytes after error message must be malformed")
	}
	// 空 payload = 读取不足
	if _, _, err = decodeConnectResponse(nil); err == nil {
		t.Fatal("empty payload must fail")
	}
}

func TestDecodeConnectResponseCands(t *testing.T) {
	b := wire.NewBuf(64).Str("") // 空 msg（U16 长度前缀 0）
	b = b.U8(wire.NATFullCone)
	b = b.U8(2)                              // 两个候选
	payload := append(b.Bytes(), CandPublic) // 每候选 = typ(1) + proto(1) + addr
	payload = wire.AppendCand(payload, &wire.Cand{
		Addr: net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 1000}, Proto: wire.ProtoUDP})
	payload = append(payload, CandLAN)
	payload = wire.AppendCand(payload, &wire.Cand{
		Addr: net.UDPAddr{IP: net.ParseIP("192.168.1.5"), Port: 2000}, Proto: wire.ProtoTCP})
	nat, cands, err := decodeConnectResponse(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if nat != wire.NATFullCone {
		t.Fatalf("nat = %d", nat)
	}
	if len(cands) != 2 || cands[0].Addr.Port != 1000 || cands[1].Proto != wire.ProtoTCP {
		t.Fatalf("cands = %+v", cands)
	}
}

func TestServerErrWrapsRefused(t *testing.T) {
	rsp := &wire.SignFrame{Payload: wire.NewBuf(16).Str("设备已封禁").Bytes()}
	err := serverErr(rsp)
	if !errors.Is(err, ErrServerRefused) {
		t.Fatalf("err = %v, want wrapped ErrServerRefused", err)
	}
	// 空 msg 且无尾随错误 = nil（非拒绝）
	if err := serverErr(&wire.SignFrame{Payload: wire.NewBuf(8).Str("").Bytes()}); err != nil {
		t.Fatalf("empty message must be nil, got %v", err)
	}
}

func TestValidNatSubTable(t *testing.T) {
	for _, v := range []byte{wire.NatSubNormal, wire.NatSubAltPort, wire.NatSubAltIP, wire.NatSubAltPortProbe} {
		if !validNatSub(v) {
			t.Fatalf("validNatSub(%d) = false", v)
		}
	}
	if validNatSub(99) {
		t.Fatal("invalid subtype must be rejected")
	}
}

func TestClockOffsetAppliesToNowUnix(t *testing.T) {
	c := &Client{}
	before := c.NowUnix()
	c.SetClockOffset(120)
	after := c.NowUnix()
	if after-before < 119 || after-before > 121 {
		t.Fatalf("clock offset not applied: before=%d after=%d", before, after)
	}
}
