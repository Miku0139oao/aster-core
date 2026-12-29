package arc

import (
	"math/rand"
	"testing"
	"time"

	list "github.com/bahlo/generic-list-go"
)

func TestInsertion(t *testing.T) {
	cache := New[string, string](WithSize[string, string](3))
	if got, want := cache.Len(), 0; got != want {
		t.Errorf("empty cache.Len(): got %d want %d", cache.Len(), want)
	}

	const (
		k1 = "Hello"
		k2 = "Hallo"
		k3 = "Ciao"
		k4 = "Salut"

		v1 = "World"
		v2 = "Worlds"
		v3 = "Welt"
	)

	// Insert the first value
	cache.Set(k1, v1)
	if got, want := cache.Len(), 1; got != want {
		t.Errorf("insertion of key #%d: cache.Len(): got %d want %d", want, cache.Len(), want)
	}
	if got, ok := cache.Get(k1); !ok || got != v1 {
		t.Errorf("cache.Get(%v): got (%v,%t) want (%v,true)", k1, got, ok, v1)
	}

	// Replace existing value for a given key
	cache.Set(k1, v2)
	if got, want := cache.Len(), 1; got != want {
		t.Errorf("re-insertion: cache.Len(): got %d want %d", cache.Len(), want)
	}
	if got, ok := cache.Get(k1); !ok || got != v2 {
		t.Errorf("re-insertion: cache.Get(%v): got (%v,%t) want (%v,true)", k1, got, ok, v2)
	}

	// Add a second different key
	cache.Set(k2, v3)
	if got, want := cache.Len(), 2; got != want {
		t.Errorf("insertion of key #%d: cache.Len(): got %d want %d", want, cache.Len(), want)
	}
	if got, ok := cache.Get(k1); !ok || got != v2 {
		t.Errorf("cache.Get(%v): got (%v,%t) want (%v,true)", k1, got, ok, v2)
	}
	if got, ok := cache.Get(k2); !ok || got != v3 {
		t.Errorf("cache.Get(%v): got (%v,%t) want (%v,true)", k2, got, ok, v3)
	}

	// Fill cache
	cache.Set(k3, v1)
	if got, want := cache.Len(), 3; got != want {
		t.Errorf("insertion of key #%d: cache.Len(): got %d want %d", want, cache.Len(), want)
	}

	// Exceed size, this should not exceed size:
	cache.Set(k4, v1)
	if got, want := cache.Len(), 3; got != want {
		t.Errorf("insertion of key out of size: cache.Len(): got %d want %d", cache.Len(), want)
	}
}

func TestEviction(t *testing.T) {
	size := 3
	cache := New[string, string](WithSize[string, string](size))
	if got, want := cache.Len(), 0; got != want {
		t.Errorf("empty cache.Len(): got %d want %d", cache.Len(), want)
	}

	tests := []struct {
		k, v string
	}{
		{"k1", "v1"},
		{"k2", "v2"},
		{"k3", "v3"},
		{"k4", "v4"},
	}
	for i, tt := range tests[:size] {
		cache.Set(tt.k, tt.v)
		if got, want := cache.Len(), i+1; got != want {
			t.Errorf("insertion of key #%d: cache.Len(): got %d want %d", want, cache.Len(), want)
		}
	}

	// Exceed size and check we don't outgrow it:
	cache.Set(tests[size].k, tests[size].v)
	if got := cache.Len(); got != size {
		t.Errorf("insertion of overflow key #%d: cache.Len(): got %d want %d", 4, cache.Len(), size)
	}

	// Check that LRU got evicted:
	if got, ok := cache.Get(tests[0].k); ok || got != "" {
		t.Errorf("cache.Get(%v): got (%v,%t) want (<nil>,true)", tests[0].k, got, ok)
	}

	for _, tt := range tests[1:] {
		if got, ok := cache.Get(tt.k); !ok || got != tt.v {
			t.Errorf("cache.Get(%v): got (%v,%t) want (%v,true)", tt.k, got, ok, tt.v)
		}
	}
}

// TestGetGhostDoesNotMutate checks that reading a key that only survives as a
// ghost in B1/B2 is a pure miss: it must not evict live entries or change Len.
func TestGetGhostDoesNotMutate(t *testing.T) {
	cache := New[string, string](WithSize[string, string](2))
	cache.Set("A", "a")
	cache.Set("B", "b")
	if got, ok := cache.Get("A"); !ok || got != "a" {
		t.Fatalf("Get(A): got (%q,%t) want (\"a\",true)", got, ok)
	}
	// B is evicted from T1 into B1 as a ghost.
	cache.Set("C", "c")

	for i := 0; i < 3; i++ {
		if got, ok := cache.Get("B"); ok || got != "" {
			t.Fatalf("ghost Get(B) #%d: got (%q,%t) want (\"\",false)", i, got, ok)
		}
		if got, want := cache.Len(), 2; got != want {
			t.Fatalf("Len() after ghost Get(B) #%d: got %d want %d", i, got, want)
		}
	}
	if got, _, ok := cache.GetWithExpire("B"); ok {
		t.Fatalf("ghost GetWithExpire(B): got (%q,_,true) want miss", got)
	}
	if got, want := cache.Len(), 2; got != want {
		t.Fatalf("Len() after ghost GetWithExpire(B): got %d want %d", got, want)
	}
	if got, ok := cache.Get("A"); !ok || got != "a" {
		t.Fatalf("Get(A) after ghost miss: got (%q,%t) want (\"a\",true)", got, ok)
	}
	if got, ok := cache.Get("C"); !ok || got != "c" {
		t.Fatalf("Get(C) after ghost miss: got (%q,%t) want (\"c\",true)", got, ok)
	}
}

// TestDeleteGhostKeepsLen checks that dropping a ghost from B1/B2 while
// inserting a new key does not decrement Len, which counts live entries only.
func TestDeleteGhostKeepsLen(t *testing.T) {
	cache := New[string, string](WithSize[string, string](2))
	cache.Set("A", "a")
	cache.Set("B", "b")
	cache.Get("A")
	cache.Set("C", "c") // evicts B into B1
	// T1=[C], B1=[B], T2=[A]: inserting D hits Case IV A and drops ghost B
	// from B1 before evicting C.
	cache.Set("D", "d")
	if got, want := cache.Len(), 2; got != want {
		t.Fatalf("Len() = %d want %d", got, want)
	}
	if got, ok := cache.Get("A"); !ok || got != "a" {
		t.Fatalf("Get(A): got (%q,%t) want (\"a\",true)", got, ok)
	}
	if got, ok := cache.Get("D"); !ok || got != "d" {
		t.Fatalf("Get(D): got (%q,%t) want (\"d\",true)", got, ok)
	}
}

func checkARCInvariants[K comparable, V any](t *testing.T, a *ARC[K, V], capacity int) {
	t.Helper()
	live := 0
	for e := a.t1.Front(); e != nil; e = e.Next() {
		if e.Value.ghost {
			t.Fatalf("ghost entry in T1: %v", e.Value.key)
		}
		live++
	}
	for e := a.t2.Front(); e != nil; e = e.Next() {
		if e.Value.ghost {
			t.Fatalf("ghost entry in T2: %v", e.Value.key)
		}
		live++
	}
	for b := a.b1.Front(); b != nil; b = b.Next() {
		if !b.Value.ghost {
			t.Fatalf("live entry in B1: %v", b.Value.key)
		}
	}
	for b := a.b2.Front(); b != nil; b = b.Next() {
		if !b.Value.ghost {
			t.Fatalf("live entry in B2: %v", b.Value.key)
		}
	}
	if got := a.len; got != live {
		t.Fatalf("a.len = %d, live entries in T1+T2 = %d", got, live)
	}
	if got := a.Len(); got < 0 || got > capacity {
		t.Fatalf("Len() = %d out of range [0,%d]", got, capacity)
	}
	if got := a.t1.Len() + a.b1.Len(); got > capacity {
		t.Fatalf("|T1|+|B1| = %d exceeds capacity %d", got, capacity)
	}
	if got := a.t1.Len() + a.t2.Len() + a.b1.Len() + a.b2.Len(); got > 2*capacity {
		t.Fatalf("total entries = %d exceeds 2*capacity %d", got, 2*capacity)
	}
	// Every entry in the lists is in the map, and the map holds no live entry
	// missing from the lists.
	listed := 0
	for _, lst := range []*list.List[*entry[K, V]]{a.t1, a.t2, a.b1, a.b2} {
		for e := lst.Front(); e != nil; e = e.Next() {
			listed++
			if got, ok := a.cache[e.Value.key]; !ok || got != e.Value {
				t.Fatalf("entry %v in list missing or mismatched in cache map", e.Value.key)
			}
		}
	}
	if listed != len(a.cache) {
		t.Fatalf("listed entries = %d, cache map size = %d", listed, len(a.cache))
	}
}

// TestNonPositiveSizeDoesNotPanic checks that New without WithSize, or with a
// non-positive size, falls back to a positive capacity instead of panicking on
// the first Set.
func TestNonPositiveSizeDoesNotPanic(t *testing.T) {
	for name, cache := range map[string]*ARC[int, int]{
		"default":  New[int, int](),
		"zero":     New[int, int](WithSize[int, int](0)),
		"negative": New[int, int](WithSize[int, int](-5)),
	} {
		t.Run(name, func(t *testing.T) {
			r := rand.New(rand.NewSource(1))
			for i := 0; i < 200; i++ {
				switch r.Intn(4) {
				case 0:
					cache.Set(i%4, i)
				case 1:
					cache.Get(i % 4)
				case 2:
					cache.Delete(i % 4)
				default:
					cache.SetWithExpire(i%4, i, time.Unix(int64(i), 0))
				}
				checkARCInvariants(t, cache, 1)
			}
		})
	}
}

// TestInvariantsRandomized drives the cache with a deterministic random
// sequence and checks ARC invariants after every operation.
func TestInvariantsRandomized(t *testing.T) {
	for _, capacity := range []int{1, 2, 4} {
		r := rand.New(rand.NewSource(1))
		cache := New[int, int](WithSize[int, int](capacity))
		for i := 0; i < 3000; i++ {
			key := r.Intn(8)
			switch r.Intn(5) {
			case 0:
				cache.Set(key, i)
			case 1:
				cache.Get(key)
			case 2:
				cache.GetWithExpire(key)
			case 3:
				cache.Delete(key)
			default:
				cache.SetWithExpire(key, i, time.Unix(int64(i), 0))
			}
			checkARCInvariants(t, cache, capacity)
		}
	}
}
