// Package limiter bounds how many resizes run at once across the whole
// process, so a burst of prewarm work cannot take every core on the node.
//
// There is one pool of slots shared by HTTP requests and the prewarm
// worker. The worker may hold at most a fixed share of it, so the slots
// above that share are always left for HTTP requests: prewarming can slow
// page images down, but never starve them.
package limiter

import (
	"context"
	"time"
)

// Limiter hands out resize slots. A nil *Limiter is unlimited: Acquire
// returns at once.
type Limiter struct {
	all    chan struct{}
	worker chan struct{}
}

// New returns a Limiter with total slots, of which the worker may hold at
// most workerMax at once. total < 1 returns nil (unlimited). workerMax is
// clamped to [1, total].
func New(total, workerMax int) *Limiter {
	if total < 1 {
		return nil
	}
	if workerMax < 1 {
		workerMax = 1
	}
	if workerMax > total {
		workerMax = total
	}
	return &Limiter{
		all:    make(chan struct{}, total),
		worker: make(chan struct{}, workerMax),
	}
}

// DefaultWorkerShare is the worker's share of the slots when none is
// configured: half, rounded down, but at least one.
func DefaultWorkerShare(total int) int {
	if total/2 < 1 {
		return 1
	}
	return total / 2
}

// Total returns the number of slots, or 0 for an unlimited Limiter.
func (l *Limiter) Total() int {
	if l == nil {
		return 0
	}
	return cap(l.all)
}

// WorkerMax returns how many slots the worker may hold at once.
func (l *Limiter) WorkerMax() int {
	if l == nil {
		return 0
	}
	return cap(l.worker)
}

// AcquireHTTP waits for a slot for an HTTP request. It returns a release
// func, how long it waited, and ctx's error if ctx ended first.
func (l *Limiter) AcquireHTTP(ctx context.Context) (func(), time.Duration, error) {
	if l == nil {
		return func() {}, 0, nil
	}
	start := time.Now()
	select {
	case l.all <- struct{}{}:
		return func() { <-l.all }, time.Since(start), nil
	case <-ctx.Done():
		return nil, time.Since(start), ctx.Err()
	}
}

// AcquireWorker waits for a slot for the prewarm worker: first one of the
// worker's share, then one of the shared pool.
func (l *Limiter) AcquireWorker(ctx context.Context) (func(), time.Duration, error) {
	if l == nil {
		return func() {}, 0, nil
	}
	start := time.Now()
	select {
	case l.worker <- struct{}{}:
	case <-ctx.Done():
		return nil, time.Since(start), ctx.Err()
	}
	select {
	case l.all <- struct{}{}:
		return func() { <-l.all; <-l.worker }, time.Since(start), nil
	case <-ctx.Done():
		<-l.worker
		return nil, time.Since(start), ctx.Err()
	}
}
