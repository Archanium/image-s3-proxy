package flight

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDo_ConcurrentCallsShareOneRun(t *testing.T) {
	var g Group
	var runs int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]interface{}, 5)
	shared := make([]bool, 5)

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], shared[i] = g.Do("k", func() interface{} {
				atomic.AddInt32(&runs, 1)
				<-release
				return "v"
			})
		}(i)
	}
	time.Sleep(50 * time.Millisecond) // let every caller join the flight
	close(release)
	wg.Wait()

	if n := atomic.LoadInt32(&runs); n != 1 {
		t.Errorf("fn ran %d times, want 1", n)
	}
	sharedCount := 0
	for i := range results {
		if results[i] != "v" {
			t.Errorf("result %d = %v", i, results[i])
		}
		if shared[i] {
			sharedCount++
		}
	}
	if sharedCount != 4 {
		t.Errorf("shared = %d, want 4", sharedCount)
	}
}

func TestDo_SequentialCallsRunAgain(t *testing.T) {
	var g Group
	runs := 0
	for i := 0; i < 3; i++ {
		g.Do("k", func() interface{} { runs++; return nil })
	}
	if runs != 3 {
		t.Errorf("runs = %d, want 3 (a finished call is not cached)", runs)
	}
}

func TestDo_DifferentKeysDoNotWait(t *testing.T) {
	var g Group
	block := make(chan struct{})
	go g.Do("a", func() interface{} { <-block; return nil })
	time.Sleep(10 * time.Millisecond)
	done := make(chan struct{})
	go func() { g.Do("b", func() interface{} { return nil }); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("call for b waited on a")
	}
	close(block)
}
