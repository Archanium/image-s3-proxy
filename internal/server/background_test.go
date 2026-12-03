package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"image-proxy/internal/accesslog"
)

const liveVariantPath = "/123/2/images/products/100/100/test-image.jpg.webp"

func TestLiveMode_ResponseDoesNotWaitForOriginPut(t *testing.T) {
	release := make(chan struct{})
	var originPuts, cachePuts int32
	srv := makeResizeFixture(t, CacheModeLive, "123/catalog/products/images/test-image.jpg",
		func(ctx context.Context, key string, data []byte, contentType string) error {
			<-release
			atomic.AddInt32(&originPuts, 1)
			return nil
		},
		func(ctx context.Context, key string, data []byte, contentType string) error {
			if !strings.Contains(key, "/catalog/") { // not the original's backfill
				atomic.AddInt32(&cachePuts, 1)
			}
			return nil
		})

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest("GET", liveVariantPath, nil))
		done <- w
	}()

	select {
	case w := <-done:
		if w.Code != http.StatusOK || w.Body.String() != "resized" {
			t.Fatalf("got %d %q", w.Code, w.Body.String())
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("the response waited for the origin put")
	}
	if atomic.LoadInt32(&cachePuts) != 1 {
		t.Errorf("cache puts before the response = %d, want 1 (the cache write stays in the request)", cachePuts)
	}

	close(release)
	srv.waitBackfills()
	if atomic.LoadInt32(&originPuts) != 1 {
		t.Errorf("origin puts = %d, want 1 (the write still happens)", originPuts)
	}
}

func TestLiveMode_BackgroundOriginPutFailureIsLoggedWithCorrelationID(t *testing.T) {
	var logBuf syncBuffer
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(io.Discard) })

	srv := makeResizeFixture(t, CacheModeLive, "123/catalog/products/images/test-image.jpg",
		func(ctx context.Context, key string, data []byte, contentType string) error {
			return errors.New("HOS transient")
		},
		func(ctx context.Context, key string, data []byte, contentType string) error { return nil })
	handler := accesslog.Middleware(srv, accesslog.NewLogger(io.Discard), "test")

	req := httptest.NewRequest("GET", liveVariantPath, nil)
	req.Header.Set("X-Request-ID", "req-42")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	srv.waitBackfills()

	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	got := logBuf.String()
	if !strings.Contains(got, "dual-write origin failed") || !strings.Contains(got, "correlationId=req-42") {
		t.Errorf("want a 'dual-write origin failed' line with correlationId=req-42; got:\n%s", got)
	}
}

func TestLiveMode_OriginPutRunsInRequestWhenSlotsAreFull(t *testing.T) {
	var originPuts int32
	srv := makeResizeFixture(t, CacheModeLive, "123/catalog/products/images/test-image.jpg",
		func(ctx context.Context, key string, data []byte, contentType string) error {
			atomic.AddInt32(&originPuts, 1)
			return nil
		},
		func(ctx context.Context, key string, data []byte, contentType string) error { return nil })
	srv.originWriteSlots = make(chan struct{}, 1)
	srv.originWriteSlots <- struct{}{} // every slot taken

	var logBuf bytes.Buffer
	handler := accesslog.Middleware(srv, accesslog.NewLogger(&logBuf), "test")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", liveVariantPath, nil))

	// Written before the response, not dropped.
	if got := atomic.LoadInt32(&originPuts); got != 1 {
		t.Errorf("origin puts by response time = %d, want 1", got)
	}
	if !strings.Contains(logBuf.String(), `"s3-put-origin"`) {
		t.Errorf("a synchronous origin put should be timed as s3-put-origin; log: %s", logBuf.String())
	}
}

func TestLiveMode_TimingsNoLongerIncludeOriginPut(t *testing.T) {
	srv := makeResizeFixture(t, CacheModeLive, "123/catalog/products/images/test-image.jpg",
		func(ctx context.Context, key string, data []byte, contentType string) error { return nil },
		func(ctx context.Context, key string, data []byte, contentType string) error { return nil })
	handler := accesslog.Middleware(srv, accesslog.NewLogger(io.Discard), "test")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", liveVariantPath, nil))
	srv.waitBackfills()

	phases := parseServerTimingPhases(t, w.Header().Get("Server-Timing"))
	if !phases["s3-put-cache"] {
		t.Errorf("s3-put-cache missing: %s", w.Header().Get("Server-Timing"))
	}
	if phases["s3-put-origin"] {
		t.Errorf("s3-put-origin is written after the response and must not be timed in it: %s", w.Header().Get("Server-Timing"))
	}
}

func TestDrain_WaitsForBackgroundWrites(t *testing.T) {
	release := make(chan struct{})
	var originPuts int32
	srv := makeResizeFixture(t, CacheModeLive, "123/catalog/products/images/test-image.jpg",
		func(ctx context.Context, key string, data []byte, contentType string) error {
			<-release
			atomic.AddInt32(&originPuts, 1)
			return nil
		},
		func(ctx context.Context, key string, data []byte, contentType string) error { return nil })
	srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", liveVariantPath, nil))

	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := srv.Drain(short); err == nil {
		t.Error("Drain returned before the background write finished")
	}

	go func() { time.Sleep(20 * time.Millisecond); close(release) }()
	if err := srv.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if atomic.LoadInt32(&originPuts) != 1 {
		t.Error("Drain returned before the origin put completed")
	}
}

func TestDrain_TimeoutLogsWhatIsStillRunning(t *testing.T) {
	var logBuf syncBuffer
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(io.Discard) })

	release := make(chan struct{})
	defer close(release)
	srv := makeResizeFixture(t, CacheModeLive, "123/catalog/products/images/test-image.jpg",
		func(ctx context.Context, key string, data []byte, contentType string) error {
			<-release
			return nil
		},
		func(ctx context.Context, key string, data []byte, contentType string) error { return nil })
	srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", liveVariantPath, nil))

	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := srv.Drain(short); err == nil {
		t.Fatal("Drain returned before the write finished")
	}
	if got := logBuf.String(); !strings.Contains(got, "1 writes still running") || !strings.Contains(got, "123/2/images/products/100/100/test-image.jpg.webp") {
		t.Errorf("Drain timeout log should name the count and the key; got:\n%s", got)
	}
}

func TestLiveMode_SynchronousFallbackIsLogged(t *testing.T) {
	var logBuf syncBuffer
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(io.Discard) })

	srv := makeResizeFixture(t, CacheModeLive, "123/catalog/products/images/test-image.jpg",
		func(ctx context.Context, key string, data []byte, contentType string) error { return nil },
		func(ctx context.Context, key string, data []byte, contentType string) error { return nil })
	srv.originWriteSlots = make(chan struct{}, 1)
	srv.originWriteSlots <- struct{}{}
	srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", liveVariantPath, nil))
	if !strings.Contains(logBuf.String(), "runs in the request") {
		t.Errorf("the synchronous fallback should be logged; got:\n%s", logBuf.String())
	}
}
