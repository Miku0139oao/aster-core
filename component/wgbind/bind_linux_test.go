//go:build !race

package wgbind

import (
	"fmt"
	"testing"

	"github.com/Miku0139oao/aster-core/constant/features"

	wireguard "github.com/metacubex/sing-wireguard"
	"github.com/metacubex/wireguard-go/conn"
)

// The race detector makes sync.Pool drop items at random, so allocations can
// only be counted without it.
func TestSendDoesNotAllocate(t *testing.T) {
	if features.WithLowMemory {
		t.Skip("batching is disabled in low-memory builds")
	}
	for _, mode := range testModes {
		for _, count := range []int{1, maxBatchSize, 2 * maxBatchSize} {
			t.Run(fmt.Sprintf("%s/%d", mode.name, count), func(t *testing.T) {
				// The server does not read. What exceeds its buffer is dropped,
				// which does not matter to the sender.
				_, address := listenLoopback(t)
				bind, _, _ := openTestBind(t, newTestDialer(), mode.isConnect, address, [3]uint8{1, 2, 3})
				bind.SetReservedForEndpoint(address, [3]uint8{4, 5, 6})
				packets := testPackets(count)
				endpoint := conn.Endpoint(wireguard.Endpoint(address))
				if err := bind.Send(packets, endpoint); err != nil {
					t.Fatal(err)
				}
				var sendErr error
				allocs := testing.AllocsPerRun(1000, func() {
					if err := bind.Send(packets, endpoint); err != nil {
						sendErr = err
					}
				})
				if sendErr != nil {
					t.Fatal(sendErr)
				}
				if allocs != 0 {
					t.Fatalf("sending %d packets allocates %v times, want 0", count, allocs)
				}
			})
		}
	}
}
