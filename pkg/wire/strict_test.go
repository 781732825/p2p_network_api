package wire

import (
	"errors"
	"net"
	"testing"
)

func TestCheckedSignFrameRejectsShortTrailingAndOversize(t *testing.T) {
	frame := &SignFrame{ReqID: 7, Type: SigLoginReq, Payload: []byte("payload")}
	encoded, err := MarshalSignChecked(frame, nil)
	if err != nil {
		t.Fatalf("MarshalSignChecked: %v", err)
	}
	if _, err := UnmarshalSignStrict(encoded[:SignFrameHdr-1]); !errors.Is(err, ErrShortPacket) {
		t.Fatalf("short frame error = %v, want %v", err, ErrShortPacket)
	}
	if _, err := UnmarshalSignStrict(encoded[:len(encoded)-1]); !errors.Is(err, ErrShortPacket) {
		t.Fatalf("truncated frame error = %v, want %v", err, ErrShortPacket)
	}
	trailing := append(append([]byte(nil), encoded...), 0)
	if _, err := UnmarshalSignStrict(trailing); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("trailing frame error = %v, want %v", err, ErrTrailingData)
	}
	if _, err := UnmarshalSign(trailing); err != nil {
		t.Fatalf("legacy parser should accept trailing bytes: %v", err)
	}
	if _, err := MarshalSignChecked(&SignFrame{Payload: make([]byte, 1<<16)}, nil); !errors.Is(err, ErrSignFrameTooLarge) {
		t.Fatalf("oversize encode error = %v, want %v", err, ErrSignFrameTooLarge)
	}
}

func TestSealSignStrictNonceLength(t *testing.T) {
	for _, nonce := range [][]byte{nil, make([]byte, 15), make([]byte, 17)} {
		if _, err := SealSignStrict([]byte("payload"), "secret", 1, nonce); !errors.Is(err, ErrInvalidNonce) {
			t.Fatalf("nonce length %d error = %v, want %v", len(nonce), err, ErrInvalidNonce)
		}
	}
	sealed, err := SealSignStrict([]byte("payload"), "secret", 1, make([]byte, SecNonceSize))
	if err != nil {
		t.Fatalf("valid nonce rejected: %v", err)
	}
	if len(sealed) != len("payload")+SecTailSize {
		t.Fatalf("sealed length = %d, want %d", len(sealed), len("payload")+SecTailSize)
	}
}

func TestCheckedCandidatesValidateProtoCountAndAddressFamily(t *testing.T) {
	valid := []Cand{{Addr: net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}, Proto: ProtoUDP}}
	encoded, err := AppendCandsChecked(nil, valid)
	if err != nil {
		t.Fatalf("AppendCandsChecked: %v", err)
	}
	decoded, err := ParseCandsStrict(encoded)
	if err != nil || len(decoded) != 1 || decoded[0].Proto != ProtoUDP {
		t.Fatalf("ParseCandsStrict = %#v, %v", decoded, err)
	}
	if _, err := AppendCandChecked(nil, &Cand{Addr: valid[0].Addr, Proto: 99}); !errors.Is(err, ErrInvalidCandidateProto) {
		t.Fatalf("unknown proto error = %v, want %v", err, ErrInvalidCandidateProto)
	}
	if _, err := AppendCandChecked(nil, &Cand{Addr: net.UDPAddr{IP: net.IP{1, 2, 3}, Port: 1}, Proto: ProtoUDP}); !errors.Is(err, ErrInvalidAddressFamily) {
		t.Fatalf("bad address family error = %v, want %v", err, ErrInvalidAddressFamily)
	}
	many := make([]Cand, 256)
	if _, err := AppendCandsChecked(nil, many); !errors.Is(err, ErrInvalidCandidateCount) {
		t.Fatalf("candidate count error = %v, want %v", err, ErrInvalidCandidateCount)
	}
	badProto := append([]byte{1, 9}, encoded[2:]...)
	if _, err := ParseCandsStrict(badProto); !errors.Is(err, ErrInvalidCandidateProto) {
		t.Fatalf("strict decode proto error = %v, want %v", err, ErrInvalidCandidateProto)
	}
	if _, err := ParseCandsStrict(append(append([]byte(nil), encoded...), 0)); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("candidate trailing error = %v, want %v", err, ErrTrailingData)
	}
}
