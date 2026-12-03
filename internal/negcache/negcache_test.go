package negcache

import (
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func TestCache_HasAfterAddUntilTTL(t *testing.T) {
	clk := &clock{t: time.Unix(1000, 0)}
	c := NewWithClock(10, time.Minute, clk.now)

	if c.Has("a") {
		t.Fatal("empty cache reports a key")
	}
	c.Add("a")
	if !c.Has("a") {
		t.Fatal("added key not found")
	}
	clk.t = clk.t.Add(59 * time.Second)
	if !c.Has("a") {
		t.Fatal("key expired before its ttl")
	}
	clk.t = clk.t.Add(time.Second)
	if c.Has("a") {
		t.Fatal("key still present at its ttl")
	}
	if c.Len() != 0 {
		t.Errorf("expired key not removed; len = %d", c.Len())
	}
}

func TestCache_AddAgainRestartsTTL(t *testing.T) {
	clk := &clock{t: time.Unix(1000, 0)}
	c := NewWithClock(10, time.Minute, clk.now)
	c.Add("a")
	clk.t = clk.t.Add(50 * time.Second)
	c.Add("a")
	clk.t = clk.t.Add(50 * time.Second)
	if !c.Has("a") {
		t.Fatal("re-added key expired on its first ttl")
	}
}

func TestCache_EvictsLeastRecentlyUsed(t *testing.T) {
	c := New(2, time.Hour)
	c.Add("a")
	c.Add("b")
	c.Has("a") // a is now more recent than b
	c.Add("c")
	if c.Has("b") {
		t.Error("b should have been evicted")
	}
	if !c.Has("a") || !c.Has("c") {
		t.Error("a and c should remain")
	}
	if c.Len() != 2 {
		t.Errorf("len = %d, want 2", c.Len())
	}
}

func TestCache_DisabledIsNil(t *testing.T) {
	for _, c := range []*Cache{New(0, time.Minute), New(10, 0)} {
		if c != nil {
			t.Fatalf("New with a non-positive size or ttl = %v, want nil", c)
		}
		c.Add("a")
		if c.Has("a") || c.Len() != 0 {
			t.Error("nil cache must stay empty")
		}
	}
}

func TestCache_Remove(t *testing.T) {
	c := New(10, time.Hour)
	c.Add("a")
	c.Remove("a")
	c.Remove("missing") // no-op
	if c.Has("a") || c.Len() != 0 {
		t.Error("removed key still present")
	}
	var nilCache *Cache
	nilCache.Remove("a")
}
