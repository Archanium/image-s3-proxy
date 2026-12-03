package accesslog

import (
	"context"
	"testing"
)

func TestStats_CountsS3GetsByOutcome(t *testing.T) {
	s := NewStats()
	s.CountS3Get(S3GetOK)
	s.CountS3Get(S3GetNotFound)
	s.CountS3Get(S3GetNotFound)
	s.CountS3Get(S3GetError)
	s.AddS3Retries(2)
	s.AddS3Retries(0)

	got := s.Snapshot()
	if got.S3GetCount != 4 || got.S3GetNotFound != 2 || got.S3GetErr != 1 || got.S3Retries != 2 {
		t.Errorf("snapshot = %+v, want count=4 notfound=2 err=1 retries=2", got)
	}
}

func TestStats_CandidatesOriginalKeyAndVariantHit(t *testing.T) {
	s := NewStats()
	s.CountCandidate()
	s.CountCandidate()
	s.SetOriginalKey("13/catalog/products/images/a.jpg")
	s.SetVariantHit(VariantHitMiss)
	s.SetVariantHit(VariantHitCache)

	got := s.Snapshot()
	if got.CandidatesTried != 2 {
		t.Errorf("CandidatesTried = %d, want 2", got.CandidatesTried)
	}
	if got.OriginalKey != "13/catalog/products/images/a.jpg" {
		t.Errorf("OriginalKey = %q", got.OriginalKey)
	}
	if got.VariantHit != VariantHitCache {
		t.Errorf("VariantHit = %q, want the later value %q", got.VariantHit, VariantHitCache)
	}
}

func TestStats_NilReceiverIsNoop(t *testing.T) {
	var s *Stats
	s.CountS3Get(S3GetOK)
	s.AddS3Retries(1)
	s.CountCandidate()
	s.SetOriginalKey("k")
	s.SetVariantHit(VariantHitCache)
	if got := s.Snapshot(); got != (StatsSnapshot{}) {
		t.Errorf("nil Stats snapshot = %+v, want zero", got)
	}
}

func TestStatsFromContext_RoundTripAndFallback(t *testing.T) {
	s := NewStats()
	ctx := WithStats(context.Background(), s)
	if StatsFromContext(ctx) != s {
		t.Error("StatsFromContext did not return the stored Stats")
	}
	// Without Stats the result is nil, and every method is a no-op on it.
	StatsFromContext(context.Background()).CountS3Get(S3GetOK)
}
