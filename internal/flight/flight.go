// Package flight collapses concurrent calls for the same key into one: the
// first caller runs the function, and callers that arrive while it runs
// wait for and share its result.
//
// It is a minimal stand-in for golang.org/x/sync/singleflight, kept local
// so the module needs no extra dependency.
package flight

import "sync"

type call struct {
	wg  sync.WaitGroup
	val interface{}
}

// Group runs at most one function per key at a time. The zero value is
// ready to use.
type Group struct {
	mu    sync.Mutex
	calls map[string]*call
}

// Do runs fn for key unless a call for key is already running, in which
// case it waits for that call and returns its value. shared reports
// whether the value came from another caller's run.
func (g *Group) Do(key string, fn func() interface{}) (v interface{}, shared bool) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*call)
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, true
	}
	c := &call{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		c.wg.Done()
	}()
	c.val = fn()
	return c.val, false
}
