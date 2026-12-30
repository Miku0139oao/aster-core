package resource

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
)

// setLoadSlots replaces the process-wide slots. Inside a synctest bubble it also
// makes waiting for a slot visible to the bubble.
func setLoadSlots(t *testing.T, downloads, parses int) {
	t.Helper()
	previousDownloads, previousParses := downloadSlots, parseSlots
	downloadSlots, parseSlots = newLoadSlots(downloads), newLoadSlots(parses)
	t.Cleanup(func() { downloadSlots, parseSlots = previousDownloads, previousParses })
}

func requireFreeSlots(t *testing.T) {
	t.Helper()
	if downloads, parses := len(downloadSlots), len(parseSlots); downloads != 0 || parses != 0 {
		t.Fatalf("slots still in use: %d downloads, %d parses", downloads, parses)
	}
}

// concurrencyGauge records how many callers were inside at the same time.
type concurrencyGauge struct {
	total   atomic.Int32
	running atomic.Int32
	peak    atomic.Int32
}

func (g *concurrencyGauge) hold(duration time.Duration) {
	g.total.Add(1)
	running := g.running.Add(1)
	defer g.running.Add(-1)
	for {
		peak := g.peak.Load()
		if running <= peak || g.peak.CompareAndSwap(peak, running) {
			break
		}
	}
	time.Sleep(duration)
}

func runConcurrently(t *testing.T, loads []func() error) {
	t.Helper()
	var wg sync.WaitGroup
	for _, load := range loads {
		wg.Go(func() {
			if err := load(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestLoadLimits(t *testing.T) {
	for goarch, want := range map[string]int{
		"386": 8, "amd64": 8, "arm": 8, "arm64": 8,
		"mips": 4, "mipsle": 4, "mips64": 4, "mips64le": 4,
	} {
		if limit := downloadLimit(goarch); limit != want {
			t.Errorf("download limit on %s = %d, want %d", goarch, limit, want)
		}
	}
	for procs, want := range map[int]int{0: 1, 1: 1, 2: 2, 4: 4, 16: 4} {
		if limit := parseLimit(procs); limit != want {
			t.Errorf("parse limit with %d procs = %d, want %d", procs, limit, want)
		}
	}
}

func TestParseConcurrencyLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2
		setLoadSlots(t, maxConcurrentDownloads, limit)
		var gauge concurrencyGauge
		newFetcher := func(vehicle *scriptedVehicle) *Fetcher[string] {
			fetcher := NewFetcher[string]("test", 0, vehicle, nil, func(buf []byte) (string, error) {
				gauge.hold(time.Second)
				return string(buf), nil
			}, nil)
			t.Cleanup(func() { _ = fetcher.Close() })
			return fetcher
		}

		var loads []func() error
		for range 4 {
			localVehicle := newScriptedVehicle(t, scriptedError(errors.New("unexpected download")))
			writeLocalFile(t, localVehicle, "local", 0)
			local := newFetcher(localVehicle)
			remote := newFetcher(newScriptedVehicle(t, scriptedContent("remote")))
			side := newFetcher(newScriptedVehicle(t, scriptedError(errors.New("unexpected download"))))
			loads = append(loads,
				func() error { _, err := local.Initial(); return err },
				func() error { _, _, err := remote.Update(); return err },
				func() error { _, _, err := side.SideUpdate([]byte("side")); return err },
			)
		}
		runConcurrently(t, loads)

		if total := gauge.total.Load(); total != int32(len(loads)) {
			t.Fatalf("parsed %d resources, want %d", total, len(loads))
		}
		if peak := gauge.peak.Load(); peak != limit {
			t.Fatalf("parsed %d resources at the same time, want %d", peak, limit)
		}
		requireFreeSlots(t)
	})
}

func TestDownloadConcurrencyLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2
		setLoadSlots(t, limit, maxConcurrentParses)
		var gauge concurrencyGauge
		newFetcher := func(content string) *Fetcher[string] {
			fetcher := newScriptedFetcher(0, newScriptedVehicle(t, func(context.Context) ([]byte, error) {
				gauge.hold(time.Second)
				return []byte(content), nil
			}))
			t.Cleanup(func() { _ = fetcher.Close() })
			return fetcher
		}

		var loads []func() error
		for i := range 3 {
			content := strconv.Itoa(i)
			prefetched, initial, updated := newFetcher(content), newFetcher(content), newFetcher(content)
			loads = append(loads,
				prefetched.Prefetch,
				func() error { _, err := initial.Initial(); return err },
				func() error { _, _, err := updated.Update(); return err },
			)
		}
		runConcurrently(t, loads)

		if total := gauge.total.Load(); total != int32(len(loads)) {
			t.Fatalf("downloaded %d resources, want %d", total, len(loads))
		}
		if peak := gauge.peak.Load(); peak != limit {
			t.Fatalf("downloaded %d resources at the same time, want %d", peak, limit)
		}
		requireFreeSlots(t)
	})
}

func TestLocalFileIsReadInsideParseSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setLoadSlots(t, 1, 1)
		vehicle := newScriptedVehicle(t, scriptedError(errors.New("unexpected download")))
		writeLocalFile(t, vehicle, "before", 0)
		fetcher := newScriptedFetcher(0, vehicle)
		defer closeInBubble(t, fetcher)

		release, err := parseSlots.acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan string, 1)
		go func() {
			contents, err := fetcher.Initial()
			if err != nil {
				t.Error(err)
			}
			done <- contents
		}()
		synctest.Wait()

		// Content that appears while Initial waits is what it has to load.
		writeLocalFile(t, vehicle, "after", 0)
		release()
		if contents := <-done; contents != "after" {
			t.Fatalf("Initial = %q, want the content written while it waited", contents)
		}
		requireFreeSlots(t)
	})
}

func TestInitialReleasesSlotBeforeFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setLoadSlots(t, 1, 1)
		bundle := fstest.MapFS{"rules": &fstest.MapFile{Data: []byte("bad bundle")}}
		vehicle := newScriptedVehicle(t, scriptedContent("remote"))
		writeLocalFile(t, vehicle, "bad local file", 0)
		fetcher := newScriptedFetcher(0, vehicle)
		fetcher.bundleFile = func() (fs.File, error) { return bundle.Open("rules") }
		defer closeInBubble(t, fetcher)

		contents, err := fetcher.Initial()
		if err != nil || contents != "remote" {
			t.Fatalf("Initial = %q, %v", contents, err)
		}
		requireFreeSlots(t)
	})
}

func TestFailedLoadReleasesSlots(t *testing.T) {
	setLoadSlots(t, 1, 1)
	errRefused := errors.New("connection refused")

	unreachable := newScriptedFetcher(0, newScriptedVehicle(t, scriptedError(errRefused)))
	t.Cleanup(func() { _ = unreachable.Close() })
	if err := unreachable.Prefetch(); !errors.Is(err, errRefused) {
		t.Fatalf("Prefetch error = %v, want %v", err, errRefused)
	}
	requireFreeSlots(t)
	if _, _, err := unreachable.Update(); !errors.Is(err, errRefused) {
		t.Fatalf("Update error = %v, want %v", err, errRefused)
	}
	requireFreeSlots(t)

	invalid := newScriptedFetcher(0, newScriptedVehicle(t, scriptedContent("bad")))
	t.Cleanup(func() { _ = invalid.Close() })
	if _, _, err := invalid.Update(); !errors.Is(err, errScriptedParse) {
		t.Fatalf("Update error = %v, want %v", err, errScriptedParse)
	}
	requireFreeSlots(t)
	if _, _, err := invalid.SideUpdate([]byte("bad")); !errors.Is(err, errScriptedParse) {
		t.Fatalf("SideUpdate error = %v, want %v", err, errScriptedParse)
	}
	requireFreeSlots(t)
}

func TestCloseWhileWaitingForSlot(t *testing.T) {
	for _, test := range []struct {
		name      string
		slots     *loadSlots
		localFile bool
		load      func(fetcher *Fetcher[string]) error
	}{
		{
			name:  "prefetch",
			slots: &downloadSlots,
			load:  func(fetcher *Fetcher[string]) error { return fetcher.Prefetch() },
		},
		{
			name:  "update waiting to download",
			slots: &downloadSlots,
			load:  func(fetcher *Fetcher[string]) error { _, _, err := fetcher.Update(); return err },
		},
		{
			name:  "update waiting to parse",
			slots: &parseSlots,
			load:  func(fetcher *Fetcher[string]) error { _, _, err := fetcher.Update(); return err },
		},
		{
			name:  "side update",
			slots: &parseSlots,
			load: func(fetcher *Fetcher[string]) error {
				_, _, err := fetcher.SideUpdate([]byte("side"))
				return err
			},
		},
		{
			name:  "initial from remote",
			slots: &downloadSlots,
			load:  func(fetcher *Fetcher[string]) error { _, err := fetcher.Initial(); return err },
		},
		{
			name:      "initial from local file",
			slots:     &parseSlots,
			localFile: true,
			load:      func(fetcher *Fetcher[string]) error { _, err := fetcher.Initial(); return err },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setLoadSlots(t, 1, 1)
				vehicle := newScriptedVehicle(t, scriptedContent("remote"))
				if test.localFile {
					writeLocalFile(t, vehicle, "local", 0)
				}
				fetcher := NewFetcher[string]("test", time.Hour, vehicle, nil, parseScripted, func(string) {
					t.Error("content was published without a slot")
				})
				defer closeInBubble(t, fetcher)
				release, err := test.slots.acquire(t.Context())
				if err != nil {
					t.Fatal(err)
				}

				done := make(chan error, 1)
				go func() { done <- test.load(fetcher) }()
				synctest.Wait()
				select {
				case err = <-done:
					t.Fatalf("load finished without a slot: %v", err)
				default:
				}

				begin := time.Now()
				if err = fetcher.Close(); err != nil {
					t.Fatal(err)
				}
				if err = <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("load error = %v, want %v", err, context.Canceled)
				}
				if elapsed := time.Since(begin); elapsed != 0 {
					t.Fatalf("Close and the load took %v", elapsed)
				}
				requireLastError(t, fetcher, "")
				if !test.localFile {
					if _, err = os.Stat(vehicle.path); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("local file after Close: %v", err)
					}
				}

				release()
				requireFreeSlots(t)
			})
		})
	}
}
