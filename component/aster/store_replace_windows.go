package aster

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

const (
	storeReplaceTimeout  = 2 * time.Second
	storeReplaceMinDelay = 5 * time.Millisecond
	storeReplaceMaxDelay = 100 * time.Millisecond
)

func replaceStoreFile(source, target string) error {
	return retryStoreReplace(storeReplaceTimeout, func() error {
		return windows.Rename(source, target)
	})
}

// retryStoreReplace repeats replace while another process, such as a virus
// scanner or an indexer, briefly holds one of the files open without sharing
// delete access. The last error is returned once timeout is reached.
func retryStoreReplace(timeout time.Duration, replace func() error) error {
	deadline := time.Now().Add(timeout)
	delay := storeReplaceMinDelay
	for {
		err := replace()
		if err == nil || !isStoreFileBusy(err) || time.Until(deadline) < delay {
			return err
		}
		time.Sleep(delay)
		delay = min(delay*2, storeReplaceMaxDelay)
	}
}

// isStoreFileBusy also accepts access denied, which is what Windows reports
// when the file being replaced is the one that is open.
func isStoreFileBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
