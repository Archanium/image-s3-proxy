package server

import (
	"context"
	"time"

	"image-proxy/internal/accesslog"
)

// The negative cache holds two kinds of keys. A request key (the URL path)
// lets a repeated request skip even the variant read. An original key (the
// first candidate for the source) lets another size of the same missing
// image skip the candidate lookup.
func negRequestKey(key string) string  { return "req:" + key }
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

// rememberMissing records that requestKey ended in "original not found"
// after every candidate, starting with firstCandidate, answered "not
// found". Failed reads (timeouts, 5xx) are never remembered.
func (s *Server) rememberMissing(requestKey, firstCandidate string) {
	s.negative.Add(negRequestKey(requestKey))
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
