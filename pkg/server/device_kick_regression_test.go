package server

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http/httptest"
	"testing"
	"time"
)

// TestApiDeviceKickClearsAddrIdx 回归测试：封禁设备必须同步清理 addrIdx，
// 否则旧地址重连仍被 lookupByAddrLocked 归因到该封禁设备。
func TestApiDeviceKickClearsAddrIdx(t *testing.T) {
	s := newOpsTestServer(defaultConfig())
	s.addrIdx = make(map[string]uint32)
	addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345}
	s.devices[7] = &device{rec: DeviceRecord{ID: 7}, addr: addr, lastSeen: time.Now()}
	s.addrIdx[addrKey(addr)] = 7

	body, _ := json.Marshal(idReq{ID: 7})
	rec := httptest.NewRecorder()
	s.apiDeviceKick(rec, httptest.NewRequest("POST", "/api/device/kick", bytes.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("kick status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !s.devices[7].banned {
		t.Fatal("设备应被标记封禁")
	}
	if s.devices[7].addr != nil {
		t.Fatal("封禁后应清除 addr")
	}
	if _, ok := s.addrIdx[addrKey(addr)]; ok {
		t.Fatal("封禁后 addrIdx 仍保留旧地址")
	}
	if got := s.lookupByAddrLocked(addr); got != nil {
		t.Fatalf("旧地址仍归因到设备 %d", got.rec.ID)
	}
}
