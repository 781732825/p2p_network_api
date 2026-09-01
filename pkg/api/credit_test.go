package api

import "testing"

func TestSwarmPeerCreditBuckets(t *testing.T) {
	m := &swarmPeerManager{
		nodeID:            1,
		creditPending:     make(map[uint32]uint64),
		creditPrefix:      "test",
		creditOutstanding: make(map[string]creditBatch),
	}
	if batch, ok := m.addCredit(10, 32*1024); ok || batch.bytes != 0 {
		t.Fatalf("first partial batch = %+v/%v", batch, ok)
	}
	if batch, ok := m.addCredit(20, 32*1024); ok || batch.bytes != 0 {
		t.Fatalf("different seeder must not combine buckets: %+v/%v", batch, ok)
	}
	if batch, ok := m.addCredit(10, 32*1024); !ok || batch.seederID != 10 || batch.bytes != 64*1024 {
		t.Fatalf("seeder 10 flush = %+v/%v", batch, ok)
	}
	batches := m.takeCredits()
	if len(batches) != 2 {
		t.Fatalf("expected two seeder batches, got %d", len(batches))
	}
	seen := map[uint32]uint64{}
	for _, b := range batches {
		seen[b.seederID] += b.bytes
	}
	if seen[10] != 64*1024 || seen[20] != 32*1024 {
		t.Fatalf("bucket totals = %#v", seen)
	}
	if batches[0].requestID == batches[1].requestID {
		t.Fatal("request IDs must be unique")
	}
}
