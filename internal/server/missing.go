package server

import (
	"context"
	"time"

	"image-proxy/internal/accesslog"
)

// The negative cache holds originals: the first candidate key of a source
// that every candidate reported missing. It is consulted only after the
// variant read missed, so a variant rendered in the meantime is served,
// and another size of the same missing image skips the candidate lookup.
func negOriginalKey(key string) string { return "orig:" + key }

// knownMissing reports whether k is in the negative cache, and logs it as
// the request's negative_hit.
func (s *Server) knownMissing(ctx context.Context, k string) bool {
	if !s.negative.Has(k) {
		return false
	}
	accesslog.StatsFromContext(ctx).SetNegativeHit()
	return true
}

// rememberMissing records that every candidate for an original, starting
// with firstCandidate, answered "not found". Failed reads (timeouts, 5xx)
// are never remembered.
func (s *Server) rememberMissing(firstCandidate string) {
	s.negative.Add(negOriginalKey(firstCandidate))
}

// detachedContext keeps a context's values (the request's timings and
// stats) but not its deadline or cancellation.
type detachedContext struct{ parent context.Context }

func detach(ctx context.Context) context.Context { return detachedContext{ctx} }

func (detachedContext) Deadline() (time.Time, bool)         { return time.Time{}, false }
func (detachedContext) Done() <-chan struct{}               { return nil }
func (detachedContext) Err() error                          { return nil }
func (d detachedContext) Value(key interface{}) interface{} { return d.parent.Value(key) }
