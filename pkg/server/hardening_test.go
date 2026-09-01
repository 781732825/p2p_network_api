package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestChallengeClaimLifecycle(t *testing.T) {
	ch := &challenge{}
	h := sha256.Sum256([]byte("request"))
	if _, _, owned, ok := claimChallenge(ch, h); !ok || !owned {
		t.Fatal("first claim should own challenge")
	}
	if _, _, owned, ok := claimChallenge(ch, h); !ok || owned {
		t.Fatal("duplicate processing claim should not own challenge")
	}
	other := sha256.Sum256([]byte("other"))
	if _, _, _, ok := claimChallenge(ch, other); ok {
		t.Fatal("different request must conflict")
	}
	abortChallenge(ch)
	if _, _, owned, ok := claimChallenge(ch, h); !ok || !owned {
		t.Fatal("aborted claim should be reusable")
	}
	resp := []byte("response")
	completeChallenge(ch, resp)
	got, _, owned, ok := claimChallenge(ch, h)
	if !ok || owned || !bytes.Equal(got, resp) {
		t.Fatalf("authorized duplicate = %q owned=%v ok=%v", got, owned, ok)
	}
}

func TestManifestConflictRejected(t *testing.T) {
	r := newSwarmRegistry()
	key := hex.EncodeToString(make([]byte, sha256.Size))
	base := swarmManifestJSON{FileKey: key, Group: "g", URL: "http://x/a", Size: 10, ChunkSize: 10, ChunkHashes: []string{"hash"}}
	if err := r.registerManifestErr(base, "g"); err != "" {
		t.Fatalf("initial manifest: %s", err)
	}
	changed := base
	changed.URL = "http://x/changed"
	if err := r.registerManifestErr(changed, "g"); err == "" {
		t.Fatal("changed manifest should be rejected")
	}
	if err := r.registerManifestErr(base, "g"); err != "" {
		t.Fatalf("equivalent manifest should remain allowed: %s", err)
	}
}

func TestValidBitmapBoundaries(t *testing.T) {
	if !validBitmap([]byte{0x07}, 3) {
		t.Fatal("valid bitmap rejected")
	}
	if validBitmap([]byte{0x08}, 3) {
		t.Fatal("bitmap tail bits accepted")
	}
	if validBitmap([]byte{0, 0}, 8) {
		t.Fatal("oversized bitmap accepted")
	}
}
