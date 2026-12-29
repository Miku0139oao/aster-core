package resource

import (
	"context"
	"errors"
	"time"
)

// LastErrorReporter is implemented by providers backed by a Fetcher.
type LastErrorReporter interface {
	// LastError returns the message and time of the most recent failed load.
	// The message is empty when the latest load succeeded or none happened yet.
	LastError() (message string, at time.Time)
}

type fetchError struct {
	message string
	at      time.Time
}

// LastError implements LastErrorReporter.
func (f *Fetcher[V]) LastError() (message string, at time.Time) {
	if last := f.lastError.Load(); last != nil {
		return last.message, last.at
	}
	return "", time.Time{}
}

// recordResult stores the final outcome of a load. A nil error clears the
// previous failure, and a load stopped by Close leaves it unchanged. It does not
// take loadBufMutex, so it is safe to call from code that already holds it.
func (f *Fetcher[V]) recordResult(err error) {
	if err == nil {
		f.lastError.Store(nil)
		return
	}
	if f.canceledByClose(err) {
		return
	}
	f.lastError.Store(&fetchError{message: err.Error(), at: time.Now()})
}

// canceledByClose reports whether err only says that Close stopped the load.
func (f *Fetcher[V]) canceledByClose(err error) bool {
	return f.closed.Load() && errors.Is(err, context.Canceled)
}
