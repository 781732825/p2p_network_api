package session

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"testing"
	"time"

	"p2p/pkg/endpoint"
	"p2p/pkg/rudp"
	"p2p/pkg/secure"
	"p2p/pkg/wire"
)

type sessionTestTransport struct {
	packets chan []byte
}

func newSessionTestTransport() *sessionTestTransport {
	return &sessionTestTransport{packets: make(chan []byte, 8)}
}

func (tr *sessionTestTransport) WriteTo(b []byte, _ net.Addr) error {
	tr.packets <- append([]byte(nil), b...)
	return nil
}

func (*sessionTestTransport) AddSink(uint32, endpoint.DataSink)         {}
func (*sessionTestTransport) RemoveSink(uint32)                         {}
func (*sessionTestTransport) LocalAddr() net.Addr                       { return testAddr("local") }
func (*sessionTestTransport) SetHSHandler(func(byte, []byte, net.Addr)) {}
func (*sessionTestTransport) Mode() string                              { return "udp" }

type testAddr string

func (a testAddr) Network() string { return "test" }
func (a testAddr) String() string  { return string(a) }

func TestReadCtrlFrameRejectsUint32LengthBeforeIntConversion(t *testing.T) {
	var hdr [ctrlHdrSz]byte
	binary.LittleEndian.PutUint32(hdr[6:], ^uint32(0))

	got, err := readCtrlFrame(bytes.NewReader(hdr[:]))
	if got != nil {
		t.Fatal("oversized control frame returned a frame")
	}
	if err == nil {
		t.Fatal("oversized control frame was accepted")
	}
}

func TestReadCtrlFrameAcceptsMaxConfiguredPayload(t *testing.T) {
	payload := bytes.Repeat([]byte{0xa5}, ctrlFrameMax)
	frameBytes := make([]byte, ctrlHdrSz+len(payload))
	binary.LittleEndian.PutUint32(frameBytes[6:], uint32(len(payload)))
	copy(frameBytes[ctrlHdrSz:], payload)

	got, err := readCtrlFrame(bytes.NewReader(frameBytes))
	if err != nil {
		t.Fatalf("read max control frame: %v", err)
	}
	if got == nil || len(got.Payload) != ctrlFrameMax {
		t.Fatalf("max control frame payload length = %d, want %d", len(got.Payload), ctrlFrameMax)
	}
}

func TestParseSwarmChunkRequestRequiresExactLength(t *testing.T) {
	calls := 0
	s := &Session{swarmProvider: func(string, int, string) ([]byte, error) {
		calls++
		return []byte("unexpected"), nil
	}}

	for _, n := range []int{0, swarmFileKeySize, swarmChunkReqSize - 1, swarmChunkReqSize + 1} {
		s.serveSwarmChunk(make([]byte, n))
	}
	if calls != 0 {
		t.Fatalf("malformed swarm requests called provider %d times", calls)
	}

	payload := make([]byte, swarmChunkReqSize)
	binary.LittleEndian.PutUint32(payload[swarmFileKeySize:], 7)
	fileKey, chunkIndex, ok := parseSwarmChunkRequest(payload)
	if !ok || fileKey != fmt.Sprintf("%x", bytes.Repeat([]byte{0}, swarmFileKeySize)) || chunkIndex != 7 {
		t.Fatalf("valid swarm request parsed as (%q, %d, %v)", fileKey, chunkIndex, ok)
	}
}

func TestDeliverSwarmChunkRespRequiresExactDataLength(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, swarmFileKeySize)
	req := make([]byte, swarmChunkReqSize)
	copy(req, key)
	binary.LittleEndian.PutUint32(req[swarmFileKeySize:], 3)

	newSession := func() (*Session, chan []byte) {
		ch := make(chan []byte, 1)
		return &Session{swarmReqWait: map[string]chan []byte{string(req): ch}}, ch
	}

	for _, resp := range [][]byte{
		func() []byte {
			resp := append(append([]byte(nil), req...), make([]byte, swarmChunkLenSize)...)
			binary.LittleEndian.PutUint32(resp[swarmChunkReqSize:], 1)
			return resp
		}(),
		func() []byte {
			resp := append(append([]byte(nil), req...), make([]byte, swarmChunkLenSize+1)...)
			binary.LittleEndian.PutUint32(resp[swarmChunkReqSize:], 2)
			return resp
		}(),
	} {
		s := &Session{swarmReqWait: map[string]chan []byte{string(req): make(chan []byte, 1)}}
		s.deliverSwarmChunkResp(resp)
		select {
		case <-s.swarmReqWait[string(req)]:
			t.Fatal("malformed swarm response was delivered")
		default:
		}
	}

	s, ch := newSession()
	data := []byte("ok")
	resp := append(append(append([]byte(nil), req...), make([]byte, swarmChunkLenSize)...), data...)
	binary.LittleEndian.PutUint32(resp[swarmChunkReqSize:], uint32(len(data)))
	s.deliverSwarmChunkResp(resp)
	select {
	case got := <-ch:
		if !bytes.Equal(got, data) {
			t.Fatalf("delivered data = %q, want %q", got, data)
		}
	case <-time.After(time.Second):
		t.Fatal("valid swarm response was not delivered")
	}
}

func TestServeSwarmChunkResponseDataLength(t *testing.T) {
	tr := newSessionTestTransport()
	key := bytes.Repeat([]byte{0x22}, secure.KeySize)
	cipher, err := secure.NewCipher(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{
		tr:         tr,
		remote:     testAddr("remote"),
		p:          Params{MTU: rudp.DefaultMTU},
		conns:      make(map[uint16]*rudp.Conn),
		closed:     make(chan struct{}),
		sendCipher: cipher,
		swarmProvider: func(fileKey string, chunkIndex int, group string) ([]byte, error) {
			if fileKey != fmt.Sprintf("%x", bytes.Repeat([]byte{0x33}, swarmFileKeySize)) || chunkIndex != 4 {

				t.Fatalf("provider args = (%q, %d)", fileKey, chunkIndex)
			}
			return []byte("chunk-data"), nil
		},
	}

	req := bytes.Repeat([]byte{0x33}, swarmFileKeySize)
	req = append(req, 4, 0, 0, 0)
	s.serveSwarmChunk(req)

	select {
	case packet := <-tr.packets:
		if len(packet) < wire.HeaderSz+12 {
			t.Fatalf("short response packet: %d", len(packet))
		}
		recvCipher, err := secure.NewCipher(key, 1)
		if err != nil {
			t.Fatal(err)
		}
		ctr := binary.LittleEndian.Uint64(packet[8:16])
		pt, err := recvCipher.Open(ctr, packet[16:], packet[4:16])
		if err != nil {
			t.Fatalf("open response packet: %v", err)
		}
		frame, err := rudp.UnmarshalFrame(pt)
		if err != nil {
			t.Fatalf("unmarshal response frame: %v", err)
		}
		ctrl, err := readCtrlFrame(bytes.NewReader(frame.Payload))
		if err != nil {
			t.Fatalf("read response control frame: %v", err)
		}
		if ctrl.Type != CtrlSwarmChunkResp {
			t.Fatalf("response type = %d, want %d", ctrl.Type, CtrlSwarmChunkResp)
		}
		if len(ctrl.Payload) != swarmChunkRespHeaderSize+len("chunk-data") {
			t.Fatalf("response payload length = %d", len(ctrl.Payload))
		}
		dataLen := binary.LittleEndian.Uint32(ctrl.Payload[swarmChunkReqSize:])
		if int(dataLen) != len(ctrl.Payload)-swarmChunkRespHeaderSize {
			t.Fatalf("response dataLen = %d, actual data = %d", dataLen, len(ctrl.Payload)-swarmChunkRespHeaderSize)
		}
	case <-time.After(time.Second):
		t.Fatal("swarm response was not sent")
	}

	if c := s.lookupConn(ChanControl); c != nil {
		c.Close()
	}
}

func TestDecryptHSConfirmationStrictV1Vector(t *testing.T) {
	const sessionID uint32 = 0x10203040
	body, key := encryptedHSConfirmation(t, sessionID, sessionID, "HS4")
	recv, err := secure.NewCipher(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := decryptHSConfirmation(recv, body, "HS4")
	if !ok || got != sessionID {
		t.Fatalf("valid HS4 confirmation = (%08x, %v)", got, ok)
	}
}

func TestDecryptHSConfirmationRejectsMalformedPlaintextAndIDs(t *testing.T) {
	const sessionID uint32 = 0x10203040
	cases := []struct {
		name     string
		innerID  uint32
		marker   string
		extra    []byte
		truncate int
	}{
		{name: "inner id mismatch", innerID: sessionID + 1, marker: "HS4"},
		{name: "plaintext too long", innerID: sessionID, marker: "HS4", extra: []byte("x")},
		{name: "plaintext too short", innerID: sessionID, marker: "HS4", truncate: 1},
		{name: "wrong marker", innerID: sessionID, marker: "HS3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, key := encryptedHSConfirmation(t, sessionID, tc.innerID, tc.marker, tc.extra...)
			if tc.truncate > 0 {
				body = body[:len(body)-tc.truncate]
			}
			recv, err := secure.NewCipher(key, 1)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := decryptHSConfirmation(recv, body, "HS4"); ok {
				t.Fatal("malformed HS4 confirmation was accepted")
			}
		})
	}
}

func encryptedHSConfirmation(t *testing.T, outerID, innerID uint32, marker string, extra ...byte) ([]byte, []byte) {
	t.Helper()
	key := bytes.Repeat([]byte{0x44}, secure.KeySize)
	sender, err := secure.NewCipher(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	plaintext := append(sessID4(innerID), []byte(marker)...)
	plaintext = append(plaintext, extra...)
	body := make([]byte, 12)
	binary.LittleEndian.PutUint32(body, outerID)
	binary.LittleEndian.PutUint64(body[4:], 1)
	body = append(body, sender.SealInto(nil, 1, plaintext, body)...)
	return body, key
}

func TestRUDPConnMTUBoundariesUsedBySession(t *testing.T) {
	for _, tc := range []struct {
		name string
		mtu  int
		want int
	}{
		{name: "default mtu", mtu: rudp.DefaultMTU, want: rudp.DefaultMTU - rudp.FrameHeader},
		{name: "below frame header uses minimum", mtu: rudp.FrameHeader - 1, want: 64},
		{name: "exact minimum", mtu: rudp.FrameHeader + 64, want: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := make(chan rudp.Frame, 1)
			conn := rudp.NewConn(1, rudp.Params{MTU: tc.mtu, InitialWindow: 1}, func(f rudp.Frame) {
				tx <- f
			})
			defer conn.Close()
			payload := bytes.Repeat([]byte{0x55}, tc.want)
			if n, err := conn.Write(payload); err != nil || n != len(payload) {
				t.Fatalf("write = (%d, %v), want (%d, nil)", n, err, len(payload))
			}
			select {
			case frame := <-tx:
				if frame.Payload == nil || len(frame.Payload) != tc.want {
					t.Fatalf("first payload length = %d, want %d", len(frame.Payload), tc.want)
				}
			case <-time.After(time.Second):
				t.Fatal("no RUDP frame emitted")
			}
		})
	}
}

var _ endpoint.PacketTransport = (*sessionTestTransport)(nil)
