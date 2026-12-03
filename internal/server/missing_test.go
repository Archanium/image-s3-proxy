package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"image-proxy/internal/accesslog"
	"image-proxy/internal/negcache"
	"image-proxy/internal/types"
)

// countingS3 serves Get from a mutable key → body map and counts calls.
type countingS3 struct {
	mu      sync.Mutex
	objects map[string]string
	gets    int32
	ctxs    []context.Context
	getErr  error
}

func (c *countingS3) Exists(ctx context.Context, key string) (bool, error) { return false, nil }
func (c *countingS3) Get(ctx context.Context, key string) ([]byte, string, error) {
	atomic.AddInt32(&c.gets, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ctxs = append(c.ctxs, ctx)
	if c.getErr != nil {
		return nil, "", c.getErr
	}
	if b, ok := c.objects[key]; ok {
		return []byte(b), "image/jpeg", nil
	}
	return nil, "", errNoSuchKey()
}
func (c *countingS3) Put(ctx context.Context, key string, data []byte, contentType string) error {
	return nil
}
func (c *countingS3) set(key, body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.objects[key] = body
}
func (c *countingS3) calls() int32 { return atomic.LoadInt32(&c.gets) }

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

func get(srv *Server, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

const missingPath = "/123/2/images/products/100/100/gone.jpg.webp"

func TestNegativeCache_SecondNotFoundOnlyReadsTheVariant(t *testing.T) {
	s3 := &countingS3{objects: map[string]string{}}
	srv := NewServer(s3, resizeOK(), nil, "")
	srv.SetNegativeCache(negcache.New(100, 10*time.Minute))

	if w := get(srv, missingPath); w.Code != http.StatusNotFound {
		t.Fatalf("first request: status %d, want 404", w.Code)
	}
	first := s3.calls()
	if first == 0 {
		t.Fatal("first request made no S3 calls")
	}

	st := accesslog.NewStats()
	req := httptest.NewRequest("GET", missingPath, nil)
	req = req.WithContext(accesslog.WithStats(req.Context(), st))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("second request: status %d, want 404", w.Code)
	}
	// Only the variant read: a variant rendered since must still be
	// served. No candidate lookups.
	if got := s3.calls() - first; got != 1 {
		t.Errorf("second 404 made %d S3 calls, want 1 (the variant read)", got)
	}
	if !st.Snapshot().NegativeHit {
		t.Error("second 404 not logged as negative_hit")
	}
	if got := w.Header().Get("Cache-Control"); got != "max-age=60" {
		t.Errorf("Cache-Control = %q, want max-age=60", got)
	}
}

func TestNegativeCache_OtherSizeOfMissingOriginalSkipsCandidates(t *testing.T) {
	s3 := &countingS3{objects: map[string]string{}}
	srv := NewServer(s3, resizeOK(), nil, "")
	srv.SetNegativeCache(negcache.New(100, 10*time.Minute))

	get(srv, missingPath)
	before := s3.calls()
	if w := get(srv, "/123/2/images/products/200/200/gone.jpg.webp"); w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", w.Code)
	}
	// Only the variant read for the new size; no candidate lookups.
	if got := s3.calls() - before; got != 1 {
		t.Errorf("other size made %d S3 calls, want 1 (the variant read)", got)
	}
}

func TestNegativeCache_ImageUploadedAfterTTLIsFound(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	s3 := &countingS3{objects: map[string]string{}}
	srv := NewServer(s3, resizeOK(), nil, "")
	srv.SetNegativeCache(negcache.NewWithClock(100, 10*time.Minute, clk.now))

	get(srv, missingPath)
	s3.set("123/catalog/products/images/gone.jpg", "orig")

	clk.advance(9 * time.Minute)
	if w := get(srv, missingPath); w.Code != http.StatusNotFound {
		t.Errorf("within the ttl: status %d, want the remembered 404", w.Code)
	}
	clk.advance(time.Minute)
	if w := get(srv, missingPath); w.Code != http.StatusOK {
		t.Errorf("after the ttl: status %d, want 200", w.Code)
	}
}

func TestStorageError_Answers503AndIsNotRemembered(t *testing.T) {
	s3 := &countingS3{objects: map[string]string{}, getErr: errors.New("connection reset")}
	srv := NewServer(s3, resizeOK(), nil, "")
	srv.SetNegativeCache(negcache.New(100, 10*time.Minute))

	w := get(srv, missingPath)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503: a storage failure is not a missing image", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "max-age=30" {
		t.Errorf("Cache-Control = %q, want the short max-age=30", got)
	}
	// One variant read, then the first candidate fails and the search stops
	// instead of waiting on every remaining candidate.
	if got := s3.calls(); got != 2 {
		t.Errorf("S3 calls = %d, want 2", got)
	}
	before := s3.calls()
	get(srv, missingPath)
	if s3.calls() == before {
		t.Error("a failed lookup was remembered; the next request must try S3 again")
	}
}

func TestNegativeCache_DisabledByDefault(t *testing.T) {
	s3 := &countingS3{objects: map[string]string{}}
	srv := NewServer(s3, resizeOK(), nil, "")
	get(srv, missingPath)
	before := s3.calls()
	get(srv, missingPath)
	if s3.calls() == before {
		t.Error("a server without SetNegativeCache must not remember 404s")
	}
}

func TestFallback_OnlyFirstCandidateUnlessEnabled(t *testing.T) {
	for _, all := range []bool{false, true} {
		s3 := &countingS3{objects: map[string]string{}}
		srv := NewServer(s3, resizeOK(), nil, "")
		srv.SetFallbackAllCandidates(all)
		get(srv, missingPath)

		// ctxs[0] is the variant read; the candidate reads follow.
		candidates := s3.ctxs[1:]
		if len(candidates) < 2 {
			t.Fatalf("only %d candidate reads", len(candidates))
		}
		if !types.FallbackAllowed(candidates[0]) {
			t.Errorf("all=%v: first candidate must be allowed the fallback", all)
		}
		for i, c := range candidates[1:] {
			if types.FallbackAllowed(c) != all {
				t.Errorf("all=%v: candidate %d fallback allowed = %v", all, i+1, types.FallbackAllowed(c))
			}
		}
	}
}

// blockingOrigin holds every original read until released, so concurrent
// requests pile up behind the first.
type blockingOrigin struct {
	countingS3
	release chan struct{}
}

func (b *blockingOrigin) Get(ctx context.Context, key string) ([]byte, string, error) {
	if key == "123/catalog/products/images/chair.jpg" {
		<-b.release
	}
	return b.countingS3.Get(ctx, key)
}

func TestSingleflight_ConcurrentRequestsShareOneResize(t *testing.T) {
	origin := &blockingOrigin{
		countingS3: countingS3{objects: map[string]string{"123/catalog/products/images/chair.jpg": "orig"}},
		release:    make(chan struct{}),
	}
	var resizes int32
	rz := &mockResizer{resizeFunc: func(data []byte, opts types.ImageOptions) ([]byte, string, error) {
		atomic.AddInt32(&resizes, 1)
		return []byte("resized"), "image/webp", nil
	}}
	srv := NewServer(origin, rz, nil, "")

	const n = 5
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = get(srv, "/123/2/images/products/100/100/chair.jpg.webp").Code
		}(i)
	}
	time.Sleep(100 * time.Millisecond) // let every request reach the flight
	close(origin.release)
	wg.Wait()

	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("request %d: status %d", i, c)
		}
	}
	if got := atomic.LoadInt32(&resizes); got != 1 {
		t.Errorf("resizes = %d, want 1", got)
	}
}

func TestSingleflight_LeaderCancellationDoesNotFailFollowers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d := detach(ctx)
	if d.Err() != nil || d.Done() != nil {
		t.Error("detached context must not carry the parent's cancellation")
	}
	st := accesslog.NewStats()
	if accesslog.StatsFromContext(detach(accesslog.WithStats(ctx, st))) != st {
		t.Error("detached context must keep the parent's values")
	}
}

// fallbackDownS3 behaves like an origin client whose legacy fallback is
// down: the first candidate (the only one allowed the fallback) fails with
// ErrFallbackUnavailable, the others are plain not-found unless present.
type fallbackDownS3 struct{ countingS3 }

func (f *fallbackDownS3) Get(ctx context.Context, key string) ([]byte, string, error) {
	if key == "123/catalog/products/images/gone.jpg" || key == "123/catalog/products/images/chair.jpg" {
		atomic.AddInt32(&f.gets, 1)
		return nil, "", fmt.Errorf("%w: timeout", types.ErrFallbackUnavailable)
	}
	return f.countingS3.Get(ctx, key)
}

func TestFallbackDown_LaterCandidateIsStillFound(t *testing.T) {
	origin := &fallbackDownS3{countingS3{objects: map[string]string{
		"123/images/products/chair.jpg": "orig", // a later candidate
	}}}
	srv := NewServer(origin, resizeOK(), nil, "")
	srv.SetNegativeCache(negcache.New(100, 10*time.Minute))

	w := get(srv, "/123/2/images/products/100/100/chair.jpg.webp")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: the image exists under a later candidate", w.Code)
	}
}

func TestFallbackDown_NothingFoundIs503AndNotRemembered(t *testing.T) {
	origin := &fallbackDownS3{countingS3{objects: map[string]string{}}}
	srv := NewServer(origin, resizeOK(), nil, "")
	srv.SetNegativeCache(negcache.New(100, 10*time.Minute))

	w := get(srv, missingPath)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: with the fallback down the image is not known to be missing", w.Code)
	}
	if srv.negative.Len() != 0 {
		t.Errorf("negative cache holds %d keys, want 0", srv.negative.Len())
	}
}

func TestNegativeCache_VariantRenderedSinceIsServed(t *testing.T) {
	s3 := &countingS3{objects: map[string]string{}}
	srv := NewServer(s3, resizeOK(), nil, "")
	srv.SetNegativeCache(negcache.New(100, 10*time.Minute))

	get(srv, missingPath)
	// The prewarm worker renders the variant after the original arrives.
	s3.set("123/2/images/products/100/100/gone.jpg.webp", "variant")

	if w := get(srv, missingPath); w.Code != http.StatusOK || w.Body.String() != "variant" {
		t.Errorf("got %d %q, want the rendered variant", w.Code, w.Body.String())
	}
}

func TestNegativeCache_WorkerTriggerForgetsItsOriginals(t *testing.T) {
	s3 := &countingS3{objects: map[string]string{}}
	srv := NewServer(s3, resizeOK(), nil, "")
	srv.worker.SetBatchLog(&syncBuffer{})
	srv.SetNegativeCache(negcache.New(100, 10*time.Minute))

	get(srv, missingPath)
	if !srv.negative.Has(negOriginalKey("123/catalog/products/images/gone.jpg")) {
		t.Fatal("setup: the original was not remembered as missing")
	}

	// The catalog system uploads the original and triggers a prewarm.
	s3.set("123/catalog/products/images/gone.jpg", "orig")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, triggerRequest(`{"clientId":"123","images":["123/catalog/products/images/gone.jpg"],"sizes":[[300,0]],"formats":["avif"]}`))
	if w.Code != http.StatusAccepted {
		t.Fatalf("trigger: %d", w.Code)
	}

	if w := get(srv, missingPath); w.Code != http.StatusOK {
		t.Errorf("after the trigger: status %d, want 200 (the original is no longer known missing)", w.Code)
	}
}
