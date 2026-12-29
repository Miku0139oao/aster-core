package resource

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

type fetcherTestVehicle struct{}

func (fetcherTestVehicle) Read(context.Context, utils.HashType) ([]byte, utils.HashType, error) {
	return nil, utils.HashType{}, errors.New("not used")
}
func (fetcherTestVehicle) Write([]byte) error  { return nil }
func (fetcherTestVehicle) Path() string        { return "" }
func (fetcherTestVehicle) Url() string         { return "" }
func (fetcherTestVehicle) Proxy() string       { return "" }
func (fetcherTestVehicle) Type() P.VehicleType { return P.Compatible }

// scriptedVehicle answers reads from a function and stores writes in a real
// file, so tests can follow what a later Initial finds on disk.
type scriptedVehicle struct {
	kind  P.VehicleType
	path  string
	read  func(ctx context.Context) ([]byte, error)
	reads atomic.Int32
}

func (v *scriptedVehicle) Read(ctx context.Context, _ utils.HashType) ([]byte, utils.HashType, error) {
	v.reads.Add(1)
	buf, err := v.read(ctx)
	if err != nil {
		return nil, utils.HashType{}, err
	}
	return buf, utils.MakeHash(buf), nil
}
func (v *scriptedVehicle) Write(buf []byte) error { return os.WriteFile(v.path, buf, 0o600) }
func (v *scriptedVehicle) Path() string           { return v.path }
func (v *scriptedVehicle) Url() string            { return "" }
func (v *scriptedVehicle) Proxy() string          { return "" }
func (v *scriptedVehicle) Type() P.VehicleType    { return v.kind }

// newScriptedVehicle returns an HTTP vehicle whose local file does not exist.
func newScriptedVehicle(t *testing.T, read func(ctx context.Context) ([]byte, error)) *scriptedVehicle {
	t.Helper()
	return &scriptedVehicle{
		kind: P.HTTP,
		path: filepath.Join(t.TempDir(), "resource.txt"),
		read: read,
	}
}

func scriptedContent(content string) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return []byte(content), nil }
}

func scriptedError(err error) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return nil, err }
}

// writeLocalFile creates the local file as if it was last updated age ago.
func writeLocalFile(t *testing.T, vehicle *scriptedVehicle, content string, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(vehicle.path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	modTime := time.Now().Add(-age)
	if err := os.Chtimes(vehicle.path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

var errScriptedParse = errors.New("unsupported content")

// parseScripted accepts everything that does not start with "bad".
func parseScripted(buf []byte) (string, error) {
	if strings.HasPrefix(string(buf), "bad") {
		return "", errScriptedParse
	}
	return string(buf), nil
}

func newScriptedFetcher(interval time.Duration, vehicle P.Vehicle) *Fetcher[string] {
	return NewFetcher[string]("test", interval, vehicle, nil, parseScripted, nil)
}

// closeInBubble closes the fetcher and waits until its goroutines are gone.
func closeInBubble(t *testing.T, fetcher *Fetcher[string]) {
	t.Helper()
	if err := fetcher.Close(); err != nil {
		t.Error(err)
	}
	synctest.Wait()
}

func setRandomFloat64(t *testing.T, value float64) {
	t.Helper()
	previous := randomFloat64
	randomFloat64 = func() float64 { return value }
	t.Cleanup(func() { randomFloat64 = previous })
}

func requireReads(t *testing.T, vehicle *scriptedVehicle, want int32) {
	t.Helper()
	if reads := vehicle.reads.Load(); reads != want {
		t.Fatalf("vehicle reads = %d, want %d", reads, want)
	}
}

func requireLastError(t *testing.T, reporter LastErrorReporter, want string) {
	t.Helper()
	message, at := reporter.LastError()
	if message != want {
		t.Fatalf("last error = %q, want %q", message, want)
	}
	if at.IsZero() != (want == "") {
		t.Fatalf("last error %q has time %v", message, at)
	}
}

func TestFetcherCloseFencesUpdateCallback(t *testing.T) {
	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	var callbacks atomic.Int64
	fetcher := NewFetcher("test", 0, fetcherTestVehicle{}, nil, func(data []byte) ([]byte, error) {
		return append([]byte(nil), data...), nil
	}, func([]byte) {
		callbacks.Add(1)
		close(callbackStarted)
		<-releaseCallback
	})

	updateDone := make(chan error, 1)
	go func() {
		_, _, err := fetcher.SideUpdate([]byte("first"))
		updateDone <- err
	}()
	select {
	case <-callbackStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not start")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- fetcher.Close() }()
	select {
	case <-closeDone:
		t.Fatal("Close returned before the callback transaction finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseCallback)
	if err := <-updateDone; err != nil {
		t.Fatal(err)
	}
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}

	if _, _, err := fetcher.SideUpdate([]byte("second")); !errors.Is(err, context.Canceled) {
		t.Fatalf("post-close update error = %v", err)
	}
	if callbacks.Load() != 1 {
		t.Fatalf("post-close callback count = %d", callbacks.Load())
	}
	if err := fetcher.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLastErrorClearsOnSuccess(t *testing.T) {
	errDownload := errors.New("unexpected status: 403 Forbidden")
	var available atomic.Bool
	vehicle := newScriptedVehicle(t, func(context.Context) ([]byte, error) {
		if !available.Load() {
			return nil, errDownload
		}
		return []byte("first"), nil
	})
	fetcher := newScriptedFetcher(0, vehicle)
	t.Cleanup(func() { _ = fetcher.Close() })
	requireLastError(t, fetcher, "")

	if _, err := fetcher.Initial(); !errors.Is(err, errDownload) {
		t.Fatalf("Initial error = %v, want %v", err, errDownload)
	}
	requireLastError(t, fetcher, errDownload.Error())

	available.Store(true)
	if _, _, err := fetcher.Update(); err != nil {
		t.Fatal(err)
	}
	requireLastError(t, fetcher, "")

	available.Store(false)
	if _, _, err := fetcher.Update(); !errors.Is(err, errDownload) {
		t.Fatalf("Update error = %v, want %v", err, errDownload)
	}
	requireLastError(t, fetcher, errDownload.Error())

	if _, _, err := fetcher.SideUpdate([]byte("second")); err != nil {
		t.Fatal(err)
	}
	requireLastError(t, fetcher, "")

	if _, _, err := fetcher.SideUpdate([]byte("bad")); !errors.Is(err, errScriptedParse) {
		t.Fatalf("SideUpdate error = %v, want %v", err, errScriptedParse)
	}
	requireLastError(t, fetcher, errScriptedParse.Error())

	// The rejected content did not replace the local copy.
	if _, err := fetcher.Initial(); err != nil {
		t.Fatal(err)
	}
	requireLastError(t, fetcher, "")
}

func TestCloseDuringDownloadIsNotAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vehicle := newScriptedVehicle(t, func(ctx context.Context) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		fetcher := newScriptedFetcher(0, vehicle)
		done := make(chan error, 1)
		go func() {
			_, _, err := fetcher.Update()
			done <- err
		}()
		synctest.Wait()
		requireReads(t, vehicle, 1)

		if err := fetcher.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Update error = %v, want %v", err, context.Canceled)
		}
		requireLastError(t, fetcher, "")
	})
}

func TestOutdatedResourceIsRefreshedOnceAfterDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = time.Hour
		setRandomFloat64(t, 0.5) // half of the delay, no change of the interval
		vehicle := newScriptedVehicle(t, scriptedContent("remote"))
		writeLocalFile(t, vehicle, "local", 2*interval)
		fetcher := newScriptedFetcher(interval, vehicle)
		defer closeInBubble(t, fetcher)

		begin := time.Now()
		contents, err := fetcher.Initial()
		if err != nil || contents != "local" {
			t.Fatalf("Initial = %q, %v", contents, err)
		}
		if elapsed := time.Since(begin); elapsed != 0 {
			t.Fatalf("Initial waited %v", elapsed)
		}

		synctest.Sleep(maxForceUpdateDelay/2 - time.Millisecond)
		requireReads(t, vehicle, 0)
		synctest.Sleep(time.Millisecond)
		requireReads(t, vehicle, 1)

		// The refresh starts a new interval instead of being repeated.
		synctest.Sleep(interval - time.Millisecond)
		requireReads(t, vehicle, 1)
		synctest.Sleep(time.Millisecond)
		requireReads(t, vehicle, 2)
	})
}

func TestUpdateIntervalIsSpread(t *testing.T) {
	const interval = time.Hour
	for _, test := range []struct {
		name    string
		random  float64
		updates []time.Duration // approximate times since Initial
	}{
		{name: "earliest", random: 0, updates: []time.Duration{57 * time.Minute, 114 * time.Minute}},
		{name: "latest", random: 0.999, updates: []time.Duration{63 * time.Minute, 126 * time.Minute}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setRandomFloat64(t, test.random)
				vehicle := newScriptedVehicle(t, scriptedContent("remote"))
				writeLocalFile(t, vehicle, "local", 0)
				fetcher := newScriptedFetcher(interval, vehicle)
				defer closeInBubble(t, fetcher)

				begin := time.Now()
				if _, err := fetcher.Initial(); err != nil {
					t.Fatal(err)
				}
				for i, at := range test.updates {
					synctest.Sleep(at - time.Minute - time.Since(begin))
					requireReads(t, vehicle, int32(i))
					synctest.Sleep(2 * time.Minute)
					requireReads(t, vehicle, int32(i)+1)
				}
			})
		})
	}
}

func TestSpreadIntervalDoesNotOverflow(t *testing.T) {
	setRandomFloat64(t, 0.999)
	if spread := spreadInterval(math.MaxInt64); spread <= 0 {
		t.Fatalf("spread interval = %v", spread)
	}
}

func TestFirstDownloadIsNotDelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setRandomFloat64(t, 0.999)
		vehicle := newScriptedVehicle(t, scriptedContent("remote"))
		fetcher := newScriptedFetcher(time.Hour, vehicle)
		defer closeInBubble(t, fetcher)

		begin := time.Now()
		contents, err := fetcher.Initial()
		if err != nil || contents != "remote" {
			t.Fatalf("Initial = %q, %v", contents, err)
		}
		requireReads(t, vehicle, 1)
		if _, _, err = fetcher.Update(); err != nil {
			t.Fatal(err)
		}
		requireReads(t, vehicle, 2)
		if elapsed := time.Since(begin); elapsed != 0 {
			t.Fatalf("loading waited %v", elapsed)
		}
	})
}
