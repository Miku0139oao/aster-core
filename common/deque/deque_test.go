package deque

import (
	"testing"
	"time"
)

func TestGrowOnZeroValueShrinkToFit(t *testing.T) {
	var q Deque[int]
	q.Grow(8)
	q.PushBack(1)
	q.PushBack(2)

	done := make(chan struct{})
	go func() {
		defer close(done)
		q.IterPopFront()(func(int) bool { return false })
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("IterPopFront hung in shrinkToFit after Grow on zero-value Deque")
	}
	if q.Len() != 1 || q.Front() != 2 {
		t.Fatalf("unexpected deque state after partial iteration: len=%d front=%d", q.Len(), q.Front())
	}
}

func TestCopyShrinkToFit(t *testing.T) {
	var src Deque[int]
	for i := 0; i < 4; i++ {
		src.PushBack(i)
	}
	var q Deque[int]
	if n := q.Copy(src); n != 4 {
		t.Fatalf("Copy returned %d, want 4", n)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		popped := 0
		q.IterPopBack()(func(int) bool {
			popped++
			return popped < 2
		})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("IterPopBack hung in shrinkToFit after Copy")
	}
	if q.Len() != 2 || q.Front() != 0 || q.Back() != 1 {
		t.Fatalf("unexpected deque state after partial iteration: len=%d front=%d back=%d", q.Len(), q.Front(), q.Back())
	}
}
