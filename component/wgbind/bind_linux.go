package wgbind

import (
	"net"

	"github.com/Miku0139oao/aster-core/constant/features"

	"golang.org/x/net/ipv4"
)

// This file is also built for Android, where golang.org/x/net accepts batches
// but moves one datagram per call.

func batchSize() int {
	if features.WithLowMemory {
		return 1
	}
	return maxBatchSize
}

func newBatchIO(udpConn *net.UDPConn) batchIO {
	if features.WithLowMemory {
		return nil
	}
	return ipv4.NewPacketConn(udpConn)
}
