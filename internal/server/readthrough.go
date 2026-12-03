package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"image-proxy/internal/accesslog"
	"image-proxy/internal/types"
)

// defaultBackfillSlots bounds how many cache backfills may be in flight at
// once. A backfill holds the image bytes until the cache write finishes, so
// an unbounded number would let a burst of misses pile up memory. When every
// slot is taken the copy is skipped; the next miss for that key tries again.
const defaultBackfillSlots = 32

// backfillTimeout caps a single cache write made after the response.
const backfillTimeout = 30 * time.Second

// readCached is the "is this variant already rendered?" read used before
// resizing. It reads from the request's effective read client and, in live
// mode, falls back to the origin bucket when the cache does not answer.
//
// Live mode needs the fallback because variants rendered while the proxy
// ran in shadow or off mode were written only to the origin bucket. Without
// it every such variant would be rendered again from its original. A
// variant found in the origin after a clean cache miss is copied into the
// cache in the background, so the cache fills up with what is requested.
//
// The returned error follows the old single read: nil means serve the
// bytes, a not-found error means a clean miss (go on to resize), and any
// other error is a failed read the caller logs and falls through on.
//
// The outcome is recorded as the request's variant_hit: "r2" when the cache
// bucket answered, "origin" when the origin bucket did, "miss" otherwise.
func (s *Server) readCached(ctx context.Context, r *http.Request, key string) ([]byte, string, error) {
	stats := accesslog.StatsFromContext(ctx)
	readClient := s.effectiveReadClient(r)
	if s.readsThroughToOrigin(readClient) {
		data, contentType, fromOrigin, err := s.readThrough(ctx, key)
		switch {
		case err != nil:
			stats.SetVariantHit(accesslog.VariantHitMiss)
		case fromOrigin:
			stats.SetVariantHit(accesslog.VariantHitOrigin)
		default:
			stats.SetVariantHit(accesslog.VariantHitCache)
		}
		return data, contentType, err
	}
	var data []byte
	var contentType string
	err := s.time(ctx, "s3-get", func() error {
		var e error
		data, contentType, e = readClient.Get(ctx, key)
		return e
	})
	switch {
	case err != nil:
		stats.SetVariantHit(accesslog.VariantHitMiss)
	case readClient == s.cacheClient && s.cacheClient != s.originClient:
		stats.SetVariantHit(accesslog.VariantHitCache)
	default:
		stats.SetVariantHit(accesslog.VariantHitOrigin)
	}
	return data, contentType, err
}

// readOriginal reads an uploaded original (or a /files/ object) to resize
// or serve. In live mode it reads the cache first and copies an original
// found only in the origin into the cache, so the next size of the same
// image does not touch the origin. In off and shadow mode it reads the
// origin only, as before.
//
// The origin stays the source of truth: the catalog system writes new
// originals there, and the cache only ever holds copies of what was read.
// An original overwritten in the origin under the same key keeps its old
// copy in the cache; uploads get new file names, so that does not happen
// in practice.
func (s *Server) readOriginal(ctx context.Context, key string) ([]byte, string, error) {
	if s.mode == CacheModeLive && s.cacheClient != s.originClient {
		data, contentType, _, err := s.readThrough(ctx, key)
		return data, contentType, err
	}
	var data []byte
	var contentType string
	err := s.time(ctx, "s3-get", func() error {
		var e error
		data, contentType, e = s.originClient.Get(ctx, key)
		return e
	})
	return data, contentType, err
}

// readFirstOriginal tries candidate keys for an original in order and
// returns the first that resolves, along with that key. Each key tried is
// counted as the request's candidates_tried, and the key that hit is
// logged as original_key. When none resolves, the last error is returned,
// and allNotFound reports whether every candidate answered "not found".
// A failure of the primary storage ends the search with allNotFound
// false. A failure of only the legacy fallback bucket does not: the search
// goes on, and allNotFound is false if nothing is found.
//
// Only the first candidate may read through to the legacy fallback
// bucket, unless fallbackAllCandidates is set: the old bucket's images
// live under the primary key layout, so the later guesses only multiplied
// the S3 calls behind every 404.
func (s *Server) readFirstOriginal(ctx context.Context, keys []string) (data []byte, contentType, key string, allNotFound bool, err error) {
	stats := accesslog.StatsFromContext(ctx)
	allNotFound = true
	for i, k := range keys {
		stats.CountCandidate()
		readCtx := ctx
		if i > 0 && !s.fallbackAllCandidates {
			readCtx = types.WithoutFallback(ctx)
		}
		data, contentType, err = s.readOriginal(readCtx, k)
		if err == nil {
			stats.SetOriginalKey(k)
			return data, contentType, k, false, nil
		}
		if errors.Is(err, types.ErrFallbackUnavailable) {
			// The primary bucket answered "not found" for this candidate;
			// only the legacy bucket failed. The image may well be under a
			// later candidate, so go on, but it is no longer known to be
			// missing.
			allNotFound = false
			continue
		}
		if !isNotFoundErr(err) {
			// The primary storage failed (timeout, 5xx), so the later
			// candidates would most likely fail the same way, each after
			// its own timeout. Stop, and let the caller answer 503.
			return nil, "", "", false, err
		}
	}
	return nil, "", "", allNotFound && len(keys) > 0, err
}

// readThrough reads key from the cache, falls back to the origin when the
// cache misses or fails, and copies the object into the cache after a clean
// miss. fromOrigin reports whether the bytes came from the origin.
func (s *Server) readThrough(ctx context.Context, key string) (data []byte, contentType string, fromOrigin bool, err error) {
	err = s.time(ctx, "s3-get", func() error {
		var e error
		data, contentType, e = s.cacheClient.Get(ctx, key)
		return e
	})
	if err == nil {
		return data, contentType, false, nil
	}

	cacheMiss := isNotFoundErr(err)
	if !cacheMiss {
		log.Printf("cache bucket error for %s, reading origin instead: %v", key, err)
	}

	originErr := s.time(ctx, "s3-get-origin", func() error {
		var e error
		data, contentType, e = s.originClient.Get(ctx, key)
		return e
	})
	if originErr != nil {
		return nil, "", false, originErr
	}
	if cacheMiss {
		s.backfill(key, data, contentType)
	}
	return data, contentType, true, nil
}

// readsThroughToOrigin reports whether a read from readClient should fall
// back to the origin: only when it was the cache client, and the cache is a
// separate bucket.
func (s *Server) readsThroughToOrigin(readClient interface{}) bool {
	return s.mode == CacheModeLive &&
		s.cacheClient != s.originClient &&
		readClient == s.cacheClient
}

// backfill copies an object found in the origin into the cache after the
// response has been written. It never blocks the request.
func (s *Server) backfill(key string, data []byte, contentType string) {
	select {
	case s.backfillSlots <- struct{}{}:
	default:
		log.Printf("cache backfill skipped for %s: %d backfills already in flight", key, cap(s.backfillSlots))
		return
	}
	s.startPending(key)
	go func() {
		defer s.endPending(key)
		defer func() { <-s.backfillSlots }()
		ctx, cancel := context.WithTimeout(context.Background(), backfillTimeout)
		defer cancel()
		if err := s.cacheClient.Put(ctx, key, data, contentType); err != nil {
			log.Printf("cache backfill failed for %s: %v", key, err)
			return
		}
		log.Printf("cache backfill: copied %s from origin into the cache", key)
	}()
}

// waitBackfills blocks until every backfill started so far has finished.
// Used by tests.
func (s *Server) waitBackfills() {
	s.backfills.Wait()
}
