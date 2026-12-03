package server

import (
	"context"
	"log"
	"time"

	"image-proxy/internal/accesslog"
)

// defaultOriginWriteSlots bounds how many origin writes may run after their
// responses at once. Each holds the variant's bytes until it finishes.
const defaultOriginWriteSlots = 32

// backgroundWriteTimeout caps one origin write made after the response as
// a whole. The S3 client's own S3_TIMEOUT still applies to the call
// inside it, so this only matters when S3_TIMEOUT is longer or off.
const backgroundWriteTimeout = 30 * time.Second

// writeOriginLater writes a variant to the origin bucket after the response
// has been sent. When every slot is taken it writes now instead, inside
// the request, so a burst slows down rather than dropping copies. Failures
// are logged with the request's correlation id.
func (s *Server) writeOriginLater(ctx context.Context, key string, data []byte, contentType string) {
	correlationID := accesslog.CorrelationIDFromContext(ctx)
	select {
	case s.originWriteSlots <- struct{}{}:
	default:
		log.Printf("origin write for %s runs in the request: all %d background slots are busy (correlationId=%s)",
			key, cap(s.originWriteSlots), correlationID)
		if err := s.time(ctx, "s3-put-origin", func() error {
			return s.originClient.Put(ctx, key, data, contentType)
		}); err != nil {
			log.Printf("dual-write origin failed for %s (correlationId=%s): %v", key, correlationID, err)
		}
		return
	}
	s.startPending(key)
	go func() {
		defer s.endPending(key)
		defer func() { <-s.originWriteSlots }()
		bg, cancel := context.WithTimeout(context.Background(), backgroundWriteTimeout)
		defer cancel()
		if err := s.originClient.Put(bg, key, data, contentType); err != nil {
			log.Printf("dual-write origin failed for %s (correlationId=%s): %v", key, correlationID, err)
		}
	}()
}

// startPending registers a write that runs after its response, so Drain
// waits for it and can name it; endPending unregisters it.
func (s *Server) startPending(key string) {
	s.backfills.Add(1)
	s.pendingMu.Lock()
	if s.pending == nil {
		s.pending = make(map[string]int)
	}
	s.pending[key]++
	s.pendingMu.Unlock()
}

func (s *Server) endPending(key string) {
	s.pendingMu.Lock()
	if s.pending[key]--; s.pending[key] <= 0 {
		delete(s.pending, key)
	}
	s.pendingMu.Unlock()
	s.backfills.Done()
}

// pendingKeys returns how many writes are still running after their
// responses, and up to max of their keys.
func (s *Server) pendingKeys(max int) (int, []string) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	n := 0
	keys := make([]string, 0, max)
	for k, c := range s.pending {
		n += c
		if len(keys) < max {
			keys = append(keys, k)
		}
	}
	return n, keys
}

// Drain waits until every write started after a response (origin writes
// and cache backfills) has finished, or ctx ends. Call it after the HTTP
// server has stopped accepting requests. Prewarm batches, queued or
// running, are not waited for: they are lost on shutdown.
//
// When ctx ends first, Drain logs how many writes were still running and
// some of their keys.
func (s *Server) Drain(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.backfills.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		n, keys := s.pendingKeys(10)
		log.Printf("Drain: %d writes still running at shutdown, e.g. %v", n, keys)
		return ctx.Err()
	}
}
