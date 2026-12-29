//go:build windows

package updater

import (
	"errors"

	"golang.org/x/sys/windows"
)

// isCrossDevice reports whether err is a rename failure caused by source and
// destination being on different volumes. On Windows the failure is
// ERROR_NOT_SAME_DEVICE, not Unix's EXDEV (errno 18 is ERROR_NO_MORE_FILES).
func isCrossDevice(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE)
}
