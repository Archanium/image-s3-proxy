package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"image-proxy/internal/accesslog"
	"image-proxy/internal/limiter"
	"image-proxy/internal/types"
)

// concurrencyResizer records the highest number of Resize calls running at
// once. Calls block until release is closed (or for hold, if release is
// nil).
type concurrencyResizer struct {
	cur, max int32
	calls    int32
	hold     time.Duration
	release  chan struct{}
}

func (c *concurrencyResizer) Resize(data []byte, opts types.ImageOptions) ([]byte, string, error) {
	atomic.AddInt32(&c.calls, 1)
	n := atomic.AddInt32(&c.cur, 1)
	for {
		m := atomic.LoadInt32(&c.max)
		if n <= m || atomic.CompareAndSwapInt32(&c.max, m, n) {
			break
		}
	}
	if c.release != nil {
		<-c.release
	} else {
		time.Sleep(c.hold)
	}
	atomic.AddInt32(&c.cur, -1)
	return []byte("resized"), "image/webp", nil
}

func originWithChairs(n int) *countingS3 {
	objects := map[string]string{}
	for i := 0; i < n; i++ {
		objects[fmt.Sprintf("123/catalog/products/images/chair%d.jpg", i)] = "orig"
	}
	return &countingS3{objects: objects}
}

func TestResizeLimit_HTTPRunsAtMostN(t *testing.T) {
	rz := &concurrencyResizer{hold: 20 * time.Millisecond}
	srv := NewServer(originWithChairs(12), rz, nil, "")
	srv.SetResizeLimiter(limiter.New(3, 1))

	var wg sync.WaitGroup
	var waited int32
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := accesslog.NewStats()
			req := httptest.NewRequest("GET", fmt.Sprintf("/123/2/images/products/100/100/chair%d.jpg.webp", i), nil)
			req = req.WithContext(accesslog.WithStats(req.Context(), st))
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Errorf("request %d: status %d", i, w.Code)
			}
			if st.Snapshot().ResizeWait > 0 {
				atomic.AddInt32(&waited, 1)
			}
		}(i)
	}
	wg.Wait()

	if got := atomic.LoadInt32(&rz.max); got != 3 {
		t.Errorf("max concurrent resizes = %d, want 3", got)
	}
	if atomic.LoadInt32(&waited) == 0 {
		t.Error("no request logged a resize wait, though 12 shared 3 slots")
	}
}

func TestResizeLimit_WorkerUsesOnlyItsShare(t *testing.T) {
	rz := &concurrencyResizer{hold: 10 * time.Millisecond}
	srv := NewServer(originWithChairs(1), rz, nil, "")
	srv.SetResizeLimiter(limiter.New(4, 2))
	srv.worker.SetBatchLog(&syncBuffer{})
	srv.SetWorkerQueue(10, 4) // four batches may run at once...

	body := `{"clientId":"123","images":["123/catalog/products/images/chair0.jpg"],"sizes":[[100,0],[200,0],[300,0]],"formats":["avif","webp"]}`
	for i := 0; i < 4; i++ {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, triggerRequest(body))
		if w.Code != http.StatusAccepted {
			t.Fatalf("trigger %d: status %d", i, w.Code)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && atomic.LoadInt32(&rz.calls) < 24 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&rz.calls); got != 24 {
		t.Fatalf("resizes = %d, want 24", got)
	}
	// ...but together they resize at most the worker's share at a time.
	if got := atomic.LoadInt32(&rz.max); got > 2 {
		t.Errorf("max concurrent worker resizes = %d, want <= 2", got)
	}
}

func TestWorkerQueue_FullQueueAnswers503(t *testing.T) {
	rz := &concurrencyResizer{release: make(chan struct{})}
	defer close(rz.release)
	srv := NewServer(originWithChairs(1), rz, nil, "")
	srv.worker.SetBatchLog(&syncBuffer{})
	srv.SetWorkerQueue(1, 1) // one batch running, one waiting

	body := `{"clientId":"123","images":["123/catalog/products/images/chair0.jpg"],"sizes":[[100,0]],"formats":["avif"]}`
	trigger := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, triggerRequest(body))
		return w
	}

	if w := trigger(); w.Code != http.StatusAccepted {
		t.Fatalf("first trigger: %d", w.Code)
	}
	// Wait until the first batch is running (off the queue).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && atomic.LoadInt32(&rz.calls) == 0 {
		time.Sleep(2 * time.Millisecond)
	}
	if w := trigger(); w.Code != http.StatusAccepted {
		t.Fatalf("second trigger (queued): %d", w.Code)
	}
	w := trigger()
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("third trigger: status %d, want 503", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "60" {
		t.Errorf("Retry-After = %q, want 60", got)
	}
}
