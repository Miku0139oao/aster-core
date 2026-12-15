package lru

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

var entries = []struct {
	key   string
	value string
}{
	{"1", "one"},
	{"2", "two"},
	{"3", "three"},
	{"4", "four"},
	{"5", "five"},
}

func TestLRUCache(t *testing.T) {
	c := New[string, string]()

	for _, e := range entries {
		c.Set(e.key, e.value)
	}

	c.Delete("missing")
	_, ok := c.Get("missing")
	assert.False(t, ok)

	for _, e := range entries {
		value, ok := c.Get(e.key)
		if assert.True(t, ok) {
			assert.Equal(t, e.value, value)
		}
	}

	for _, e := range entries {
		c.Delete(e.key)

		_, ok := c.Get(e.key)
		assert.False(t, ok)
	}
}

func TestLRUMaxAge(t *testing.T) {
	c := New[string, string](WithAge[string, string](86400))

	now := time.Now().Unix()
	expected := now + 86400

	// Add one expired entry
	c.Set("foo", "bar")
	c.lru.Back().Value.expires = now

	// Reset
	c.Set("foo", "bar")
	e := c.lru.Back().Value
	assert.True(t, e.expires >= now)
	c.lru.Back().Value.expires = now

	// Set a few and verify expiration times
	for _, s := range entries {
		c.Set(s.key, s.value)
		e := c.lru.Back().Value
		assert.True(t, e.expires >= expected && e.expires <= expected+10)
	}

	// Make sure we can get them all
	for _, s := range entries {
		_, ok := c.Get(s.key)
		assert.True(t, ok)
	}

	// Expire all entries
	for _, s := range entries {
		le, ok := c.cache[s.key]
		if assert.True(t, ok) {
			le.Value.expires = now
		}
	}

	// Get one expired entry, which should clear all expired entries
	_, ok := c.Get("3")
	assert.False(t, ok)
	assert.Equal(t, c.lru.Len(), 0)
}

func TestLRUpdateOnGet(t *testing.T) {
	c := New[string, string](WithAge[string, string](86400), WithUpdateAgeOnGet[string, string]())

	now := time.Now().Unix()
	expires := now + 86400/2

	// Add one expired entry
	c.Set("foo", "bar")
	c.lru.Back().Value.expires = expires

	_, ok := c.Get("foo")
	assert.True(t, ok)
	assert.True(t, c.lru.Back().Value.expires > expires)
}

func TestMaxSize(t *testing.T) {
	c := New[string, string](WithSize[string, string](2))
	// Add one expired entry
	c.Set("foo", "bar")
	_, ok := c.Get("foo")
	assert.True(t, ok)

	c.Set("bar", "foo")
	c.Set("baz", "foo")

	_, ok = c.Get("foo")
	assert.False(t, ok)
}

func TestExist(t *testing.T) {
	c := New[int, int](WithSize[int, int](1))
	c.Set(1, 2)
	assert.True(t, c.Exist(1))
	c.Set(2, 3)
	assert.False(t, c.Exist(1))
}

func TestEvict(t *testing.T) {
	temp := 0
	evict := func(key int, value int) {
		temp = key + value
	}

	c := New[int, int](WithEvict[int, int](evict), WithSize[int, int](1))
	c.Set(1, 2)
	c.Set(2, 3)

	assert.Equal(t, temp, 3)
}

func TestSetWithExpire(t *testing.T) {
	c := New[int, *struct{}](WithAge[int, *struct{}](1))
	now := time.Now().Unix()

	tenSecBefore := time.Unix(now-10, 0)
	c.SetWithExpire(1, &struct{}{}, tenSecBefore)

	// res is expected not to exist, and expires should be empty time.Time
	res, expires, exist := c.GetWithExpire(1)

	assert.True(t, nil == res)
	assert.Equal(t, time.Time{}, expires)
	assert.Equal(t, false, exist)
}

func TestStale(t *testing.T) {
	c := New[int, int](WithAge[int, int](1), WithStale[int, int](true))
	now := time.Now().Unix()

	tenSecBefore := time.Unix(now-10, 0)
	c.SetWithExpire(1, 2, tenSecBefore)

	res, expires, exist := c.GetWithExpire(1)
	assert.Equal(t, 2, res)
	assert.Equal(t, tenSecBefore, expires)
	assert.Equal(t, true, exist)
}

func TestCloneTo(t *testing.T) {
	o := New[string, int](WithSize[string, int](10))
	o.Set("1", 1)
	o.Set("2", 2)

	n := New[string, int](WithSize[string, int](2))
	n.Set("3", 3)
	n.Set("4", 4)

	o.CloneTo(n)

	assert.False(t, n.Exist("3"))
	assert.True(t, n.Exist("1"))

	n.Set("5", 5)
	assert.False(t, n.Exist("1"))
}

// TestExpireWithoutMaxAge checks that a per-entry expiry stored by
// SetWithExpire is honored even when the cache was created without WithAge,
// while entries written by Set on such a cache never expire.
func TestExpireWithoutMaxAge(t *testing.T) {
	c := New[int, int](WithSize[int, int](10))
	now := time.Now()

	c.Set(1, 10)

	c.SetWithExpire(2, 20, now.Add(-time.Second))
	if got, ok := c.Get(2); ok || got != 0 {
		t.Fatalf("Get(2) expired = (%d,%t), want (0,false)", got, ok)
	}
	if _, _, ok := c.GetWithExpire(3); ok {
		t.Fatal("GetWithExpire(3) on missing key = ok, want miss")
	}

	c.SetWithExpire(3, 30, now.Add(time.Hour))
	if got, ok := c.Get(3); !ok || got != 30 {
		t.Fatalf("Get(3) unexpired = (%d,%t), want (30,true)", got, ok)
	}

	// Set overwrites a stored expiry and restores eternal semantics.
	c.Set(3, 31)
	if got, ok := c.Get(3); !ok || got != 31 {
		t.Fatalf("Get(3) after Set = (%d,%t), want (31,true)", got, ok)
	}

	// An expired entry sitting behind a non-expiring entry is still refused.
	c.SetWithExpire(4, 40, now.Add(-time.Second))
	if got, ok := c.Get(4); ok || got != 0 {
		t.Fatalf("Get(4) expired = (%d,%t), want (0,false)", got, ok)
	}
	if got, ok := c.Get(1); !ok || got != 10 {
		t.Fatalf("Get(1) after expired reads = (%d,%t), want (10,true)", got, ok)
	}

	// maybeDeleteOldest drops an expired entry sitting at the front.
	e := New[int, int](WithSize[int, int](10))
	e.SetWithExpire(9, 90, now.Add(-time.Second))
	e.mu.Lock()
	remaining := e.lru.Len()
	e.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expired front entry not removed: lru length = %d, want 0", remaining)
	}
}

// TestWithAgeZeroExpires ensures a cache created WithAge keeps the existing
// behavior where expires==0 is treated as already expired.
func TestWithAgeZeroExpires(t *testing.T) {
	c := New[int, int](WithAge[int, int](60))
	c.SetWithExpire(1, 10, time.Unix(0, 0))
	if got, ok := c.Get(1); ok || got != 0 {
		t.Fatalf("Get(1) = (%d,%t), want (0,false)", got, ok)
	}
}

func TestCloneToDeepCopy(t *testing.T) {
	o := New[string, int](WithSize[string, int](10))
	o.Set("1", 1)
	o.SetWithExpire("2", 2, time.Now().Add(time.Hour))
	oExpire, _, ok := o.GetWithExpire("2")
	if !ok || oExpire != 2 {
		t.Fatalf("o.GetWithExpire(2) = (%d,_,%t), want (2,_,true)", oExpire, ok)
	}

	n := New[string, int](WithSize[string, int](10))
	o.CloneTo(n)

	// Updating the clone must not leak into the source cache.
	n.SetWithExpire("1", 999, time.Now().Add(time.Hour))
	if got, ok := o.Get("1"); !ok || got != 1 {
		t.Fatalf("o.Get(1) after n update = (%d,%t), want (1,true)", got, ok)
	}
	if got, ok := n.Get("1"); !ok || got != 999 {
		t.Fatalf("n.Get(1) = (%d,%t), want (999,true)", got, ok)
	}
	if got, ok := n.Get("2"); !ok || got != 2 {
		t.Fatalf("n.Get(2) = (%d,%t), want (2,true)", got, ok)
	}
}

// TestCloneToConcurrentUpdates runs under -race: after CloneTo, updates on the
// source and target caches for the same key must not share mutable entries.
func TestCloneToConcurrentUpdates(t *testing.T) {
	for i := 0; i < 100; i++ {
		o := New[int, int](WithSize[int, int](4))
		o.Set(1, 1)
		n := New[int, int](WithSize[int, int](4))
		o.CloneTo(n)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 50; j++ {
				o.SetWithExpire(1, j, time.Now().Add(time.Hour))
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 50; j++ {
				n.SetWithExpire(1, j, time.Now().Add(time.Hour))
				n.Get(1)
			}
		}()
		close(start)
		wg.Wait()
	}
}
