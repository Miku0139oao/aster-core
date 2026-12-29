package singleflight

import (
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestGroupStoreResultDoesNotRetainError(t *testing.T) {
	var g Group[int]
	g.StoreResult = true

	boom := errors.New("boom")
	inFn := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	var leadErr, dupErr error
	var leadShared, dupShared bool

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, leadErr, leadShared = g.Do("k", func() (int, error) {
			close(inFn)
			<-release
			return 0, boom
		})
	}()

	<-inFn
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, dupErr, dupShared = g.Do("k", func() (int, error) {
			t.Error("duplicate call unexpectedly executed fn")
			return 1, nil
		})
	}()

	// Wait for the duplicate to have joined the in-flight call.
	for deadline := time.Now().Add(5 * time.Second); ; {
		g.mu.Lock()
		joined := g.m["k"] != nil && g.m["k"].dups > 0
		g.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("duplicate call did not join the in-flight call")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()

	if leadErr != boom || dupErr != boom {
		t.Fatalf("expected both callers to receive boom, got leader=%v duplicate=%v", leadErr, dupErr)
	}
	if !leadShared || !dupShared {
		t.Fatalf("expected both callers to see shared=true, got leader=%v duplicate=%v", leadShared, dupShared)
	}

	// The failed call must not be retained: a later call must run fn again.
	v, err, shared := g.Do("k", func() (int, error) {
		return 42, nil
	})
	if err != nil || v != 42 || shared {
		t.Fatalf("expected fresh result (42, nil, false), got (%d, %v, %v)", v, err, shared)
	}

	// Successful results are still retained when StoreResult is set.
	v, err, shared = g.Do("k", func() (int, error) {
		t.Error("stored result unexpectedly recomputed")
		return 0, nil
	})
	if err != nil || v != 42 || !shared {
		t.Fatalf("expected stored result (42, nil, true), got (%d, %v, %v)", v, err, shared)
	}
}

func TestGroupStoreResultConcurrentDo(t *testing.T) {
	var g Group[int]
	g.StoreResult = true

	for i := 0; i < 2000; i++ {
		key := strconv.Itoa(i)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for j := 0; j < 4; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, _ = g.Do(key, func() (int, error) { return i, nil })
			}()
		}
		close(start)
		wg.Wait()
	}
}
