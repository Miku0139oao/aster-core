package singleflight

import (
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
)

// counted returns a function that stores value and counts how often it ran.
func counted(runs *int, value int) func() (int, error) {
	return func() (int, error) {
		*runs++
		return value, nil
	}
}

func TestRetain(t *testing.T) {
	t.Run("stored results", func(t *testing.T) {
		g := Group[int]{StoreResult: true}
		var keptRuns, droppedRuns int
		_, _, _ = g.Do("kept", counted(&keptRuns, 1))
		_, _, _ = g.Do("dropped", counted(&droppedRuns, 2))

		asked := map[string]int{}
		g.Retain(func(key string) bool {
			asked[key]++
			return key == "kept"
		})
		if len(asked) != 2 || asked["kept"] != 1 || asked["dropped"] != 1 {
			t.Fatalf("Retain asked about %v, want each stored key once", asked)
		}

		if v, err, _ := g.Do("kept", counted(&keptRuns, 10)); v != 1 || err != nil || keptRuns != 1 {
			t.Fatalf("kept result = (%d, %v) after %d runs, want the stored 1 after 1 run", v, err, keptRuns)
		}
		if v, err, _ := g.Do("dropped", counted(&droppedRuns, 20)); v != 20 || err != nil || droppedRuns != 2 {
			t.Fatalf("dropped result = (%d, %v) after %d runs, want a new 20 after 2 runs", v, err, droppedRuns)
		}
	})

	t.Run("failed calls", func(t *testing.T) {
		g := Group[int]{StoreResult: true}
		failure := errors.New("failure")
		if _, err, _ := g.Do("key", func() (int, error) { return 0, failure }); !errors.Is(err, failure) {
			t.Fatalf("Do error = %v, want %v", err, failure)
		}
		g.Retain(func(key string) bool {
			t.Errorf("Retain asked about %q, which has no stored result", key)
			return false
		})
	})

	t.Run("calls in flight", func(t *testing.T) {
		g := Group[int]{StoreResult: true}
		entered := make(chan struct{})
		release := make(chan struct{})
		result := g.DoChan("key", func() (int, error) {
			close(entered)
			<-release
			return 1, nil
		})
		<-entered

		g.Retain(func(key string) bool {
			t.Errorf("Retain asked about %q while it is in flight", key)
			return false
		})
		close(release)
		if r := <-result; r.Val != 1 || r.Err != nil {
			t.Fatalf("call in flight returned (%d, %v), want (1, nil)", r.Val, r.Err)
		}

		// Had Retain removed the call, its result would not have been stored.
		var runs int
		if v, _, _ := g.Do("key", counted(&runs, 2)); v != 1 || runs != 0 {
			t.Fatalf("result = %d after %d more runs, want the stored 1", v, runs)
		}
		g.Retain(func(string) bool { return false })
		if v, _, _ := g.Do("key", counted(&runs, 2)); v != 2 || runs != 1 {
			t.Fatalf("result = %d after %d more runs, want a new 2", v, runs)
		}
	})

	t.Run("unused group", func(t *testing.T) {
		var g Group[int]
		g.Retain(func(string) bool { return false })
	})
}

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
