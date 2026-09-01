package swarm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestParseContentRange(t *testing.T) {
	cases := []struct {
		in          string
		ok          bool
		s, e, total int64
	}{
		{"bytes 0-0/10", true, 0, 0, 10},
		{"bytes 10-19/100", true, 10, 19, 100},
		{"bytes 0-1/*", false, 0, 0, 0},
		{"bytes 1-0/10", false, 0, 0, 0},
		{"bytes 0-10/10", false, 0, 0, 0},
		{"", false, 0, 0, 0},
	}
	for _, tc := range cases {
		s, e, total, ok := parseContentRange(tc.in)
		if ok != tc.ok || s != tc.s || e != tc.e || total != tc.total {
			t.Errorf("parseContentRange(%q) = %d,%d,%d,%v", tc.in, s, e, total, ok)
		}
	}
}

func TestFetchRangeStrictValidation(t *testing.T) {
	data := []byte("0123456789")
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 2-5/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[2:6])
	}))
	defer good.Close()
	got, err := fetchRange(context.Background(), good.URL, 2, 4, int64(len(data)))
	if err != nil || !bytes.Equal(got, data[2:6]) {
		t.Fatalf("valid range failed: %v got=%q", err, got)
	}

	badRange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[:4])
	}))
	defer badRange.Close()
	if _, err := fetchRange(context.Background(), badRange.URL, 2, 4, int64(len(data))); err == nil {
		t.Fatal("mismatched Content-Range should fail")
	}

	full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer full.Close()
	if _, err := fetchRange(context.Background(), full.URL, 2, 4, int64(len(data))); err == nil {
		t.Fatal("200 full response must not be accepted as a range")
	}
}

func TestProbeRangeRequiresOneByteAndContentRange(t *testing.T) {
	data := []byte("abcdefgh")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Fatalf("probe range header = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 0-0/8")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[:1])
	}))
	defer srv.Close()
	cap := probeRange(context.Background(), http.DefaultClient, srv.URL)
	if !cap.supported || cap.total != int64(len(data)) {
		t.Fatalf("probe = %+v", cap)
	}
}

type fakeFetcher struct {
	mu     sync.Mutex
	id     uint32
	chunks map[int][]byte
	calls  []int
	bad    int
	good   int
	closed bool
	delay  time.Duration
}

func (f *fakeFetcher) RequestChunk(_ string, idx int, _ time.Duration) ([]byte, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, idx)
	return append([]byte(nil), f.chunks[idx]...), nil
}
func (f *fakeFetcher) Close()           { f.mu.Lock(); f.closed = true; f.mu.Unlock() }
func (f *fakeFetcher) ReportBad()       { f.mu.Lock(); f.bad++; f.mu.Unlock() }
func (f *fakeFetcher) ReportGood(n int) { f.mu.Lock(); f.good += n; f.mu.Unlock() }

func TestPeerSchedulerBitmapAndHealth(t *testing.T) {
	good := &peerHandle{id: 1, info: PeerInfo{Bitmap: []byte{0x01}}, fetcher: &fakeFetcher{}}
	unknown := &peerHandle{id: 2, info: PeerInfo{}, fetcher: &fakeFetcher{}}
	s := newPeerScheduler([]*peerHandle{unknown, good})
	got := s.candidates(0)
	if len(got) != 2 || got[0] != good {
		t.Fatalf("bitmap owner should be first: %#v", got)
	}
	s.success(good)
	s.failure(unknown, false)
	got = s.candidates(0)
	if len(got) == 0 || got[0] != good {
		t.Fatalf("healthy peer should outrank failed peer: %#v", got)
	}
}

func TestSwarmDownloaderUsesManifestWithoutHTTP(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 8)
	h := sha256.Sum256(data)
	chunkHash := sha256.Sum256(data[:4])
	chunkHash2 := sha256.Sum256(data[4:])
	fetch := &fakeFetcher{chunks: map[int][]byte{0: data[:4], 1: data[4:]}}
	cfg := DownloadConfig{
		URL:            "http://127.0.0.1:1/unreachable",
		FileKey:        hex.EncodeToString(h[:]),
		OutputPath:     filepath.Join(t.TempDir(), "out.bin"),
		ChunkSize:      4,
		ManifestSize:   int64(len(data)),
		ManifestHashes: []string{hex.EncodeToString(chunkHash[:]), hex.EncodeToString(chunkHash2[:])},
		PeerInfos:      []PeerInfo{{NodeID: 7, Bitmap: []byte{0x03}}},
		Dialer:         func(uint32, string) (ChunkFetcher, error) { return fetch, nil },
		NodeID:         99,
		Workers:        2,
	}
	if err := NewSwarmDownloader(cfg, nil).Run(); err != nil {
		t.Fatalf("manifest-only P2P failed: %v", err)
	}
	got, err := os.ReadFile(cfg.OutputPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("output mismatch: %v %q", err, got)
	}
}

func TestWholeFallbackWithoutContentLength(t *testing.T) {
	data := []byte("chunked-response-data")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "out.bin")
	tk := &DownloadTask{URL: srv.URL, OutputPath: out}
	if err := DownloadFile(tk, 1, nil); err != nil {
		t.Fatalf("whole fallback failed: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("whole output = %q, err=%v", got, err)
	}
}

func TestDownloadTaskCancellationCannotBecomeDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "4")
			return
		}
		once.Do(func() { close(started) })
		<-r.Context().Done()
	}))
	defer srv.Close()
	tk := &DownloadTask{URL: srv.URL, OutputPath: filepath.Join(t.TempDir(), "out.bin")}
	if err := tk.SetContext(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- DownloadFile(tk, 1, nil) }()
	select {
	case <-started:
		tk.Cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not stop download")
	}
	if tk.State() != "error" {
		t.Fatalf("cancelled task state = %q", tk.State())
	}
}
