package resource

import (
	"context"
	"os"

	"github.com/Miku0139oao/aster-core/common/utils"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

type prefetchFailure struct {
	err error
}

// Prefetch downloads the resource to its local path when Initial would have to
// fetch it over HTTP, so that a later Initial only reads a local file. It does
// nothing and returns nil when the fetcher was already started or closed, when
// the vehicle is not HTTP, when a bundled file is available, or when the local
// file exists. It never parses the content and never publishes it.
//
// A failure is remembered: the next Initial reports it and leaves the retry to
// the background instead of downloading again.
func (f *Fetcher[V]) Prefetch() error {
	if f.started.Load() || f.closed.Load() || f.vehicle.Type() != P.HTTP || f.bundleFile != nil {
		return nil
	}
	f.prefetchFailure.Store(nil) // only the latest attempt counts
	if _, err := os.Stat(f.vehicle.Path()); err == nil {
		return nil
	}
	if err := f.downloadToFile(); err != nil {
		f.prefetchFailure.Store(&prefetchFailure{err: err})
		return err
	}
	return nil
}

func (f *Fetcher[V]) downloadToFile() error {
	buf, _, err := f.download(utils.HashType{})
	if err != nil {
		return err
	}
	// Same lock as every other write of the local file. It also keeps Close from
	// returning while the write is still running.
	f.loadBufMutex.Lock()
	defer f.loadBufMutex.Unlock()
	if f.closed.Load() {
		return context.Canceled
	}
	return f.vehicle.Write(buf)
}
