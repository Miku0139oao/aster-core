package resource

import (
	"context"
	"runtime"
	"strings"
)

const (
	maxConcurrentDownloads     = 8
	maxConcurrentDownloadsMIPS = 4
	maxConcurrentParses        = 4
)

// The slots are shared by every Fetcher in the process. They bound the peak
// memory of loading many resources at once, for example at startup or when all
// of them became outdated while the device was off.
//
// Rules for callers:
//   - take a slot before loadBufMutex, never while holding it, because Close
//     waits for that mutex;
//   - never take a slot while holding one of the same kind.
//
// Parsing a classical rule set may download missing geodata while it holds a
// parse slot. That can delay other resources but cannot deadlock, because the
// geodata download takes no slot.
var (
	downloadSlots = newLoadSlots(downloadLimit(runtime.GOARCH))
	parseSlots    = newLoadSlots(parseLimit(runtime.GOMAXPROCS(0)))
)

func downloadLimit(goarch string) int {
	if strings.HasPrefix(goarch, "mips") {
		return maxConcurrentDownloadsMIPS
	}
	return maxConcurrentDownloads
}

func parseLimit(procs int) int {
	return min(max(1, procs), maxConcurrentParses)
}

// loadSlots is a counting semaphore. Its capacity is the number of holders.
type loadSlots chan struct{}

func newLoadSlots(limit int) loadSlots {
	return make(loadSlots, limit)
}

// acquire waits for a free slot or for ctx. On success the caller must call
// release exactly once; on failure release is nil and nothing is held.
func (s loadSlots) acquire(ctx context.Context) (release func(), err error) {
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case s <- struct{}{}:
		return func() { <-s }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
