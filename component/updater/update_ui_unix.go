//go:build !windows

package updater

import (
	"errors"
	"syscall"
)

// isCrossDevice reports whether err is a rename failure caused by source and
// destination being on different devices.
func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
