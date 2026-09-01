package signaling

import (
	"testing"

	"p2p/pkg/wire"
)

func FuzzDecodePunchReq(f *testing.F) {
	f.Add([]byte{1, 0, 0, 0, 4, 1, 2, 3, 4, 0x39, 0x30, 1, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 0, 0})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _, _, _, _, _, err := decodePunchReq(b)
		_ = err // 只要求不 panic
	})
}

func FuzzDecodeCands(f *testing.F) {
	f.Add([]byte{1, 0, 4, 1, 2, 3, 4, 0x39, 0x30})
	f.Add([]byte{255, 0, 4})
	f.Fuzz(func(t *testing.T, b []byte) {
		r := wire.NewRd(b)
		_, _ = decodeCandsStrict(r)
	})
}
