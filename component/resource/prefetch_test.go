package resource

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	P "github.com/Miku0139oao/aster-core/constant/provider"
)

func TestPrefetch(t *testing.T) {
	t.Run("skipped", testPrefetchSkipped)
	t.Run("success", testPrefetchSuccess)
	t.Run("invalid content", testPrefetchInvalidContent)
	t.Run("failure with interval", testPrefetchFailureWithInterval)
	t.Run("failure without interval", testPrefetchFailureWithoutInterval)
	t.Run("retried prefetch", testPrefetchRetried)
}

func testPrefetchSkipped(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(t *testing.T, vehicle *scriptedVehicle, fetcher *Fetcher[string])
	}{
		{
			name: "file vehicle",
			prepare: func(_ *testing.T, vehicle *scriptedVehicle, _ *Fetcher[string]) {
				vehicle.kind = P.File
			},
		},
		{
			name: "bundled file",
			prepare: func(_ *testing.T, _ *scriptedVehicle, fetcher *Fetcher[string]) {
				fetcher.bundleFile = func() (fs.File, error) { return nil, fs.ErrNotExist }
			},
		},
		{
			name: "local file",
			prepare: func(t *testing.T, vehicle *scriptedVehicle, _ *Fetcher[string]) {
				writeLocalFile(t, vehicle, "local", 0)
			},
		},
		{
			name: "closed",
			prepare: func(t *testing.T, _ *scriptedVehicle, fetcher *Fetcher[string]) {
				if err := fetcher.Close(); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "started",
			prepare: func(t *testing.T, _ *scriptedVehicle, fetcher *Fetcher[string]) {
				if _, err := fetcher.Initial(); err == nil {
					t.Fatal("Initial succeeded without content")
				}
				if !fetcher.Started() {
					t.Fatal("fetcher is not started")
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			vehicle := newScriptedVehicle(t, scriptedError(errors.New("connection refused")))
			fetcher := newScriptedFetcher(0, vehicle)
			t.Cleanup(func() { _ = fetcher.Close() })
			test.prepare(t, vehicle, fetcher)

			reads := vehicle.reads.Load()
			if err := fetcher.Prefetch(); err != nil {
				t.Fatalf("Prefetch error = %v", err)
			}
			requireReads(t, vehicle, reads)
		})
	}
}

func testPrefetchSuccess(t *testing.T) {
	var updates atomic.Int32
	vehicle := newScriptedVehicle(t, scriptedContent("remote"))
	fetcher := NewFetcher[string]("test", 0, vehicle, nil, parseScripted, func(string) { updates.Add(1) })
	t.Cleanup(func() { _ = fetcher.Close() })

	if err := fetcher.Prefetch(); err != nil {
		t.Fatal(err)
	}
	requireReads(t, vehicle, 1)
	if stored, err := os.ReadFile(vehicle.path); err != nil || string(stored) != "remote" {
		t.Fatalf("local file = %q, %v", stored, err)
	}
	if fetcher.Started() || fetcher.currentHash().IsValid() || fetcher.backoff.Attempt() != 0 || updates.Load() != 0 {
		t.Fatal("Prefetch changed the state of the fetcher")
	}

	contents, err := fetcher.Initial()
	if err != nil || contents != "remote" {
		t.Fatalf("Initial = %q, %v", contents, err)
	}
	requireReads(t, vehicle, 1)
	if updates.Load() != 1 {
		t.Fatalf("published updates = %d, want 1", updates.Load())
	}
}

func testPrefetchInvalidContent(t *testing.T) {
	var valid atomic.Bool
	vehicle := newScriptedVehicle(t, func(context.Context) ([]byte, error) {
		if !valid.Load() {
			return []byte("bad gateway"), nil
		}
		return []byte("remote"), nil
	})
	fetcher := newScriptedFetcher(0, vehicle)
	t.Cleanup(func() { _ = fetcher.Close() })

	// The content is not parsed, so this is only noticed by Initial.
	if err := fetcher.Prefetch(); err != nil {
		t.Fatal(err)
	}
	valid.Store(true)
	contents, err := fetcher.Initial()
	if err != nil || contents != "remote" {
		t.Fatalf("Initial = %q, %v", contents, err)
	}
	requireReads(t, vehicle, 2)
	requireLastError(t, fetcher, "")
}

func testPrefetchFailureWithInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errTimeout := errors.New("connection timed out")
		var available atomic.Bool
		vehicle := newScriptedVehicle(t, func(context.Context) ([]byte, error) {
			if !available.Load() {
				time.Sleep(DefaultHttpTimeout)
				return nil, errTimeout
			}
			return []byte("remote"), nil
		})
		fetcher := newScriptedFetcher(time.Hour, vehicle)
		defer closeInBubble(t, fetcher)

		if err := fetcher.Prefetch(); !errors.Is(err, errTimeout) {
			t.Fatalf("Prefetch error = %v, want %v", err, errTimeout)
		}
		if fetcher.Started() || fetcher.backoff.Attempt() != 0 {
			t.Fatal("Prefetch changed the state of the fetcher")
		}

		begin := time.Now()
		if _, err := fetcher.Initial(); !errors.Is(err, errTimeout) {
			t.Fatalf("Initial error = %v, want %v", err, errTimeout)
		}
		if elapsed := time.Since(begin); elapsed != 0 {
			t.Fatalf("Initial waited %v", elapsed)
		}
		if !fetcher.Started() || fetcher.backoff.Attempt() != 1 {
			t.Fatalf("started = %v, attempts = %v", fetcher.Started(), fetcher.backoff.Attempt())
		}
		requireLastError(t, fetcher, errTimeout.Error())

		// The first retry waits between one and two times the shortest backoff.
		available.Store(true)
		synctest.Sleep(minRetryDelay - time.Millisecond)
		requireReads(t, vehicle, 1)
		synctest.Sleep(minRetryDelay + time.Millisecond)
		requireReads(t, vehicle, 2)
		requireLastError(t, fetcher, "")
		if stored, err := os.ReadFile(vehicle.path); err != nil || string(stored) != "remote" {
			t.Fatalf("local file = %q, %v", stored, err)
		}
	})
}

func testPrefetchFailureWithoutInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setRandomFloat64(t, 0.5)
		errRefused := errors.New("connection refused")
		vehicle := newScriptedVehicle(t, scriptedError(errRefused))
		fetcher := newScriptedFetcher(0, vehicle)
		defer closeInBubble(t, fetcher)

		if err := fetcher.Prefetch(); !errors.Is(err, errRefused) {
			t.Fatalf("Prefetch error = %v, want %v", err, errRefused)
		}
		if _, err := fetcher.Initial(); !errors.Is(err, errRefused) {
			t.Fatalf("Initial error = %v, want %v", err, errRefused)
		}

		delay := minRetryDelay + maxForceUpdateDelay/2
		synctest.Sleep(delay - time.Millisecond)
		requireReads(t, vehicle, 1)
		synctest.Sleep(time.Millisecond)
		requireReads(t, vehicle, 2)

		// Without an interval there is exactly one background attempt.
		synctest.Sleep(24 * time.Hour)
		requireReads(t, vehicle, 2)
	})
}

func testPrefetchRetried(t *testing.T) {
	var available atomic.Bool
	vehicle := newScriptedVehicle(t, func(context.Context) ([]byte, error) {
		if !available.Load() {
			return nil, errors.New("connection refused")
		}
		return []byte("remote"), nil
	})
	fetcher := newScriptedFetcher(0, vehicle)
	t.Cleanup(func() { _ = fetcher.Close() })

	if err := fetcher.Prefetch(); err == nil {
		t.Fatal("Prefetch succeeded without content")
	}
	available.Store(true)
	if err := fetcher.Prefetch(); err != nil {
		t.Fatal(err)
	}
	// The earlier failure is forgotten, so Initial may download again when the
	// local copy is gone.
	if err := os.Remove(vehicle.path); err != nil {
		t.Fatal(err)
	}
	contents, err := fetcher.Initial()
	if err != nil || contents != "remote" {
		t.Fatalf("Initial = %q, %v", contents, err)
	}
	requireReads(t, vehicle, 3)
}
