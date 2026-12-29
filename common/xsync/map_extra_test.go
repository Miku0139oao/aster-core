package xsync

import (
	"strconv"
	"testing"
	"time"
)

func TestMapOfLoadOrStoreFn(t *testing.T) {
	const numEntries = 1000
	m := NewMap[string, int]()
	for i := 0; i < numEntries; i++ {
		v, loaded := m.LoadOrStoreFn(strconv.Itoa(i), func() int {
			return i
		})
		if loaded {
			t.Fatalf("value not computed for %d", i)
		}
		if v != i {
			t.Fatalf("values do not match for %d: %v", i, v)
		}
	}
	for i := 0; i < numEntries; i++ {
		v, loaded := m.LoadOrStoreFn(strconv.Itoa(i), func() int {
			return i
		})
		if !loaded {
			t.Fatalf("value not loaded for %d", i)
		}
		if v != i {
			t.Fatalf("values do not match for %d: %v", i, v)
		}
	}
}

func TestMapClearDuringInProgressResize(t *testing.T) {
	const numEntries = 100
	m := NewMap[int, int]()
	for i := 0; i < numEntries; i++ {
		m.Store(i, i)
	}

	// Simulate a resizer that has claimed a resize sequence (odd) and
	// published its next table, but is held back by helpers so that the
	// resize stays in progress while Clear is invoked.
	table := m.table.Load()
	seq := resizeSeq(m.resizeCtl.Load())
	if !m.resizeCtl.CompareAndSwap(resizeCtl(seq, 0), resizeCtl(seq+1, 0)) {
		t.Fatal("failed to claim resize sequence")
	}
	newTable := newMapTable[int, int](len(table.buckets)<<1, table.seed)
	m.resizeIdx.Store(0)
	m.nextTable.Store(newTable)
	m.transfer(table, newTable)
	m.resizeCtl.Store(resizeCtl(seq+1, maxResizeHelpersLimit))

	cleared := make(chan struct{})
	go func() {
		m.Clear()
		close(cleared)
	}()

	// Give Clear time to observe the in-progress resize and block waiting
	// for it to finish, then let the resizer publish its table.
	time.Sleep(50 * time.Millisecond)
	m.table.Store(newTable)
	m.nextTable.Store(nil)
	m.resizeMu.Lock()
	m.resizeCtl.Store(resizeCtl(seq+2, 0))
	m.resizeCond.Broadcast()
	m.resizeMu.Unlock()

	select {
	case <-cleared:
	case <-time.After(5 * time.Second):
		t.Fatal("Clear did not complete")
	}
	if size := m.Size(); size != 0 {
		t.Fatalf("map was not cleared after concurrent resize: size=%d", size)
	}
}

func TestMapOfLoadOrStoreFn_FunctionCalledOnce(t *testing.T) {
	m := NewMap[int, int]()
	for i := 0; i < 100; {
		m.LoadOrStoreFn(i, func() (v int) {
			v, i = i, i+1
			return v
		})
	}
	m.Range(func(k, v int) bool {
		if k != v {
			t.Fatalf("%dth key is not equal to value %d", k, v)
		}
		return true
	})
}
