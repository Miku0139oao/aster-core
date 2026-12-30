package executor

import (
	"sync/atomic"
	"time"
)

// ApplyResult is the outcome of the latest attempt to load a configuration.
type ApplyResult struct {
	// At is a Unix timestamp in seconds, zero before the first attempt.
	At    int64  `json:"at"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

var lastApply atomic.Pointer[ApplyResult]

// RecordApply stores the outcome of a load attempt, including attempts that
// failed while reading or parsing the configuration.
func RecordApply(err error) {
	result := &ApplyResult{At: time.Now().Unix(), OK: err == nil}
	if err != nil {
		result.Error = err.Error()
	}
	lastApply.Store(result)
}

// LastApply returns the latest recorded outcome.
func LastApply() ApplyResult {
	if result := lastApply.Load(); result != nil {
		return *result
	}
	return ApplyResult{}
}
