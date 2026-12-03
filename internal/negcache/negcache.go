// Package negcache remembers, for a limited time, keys known to be missing
// from storage, so a repeated request for a missing image can be answered
// without asking S3 again.
//
// It is a fixed-size LRU with a per-entry TTL. A nil *Cache is a valid,
// disabled cache: Has always reports false and Add does nothing.
package negcache

import (
	"container/list"
	"sync"
	"time"
)

// Cache is a size-bounded LRU of keys with an expiry time each.
type Cache struct {
	mu    sync.Mutex
	size  int
	ttl   time.Duration
	now   func() time.Time
	order *list.List // front = most recently added or hit
	items map[string]*list.Element
}

type entry struct {
	key     string
	expires time.Time
}

// New returns a cache holding at most size keys for ttl each. It returns
// nil (a disabled cache) when size or ttl is not positive.
func New(size int, ttl time.Duration) *Cache {
	return NewWithClock(size, ttl, time.Now)
}

// NewWithClock is New with an injectable clock, for tests.
func NewWithClock(size int, ttl time.Duration, now func() time.Time) *Cache {
	if size <= 0 || ttl <= 0 {
		return nil
	}
	return &Cache{
		size:  size,
		ttl:   ttl,
		now:   now,
		order: list.New(),
		items: make(map[string]*list.Element, size),
	}
}

// Has reports whether key was added less than ttl ago. An expired entry is
// removed.
func (c *Cache) Has(key string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return false
	}
	if !c.now().Before(el.Value.(*entry).expires) {
		c.order.Remove(el)
		delete(c.items, key)
		return false
	}
	c.order.MoveToFront(el)
	return true
}

// Add records key as missing for ttl from now, evicting the least recently
// used key when the cache is full. Adding a key again restarts its ttl.
func (c *Cache) Add(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	expires := c.now().Add(c.ttl)
	if el, ok := c.items[key]; ok {
		el.Value.(*entry).expires = expires
		c.order.MoveToFront(el)
		return
	}
	c.items[key] = c.order.PushFront(&entry{key: key, expires: expires})
	for c.order.Len() > c.size {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*entry).key)
	}
}

// Remove forgets key, so the next lookup asks storage again.
func (c *Cache) Remove(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.Remove(el)
		delete(c.items, key)
	}
}

// Len returns the number of keys held, expired or not.
func (c *Cache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}
