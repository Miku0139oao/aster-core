package util

import (
	"sync"
	"time"
)

// NewDeadlineWatcher runs timeOut after ddl unless the returned done function
// is called first. It uses time.AfterFunc so no goroutine exists until the
// deadline actually fires.
func NewDeadlineWatcher(ddl time.Duration, timeOut func()) (done func()) {
	var mu sync.Mutex
	armed := true
	timer := time.AfterFunc(ddl, func() {
		mu.Lock()
		if !armed {
			mu.Unlock()
			return
		}
		armed = false
		mu.Unlock()
		timeOut()
	})
	return func() {
		mu.Lock()
		armed = false
		timer.Stop()
		mu.Unlock()
	}
}
