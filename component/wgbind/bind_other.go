//go:build !linux

package wgbind

import "net"

func batchSize() int {
	return 1
}

// newBatchIO returns nil: these platforms have no system call that moves
// several datagrams.
func newBatchIO(*net.UDPConn) batchIO {
	return nil
}
