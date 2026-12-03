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

// backgroundWriteTimeout caps one origin write made after the response, on
// top of the S3 client's own per-call timeout.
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
		if err := s.time(ctx, "s3-put-origin", func() error {
			return s.originClient.Put(ctx, key, data, contentType)
		}); err != nil {
			log.Printf("dual-write origin failed for %s (correlationId=%s): %v", key, correlationID, err)
		}
		return
	}
	s.backfills.Add(1)
	go func() {
		defer s.backfills.Done()
		defer func() { <-s.originWriteSlots }()
		bg, cancel := context.WithTimeout(context.Background(), backgroundWriteTimeout)
		defer cancel()
		if err := s.originClient.Put(bg, key, data, contentType); err != nil {
			log.Printf("dual-write origin failed for %s (correlationId=%s): %v", key, correlationID, err)
		}
	}()
}

// Drain waits until every write started after a response (origin writes
// and cache backfills) has finished, or ctx ends. Call it after the HTTP
// server has stopped accepting requests.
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
		return ctx.Err()
	}
}
