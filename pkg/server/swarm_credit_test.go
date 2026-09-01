package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"p2p/pkg/secure"
)

func resetCreditGlobals() {
	uploadMu.Lock()
	uploadStats = make(map[uint32]*uploadStat)
	deviceIPs = make(map[uint32]string)
	uploadMu.Unlock()
}

func newCreditTestServer(sameIP bool, id uint32, pub ed25519.PublicKey) *Server {
	fc := defaultConfig()
	fc.CreditSameIP = sameIP
	fc.UploadReset = "none"
	fc.UploadResetDays = 0
	s := &Server{
		devices:       map[uint32]*device{},
		swarmRegistry: newSwarmRegistry(),
		closed:        make(chan struct{}),
	}
	s.fcPtr.Store(fc)
	s.devices[id] = &device{rec: DeviceRecord{ID: id, Pub: hex.EncodeToString(pub)}}
	return s
}

func creditRequest(t *testing.T, s *Server, priv ed25519.PrivateKey, downloader, seeder uint32, fileKey, group, requestID string, bytesN uint64) (int, map[string]any) {
	t.Helper()
	ts := time.Now().Unix()
	sig := secure.CreditSig(priv, fileKey, group, downloader, seeder, bytesN, ts, requestID)
	body := map[string]any{
		"file_key": fileKey, "group": group, "downloader_id": downloader,
		"seeder_id": seeder, "credit_bytes": bytesN, "request_id": requestID,
		"ts": ts, "device_sig": hex.EncodeToString(sig),
	}
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/swarm/credit", bytes.NewReader(data))
	r.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	s.swarmCredit(w, r, "")
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestCreditEndpointMounted(t *testing.T) {
	fc := defaultConfig()
	fc.UploadReset = "none"
	s := &Server{swarmRegistry: newSwarmRegistry(), closed: make(chan struct{})}
	s.fcPtr.Store(fc)
	mux := http.NewServeMux()
	s.mountSwarmEndpoints(mux)
	r := httptest.NewRequest(http.MethodGet, "/swarm/credit", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("credit GET status=%d want=%d", w.Code, http.StatusMethodNotAllowed)
	}
}

func TestCreditUploadSameIPAndIdempotency(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	const downloader, seeder = 10, 20
	fileKey := hex.EncodeToString(bytes.Repeat([]byte{1}, 32))
	for _, tc := range []struct {
		name string
		same bool
		want uint64
	}{
		{"exclude", false, 0},
		{"include", true, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetCreditGlobals()
			t.Cleanup(resetCreditGlobals)
			s := newCreditTestServer(tc.same, downloader, priv.Public().(ed25519.PublicKey))
			s.devices[seeder] = &device{rec: DeviceRecord{ID: seeder, Pub: hex.EncodeToString(priv.Public().(ed25519.PublicKey))}}
			s.swarmRegistry.registerManifestErr(swarmManifestJSON{FileKey: fileKey, Group: "g", Size: 1, ChunkSize: 1, ChunkHashes: []string{"x"}}, "g")
			s.swarmRegistry.announce(fileKey, seeder, "127.0.0.1", []byte{1}, 0, 0, 0, 0)
			noteDeviceIP(seeder, "127.0.0.1")
			code, out := creditRequest(t, s, priv, downloader, seeder, fileKey, "g", "req-1", 100)
			if code != http.StatusOK || out["ok"] != tc.same {
				t.Fatalf("credit response code=%d body=%v", code, out)
			}
			code, out = creditRequest(t, s, priv, downloader, seeder, fileKey, "g", "req-1", 100)
			if code != http.StatusOK || out["duplicate"] != true {
				t.Fatalf("duplicate response code=%d body=%v", code, out)
			}
			if got := uploadedTotal(seeder, 0); got != tc.want {
				t.Fatalf("uploaded=%d want=%d", got, tc.want)
			}
		})
	}
}

func TestCreditRejectsInvalidSeederAndSignature(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	const downloader, seeder = 11, 22
	fileKey := hex.EncodeToString(bytes.Repeat([]byte{2}, 32))
	s := newCreditTestServer(true, downloader, priv.Public().(ed25519.PublicKey))
	s.swarmRegistry.registerManifestErr(swarmManifestJSON{FileKey: fileKey, Group: "g", Size: 1, ChunkSize: 1, ChunkHashes: []string{"x"}}, "g")
	if code, _ := creditRequest(t, s, priv, downloader, seeder, fileKey, "g", "bad-seeder", 100); code != http.StatusForbidden {
		t.Fatalf("unknown seeder status=%d", code)
	}
	s.devices[seeder] = &device{rec: DeviceRecord{ID: seeder, Pub: hex.EncodeToString(priv.Public().(ed25519.PublicKey))}}
	s.swarmRegistry.announce(fileKey, seeder, "127.0.0.1", []byte{1}, 0, 0, 0, 0)
	code, _ := creditRequest(t, s, priv, downloader, seeder, fileKey, "g", "valid", 100)
	if code != http.StatusOK {
		t.Fatalf("valid credit status=%d", code)
	}
}
