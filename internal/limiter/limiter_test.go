package limiter

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// run starts n jobs through acquire, each holding its slot for hold, and
// returns the highest number of jobs that held a slot at the same time.
func run(n int, hold time.Duration, acquire func(context.Context) (func(), time.Duration, error)) int32 {
	var cur, max int32
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, _, err := acquire(context.Background())
			if err != nil {
				return
			}
			c := atomic.AddInt32(&cur, 1)
			for {
				m := atomic.LoadInt32(&max)
				if c <= m || atomic.CompareAndSwapInt32(&max, m, c) {
					break
				}
			}
			time.Sleep(hold)
			atomic.AddInt32(&cur, -1)
			release()
		}()
	}
	wg.Wait()
	return max
}

func TestLimiter_AtMostNConcurrent(t *testing.T) {
	l := New(3, 2)
	if got := run(20, 10*time.Millisecond, l.AcquireHTTP); got != 3 {
		t.Errorf("max concurrent HTTP = %d, want 3", got)
	}
	if got := run(20, 10*time.Millisecond, l.AcquireWorker); got != 2 {
		t.Errorf("max concurrent worker = %d, want 2 (its share)", got)
	}
}

func TestLimiter_MixedNeverExceedsTotal(t *testing.T) {
	l := New(4, 2)
	var cur, max int32
	var wg sync.WaitGroup
	job := func(acquire func(context.Context) (func(), time.Duration, error)) {
		defer wg.Done()
		release, _, _ := acquire(context.Background())
		c := atomic.AddInt32(&cur, 1)
		for {
			m := atomic.LoadInt32(&max)
			if c <= m || atomic.CompareAndSwapInt32(&max, m, c) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		atomic.AddInt32(&cur, -1)
		release()
	}
	for i := 0; i < 30; i++ {
		wg.Add(2)
		go job(l.AcquireHTTP)
		go job(l.AcquireWorker)
	}
	wg.Wait()
	if max > 4 {
		t.Errorf("max concurrent = %d, want <= 4", max)
	}
}

func TestLimiter_WorkerCannotStarveHTTP(t *testing.T) {
	l := New(4, 2)
	// Saturate the worker's share and keep it busy.
	var releases []func()
	for i := 0; i < 2; i++ {
		r, _, err := l.AcquireWorker(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, r)
	}
	// More worker jobs queue up behind the share...
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, _, err := l.AcquireWorker(ctx); err == nil {
		t.Error("a third worker job got a slot beyond the worker's share")
	}
	// ...while HTTP still gets the remaining slots at once.
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		r, wait, err := l.AcquireHTTP(ctx)
		cancel()
		if err != nil {
			t.Fatalf("HTTP request %d starved by the worker: %v", i, err)
		}
		if wait > 20*time.Millisecond {
			t.Errorf("HTTP waited %v for a free slot", wait)
		}
		releases = append(releases, r)
	}
	for _, r := range releases {
		r()
	}
}

func TestLimiter_ReportsWaitAndHonoursContext(t *testing.T) {
	l := New(1, 1)
	r, _, _ := l.AcquireHTTP(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); r() }()
	_, wait, err := l.AcquireHTTP(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if wait < 20*time.Millisecond {
		t.Errorf("wait = %v, want >= ~30ms", wait)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := l.AcquireHTTP(ctx); err == nil {
		t.Error("acquire with a cancelled context succeeded on a full limiter")
	}
	// A cancelled worker acquire must give back the worker share it took.
	l2 := New(1, 1)
	hold, _, _ := l2.AcquireHTTP(context.Background())
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel2()
	if _, _, err := l2.AcquireWorker(ctx2); err == nil {
		t.Fatal("worker acquire succeeded on a full pool")
	}
	hold()
	ctx3, cancel3 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel3()
	if _, _, err := l2.AcquireWorker(ctx3); err != nil {
		t.Errorf("worker share leaked after a cancelled acquire: %v", err)
	}
}

func TestLimiter_NilIsUnlimited(t *testing.T) {
	var l *Limiter
	if New(0, 1) != nil {
		t.Error("New(0, …) should be unlimited (nil)")
	}
	r, wait, err := l.AcquireHTTP(context.Background())
	if err != nil || wait != 0 {
		t.Errorf("nil limiter: wait=%v err=%v", wait, err)
	}
	r()
	r, _, _ = l.AcquireWorker(context.Background())
	r()
}

func TestNew_ClampsWorkerShare(t *testing.T) {
	if got := New(4, 10).WorkerMax(); got != 4 {
		t.Errorf("workerMax = %d, want clamped to 4", got)
	}
	if got := New(4, 0).WorkerMax(); got != 1 {
		t.Errorf("workerMax = %d, want at least 1", got)
	}
	if DefaultWorkerShare(1) != 1 || DefaultWorkerShare(4) != 2 || DefaultWorkerShare(5) != 2 {
		t.Error("DefaultWorkerShare should be half, rounded down, at least 1")
	}
}

func TestCgroupCPUs(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		content string
		want    int
		ok      bool
	}{
		{"200000 100000\n", 2, true},
		{"150000 100000\n", 2, true},
		{"50000 100000\n", 1, true},
		{"max 100000\n", 0, false},
		{"garbage\n", 0, false},
	}
	for _, c := range cases {
		p := filepath.Join(dir, "cpu.max")
		if err := os.WriteFile(p, []byte(c.content), 0o644); err != nil {
			t.Fatal(err)
		}
		got, ok := cgroupCPUs(p)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: got (%d, %v), want (%d, %v)", c.content, got, ok, c.want, c.ok)
		}
	}
	if _, ok := cgroupCPUs(filepath.Join(dir, "missing")); ok {
		t.Error("missing file should report no limit")
	}
	if CPUs() < 1 {
		t.Error("CPUs() < 1")
	}
}
