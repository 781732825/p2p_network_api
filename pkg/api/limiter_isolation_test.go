package api

import (
	"testing"
)

// TestNodeLimiterIsolation verifies that per-node rate settings do not share
// buckets or overwrite another node's configuration.
func TestNodeLimiterIsolation(t *testing.T) {
	a := &Node{}
	b := &Node{}
	a.SetUploadLimit(100)
	b.SetUploadLimit(200)
	if a.getLimits() == b.getLimits() {
		t.Fatal("nodes must not share limiter")
	}
	a.SetDownloadLimit(300)
	b.SetDownloadLimit(400)
	if a.getLimits() == b.getLimits() {
		t.Fatal("nodes must keep independent limiters")
	}
}
