package wire

import (
	"net"
	"testing"
)

func FuzzParseHeader(f *testing.F) {
	f.Add([]byte{'P', '2', 1, 0x10})
	f.Add([]byte{0, 0, 0, 0})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = ParseHeader(b) // 不得 panic
	})
}

func FuzzUnmarshalSign(f *testing.F) {
	f.Add([]byte{1, 0, 0, 0, 1, 0, 0, 0})
	f.Add([]byte{1, 0, 0, 0, 1, 0, 255, 255})
	f.Fuzz(func(t *testing.T, b []byte) {
		sf, err := UnmarshalSign(b)
		if err != nil {
			return
		}
		// 往返一致
		b2 := MarshalSign(sf, nil)
		sf2, err := UnmarshalSign(b2)
		if err != nil || sf2.ReqID != sf.ReqID || sf2.Type != sf.Type {
			t.Fatalf("sign roundtrip broken: %v %+v %+v", err, sf, sf2)
		}
	})
}

func FuzzAddrCodec(f *testing.F) {
	f.Add([]byte{4, 1, 2, 3, 4, 0x39, 0x30})
	f.Add([]byte{6, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 0x39, 0x30})
	f.Add([]byte{9, 1, 2})
	f.Fuzz(func(t *testing.T, b []byte) {
		r := NewRd(b)
		a := r.Addr()
		if r.Err() != nil || a == nil {
			return
		}
		if a.IP == nil || a.Port < 0 {
			t.Fatalf("bad addr decoded: %+v", a)
		}
		_ = net.UDPAddr{IP: a.IP, Port: a.Port}
	})
}

func FuzzRdStr(f *testing.F) {
	f.Add([]byte{2, 0, 'a', 'b'})
	f.Add([]byte{255, 255})
	f.Fuzz(func(t *testing.T, b []byte) {
		r := NewRd(b)
		_ = r.Str()
		_ = r.Err()
	})
}
