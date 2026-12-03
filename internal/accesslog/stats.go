package accesslog

import (
	"context"
	"sync"
	"time"
)

// S3GetOutcome classifies one S3 GetObject call for the access log.
type S3GetOutcome int

const (
	// S3GetOK is a GET that returned the object.
	S3GetOK S3GetOutcome = iota
	// S3GetNotFound is a GET that answered "no such key".
	S3GetNotFound
	// S3GetError is a GET that failed for any other reason (timeout,
	// connection reset, 5xx after the SDK gave up, ...).
	S3GetError
)

// Variant-hit values for the access log. They say where the requested
// variant came from before any resize happened.
const (
	// VariantHitCache means the variant was served from the cache bucket.
	VariantHitCache = "r2"
	// VariantHitOrigin means the variant was served from the origin bucket.
	VariantHitOrigin = "origin"
	// VariantHitMiss means no stored variant was found; the request went on
	// to resize (or to 404 when the original was missing too).
	VariantHitMiss = "miss"
)

// Stats collects per-request counters that explain where a request spent
// its time: how many S3 GETs it made and how they ended, how many SDK
// retries those GETs needed, how many candidate keys were tried for the
// original, which candidate hit, and where the variant came from.
//
// Like Timings it travels in the request context and every method is a
// no-op on a nil receiver, so callers never need a nil check.
type Stats struct {
	mu              sync.Mutex
	s3GetCount      int
	s3GetNotFound   int
	s3GetErr        int
	s3Retries       int
	candidatesTried int
	originalKey     string
	variantHit      string
	negativeHit     bool
	flightShared    bool
	resizeWait      time.Duration
}

// NewStats returns an empty Stats.
func NewStats() *Stats { return &Stats{} }

// CountS3Get records one S3 GetObject call and its outcome.
func (s *Stats) CountS3Get(outcome S3GetOutcome) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.s3GetCount++
	switch outcome {
	case S3GetNotFound:
		s.s3GetNotFound++
	case S3GetError:
		s.s3GetErr++
	}
}

// AddS3Retries adds n SDK retries (attempts beyond the first).
func (s *Stats) AddS3Retries(n int) {
	if s == nil || n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.s3Retries += n
}

// CountCandidate records that one more candidate key for the original was
// tried.
func (s *Stats) CountCandidate() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.candidatesTried++
}

// SetOriginalKey records the candidate key the original was found under.
func (s *Stats) SetOriginalKey(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.originalKey = key
}

// SetVariantHit records where the variant came from (VariantHitCache,
// VariantHitOrigin or VariantHitMiss). A later call overwrites an earlier
// one, so a miss on the raw key followed by a hit on the normalized key
// logs the hit.
func (s *Stats) SetVariantHit(v string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.variantHit = v
}

// SetNegativeHit records that the request was answered from the negative
// cache (a recently seen missing image) without asking S3.
func (s *Stats) SetNegativeHit() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.negativeHit = true
}

// SetFlightShared records that the request waited for another request's
// identical resize instead of running its own. Its S3 counters are then
// zero; the request that ran the resize carries them.
func (s *Stats) SetFlightShared() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flightShared = true
}

// AddResizeWait adds time spent waiting for a resize slot.
func (s *Stats) AddResizeWait(d time.Duration) {
	if s == nil || d <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resizeWait += d
}

// StatsSnapshot is a copy of the counters, safe to read without locking.
type StatsSnapshot struct {
	S3GetCount      int
	S3GetNotFound   int
	S3GetErr        int
	S3Retries       int
	CandidatesTried int
	OriginalKey     string
	VariantHit      string
	NegativeHit     bool
	FlightShared    bool
	ResizeWait      time.Duration
}

// Snapshot returns a copy of the current counters.
func (s *Stats) Snapshot() StatsSnapshot {
	if s == nil {
		return StatsSnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return StatsSnapshot{
		S3GetCount:      s.s3GetCount,
		S3GetNotFound:   s.s3GetNotFound,
		S3GetErr:        s.s3GetErr,
		S3Retries:       s.s3Retries,
		CandidatesTried: s.candidatesTried,
		OriginalKey:     s.originalKey,
		VariantHit:      s.variantHit,
		NegativeHit:     s.negativeHit,
		FlightShared:    s.flightShared,
		ResizeWait:      s.resizeWait,
	}
}

type statsCtxKey struct{}

// WithStats returns a copy of ctx that carries s.
func WithStats(ctx context.Context, s *Stats) context.Context {
	return context.WithValue(ctx, statsCtxKey{}, s)
}

// StatsFromContext returns the *Stats stored in ctx, or nil when none is
// present (worker goroutines, unit tests without the middleware). Every
// method is a no-op on nil, so callers need no check.
func StatsFromContext(ctx context.Context) *Stats {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(statsCtxKey{}).(*Stats)
	return s
}
