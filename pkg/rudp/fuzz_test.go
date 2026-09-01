package rudp

import "testing"

func FuzzUnmarshalFrame(f *testing.F) {
	f.Add([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Add([]byte{1, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 'x'})
	f.Add([]byte{1, 0})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		fr, err := UnmarshalFrame(b)
		if err != nil {
			return
		}
		// 往返一致
		b2 := MarshalFrame(fr)
		fr2, err := UnmarshalFrame(b2)
		if err != nil {
			t.Fatalf("remarshal failed to parse: %v", err)
		}
		if fr2.Channel != fr.Channel || fr2.Seq != fr.Seq || fr2.Ack != fr.Ack ||
			fr2.Sack != fr.Sack || fr2.Wnd != fr.Wnd || fr2.Flags != fr.Flags ||
			len(fr2.Payload) != len(fr.Payload) {
			t.Fatalf("frame roundtrip mismatch")
		}
	})
}
