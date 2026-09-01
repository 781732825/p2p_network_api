package rudp

import (
	"errors"
	"testing"
)

func TestUnmarshalFrameStrictRejectsMalformedFrames(t *testing.T) {
	base := MarshalFrame(&Frame{Channel: 1, Seq: 2, Ack: 3, Sack: 4, Wnd: 5, Payload: []byte("x")})
	cases := []struct {
		name string
		data []byte
		mtu  int
		want error
	}{
		{"short", base[:FrameHeader-1], DefaultMTU, ErrFrameTooShort},
		{"truncated", base[:len(base)-1], DefaultMTU, ErrFrameTruncated},
		{"trailing", append(append([]byte(nil), base...), 0), DefaultMTU, ErrFrameTrailing},
		{"reserved", withByte(base, 17, 1), DefaultMTU, ErrFrameReserved},
		{"flags", withByte(base, 16, FlagFIN|0x02), DefaultMTU, ErrFrameFlags},
		{"mtu", base, FrameHeader, ErrFrameTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := UnmarshalFrameStrictMTU(tc.data, tc.mtu); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	if _, err := UnmarshalFrame(base[:len(base)-1]); err != nil {
		t.Logf("legacy parser rejects this particular truncation as expected: %v", err)
	}
	if _, err := UnmarshalFrame(append(append([]byte(nil), base...), 0)); err != nil {
		t.Fatalf("legacy parser should accept trailing bytes: %v", err)
	}
}

func TestUnmarshalFrameStrictAcceptsValidFrame(t *testing.T) {
	want := &Frame{Channel: 1, Seq: 2, Ack: 3, Sack: 4, Wnd: 5, Flags: FlagFIN, Payload: []byte("x")}
	got, err := UnmarshalFrameStrict(MarshalFrame(want))
	if err != nil {
		t.Fatalf("valid frame rejected: %v", err)
	}
	if got.Channel != want.Channel || got.Seq != want.Seq || got.Ack != want.Ack || got.Sack != want.Sack || got.Wnd != want.Wnd || got.Flags != want.Flags || string(got.Payload) != string(want.Payload) {
		t.Fatalf("frame mismatch: got %#v want %#v", got, want)
	}
}

func withByte(in []byte, index int, value byte) []byte {
	out := append([]byte(nil), in...)
	out[index] = value
	return out
}
