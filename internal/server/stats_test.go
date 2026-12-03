package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"image-proxy/internal/accesslog"
	"image-proxy/internal/types"
)

// getFrom answers Get from a key → body map; unknown keys are NoSuchKey.
func getFrom(objects map[string]string) func(ctx context.Context, key string) ([]byte, string, error) {
	return func(ctx context.Context, key string) ([]byte, string, error) {
		if b, ok := objects[key]; ok {
			return []byte(b), "image/jpeg", nil
		}
		return nil, "", errNoSuchKey()
	}
}

func resizeOK() *mockResizer {
	return &mockResizer{resizeFunc: func(data []byte, opts types.ImageOptions) ([]byte, string, error) {
		return []byte("resized"), "image/webp", nil
	}}
}

// serveWithStats runs one request with a Stats in its context, as the
// access-log middleware does, and returns the status and the stats.
func serveWithStats(t *testing.T, srv *Server, path string) (int, accesslog.StatsSnapshot) {
	t.Helper()
	st := accesslog.NewStats()
	req := httptest.NewRequest("GET", path, nil)
	req = req.WithContext(accesslog.WithStats(req.Context(), st))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	srv.waitBackfills()
	return w.Code, st.Snapshot()
}

func TestStats_VariantHitCandidatesAndOriginalKey(t *testing.T) {
	const variantPath = "/123/2/images/products/100/100/test-image.jpg.webp"
	const variantKey = "123/2/images/products/100/100/test-image.jpg.webp"
	candidates := originCandidateKeys("123", "products", "test-image.jpg", "webp")
	const altOriginal = "123/images/products/test-image.jpg"
	altIndex := -1
	for i, k := range candidates {
		if k == altOriginal {
			altIndex = i
		}
	}
	if altIndex < 1 {
		t.Fatalf("test setup: %s is not a later candidate in %v", altOriginal, candidates)
	}

	tests := []struct {
		name           string
		mode           CacheMode
		cache          map[string]string
		origin         map[string]string
		path           string
		wantStatus     int
		wantVariantHit string
		wantCandidates int
		wantOriginal   string
	}{
		{
			name:           "live: variant in the cache bucket",
			mode:           CacheModeLive,
			cache:          map[string]string{variantKey: "v"},
			origin:         map[string]string{},
			path:           variantPath,
			wantStatus:     http.StatusOK,
			wantVariantHit: accesslog.VariantHitCache,
		},
		{
			name:           "live: variant only in the origin bucket",
			mode:           CacheModeLive,
			cache:          map[string]string{},
			origin:         map[string]string{variantKey: "v"},
			path:           variantPath,
			wantStatus:     http.StatusOK,
			wantVariantHit: accesslog.VariantHitOrigin,
		},
		{
			name:           "off: variant in the single bucket",
			mode:           CacheModeOff,
			origin:         map[string]string{variantKey: "v"},
			path:           variantPath,
			wantStatus:     http.StatusOK,
			wantVariantHit: accesslog.VariantHitOrigin,
		},
		{
			name:           "miss: original found under a later candidate",
			mode:           CacheModeOff,
			origin:         map[string]string{altOriginal: "orig"},
			path:           variantPath,
			wantStatus:     http.StatusOK,
			wantVariantHit: accesslog.VariantHitMiss,
			wantCandidates: altIndex + 1,
			wantOriginal:   altOriginal,
		},
		{
			name:           "404: no candidate exists",
			mode:           CacheModeLive,
			cache:          map[string]string{},
			origin:         map[string]string{},
			path:           variantPath,
			wantStatus:     http.StatusNotFound,
			wantVariantHit: accesslog.VariantHitMiss,
			wantCandidates: len(candidates),
			wantOriginal:   "",
		},
		{
			// The group suffix makes the requested key differ from the
			// original's, so the first read misses and the file route runs.
			name:           "file route: one candidate",
			mode:           CacheModeOff,
			origin:         map[string]string{"123/files/7/manual.pdf": "pdf"},
			path:           "/123-shop/files/7/manual.pdf",
			wantStatus:     http.StatusOK,
			wantVariantHit: accesslog.VariantHitMiss,
			wantCandidates: 1,
			wantOriginal:   "123/files/7/manual.pdf",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin := &mockS3Client{getFunc: getFrom(tt.origin)}
			var srv *Server
			if tt.mode == CacheModeOff {
				srv = NewServer(origin, resizeOK(), nil, "")
			} else {
				cache := &mockS3Client{getFunc: getFrom(tt.cache)}
				srv = NewServerWithMode(origin, cache, tt.mode, resizeOK(), nil, "")
			}

			status, got := serveWithStats(t, srv, tt.path)
			if status != tt.wantStatus {
				t.Fatalf("status = %d, want %d", status, tt.wantStatus)
			}
			if got.VariantHit != tt.wantVariantHit {
				t.Errorf("variant_hit = %q, want %q", got.VariantHit, tt.wantVariantHit)
			}
			if got.CandidatesTried != tt.wantCandidates {
				t.Errorf("candidates_tried = %d, want %d", got.CandidatesTried, tt.wantCandidates)
			}
			if got.OriginalKey != tt.wantOriginal {
				t.Errorf("original_key = %q, want %q", got.OriginalKey, tt.wantOriginal)
			}
		})
	}
}

// The worker's batch log line carries the trigger request's correlation id
// as batch_id, so the 202 in the access log can be joined to the batch.
func TestWorkerTrigger_BatchIDIsTheRequestCorrelationID(t *testing.T) {
	s3 := &mockS3Client{getFunc: getFrom(map[string]string{"foo.jpg": "orig"})}
	srv := NewServer(s3, resizeOK(), nil, "")
	var batchLog syncBuffer
	srv.worker.SetBatchLog(&batchLog)
	handler := accesslog.Middleware(srv, accesslog.NewLogger(io.Discard), "bucket")

	req := triggerRequest(`{"clientId":"39","images":["foo.jpg"],"sizes":[[200,0]],"formats":["avif"]}`)
	req.Header.Set("X-Request-ID", "trigger-abc")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && batchLog.Len() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := batchLog.String(); !strings.Contains(got, `"batch_id":"trigger-abc"`) {
		t.Errorf("batch log line = %q, want batch_id trigger-abc", got)
	}
}

// syncBuffer is a bytes.Buffer safe to write from the worker goroutine
// while the test polls it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
