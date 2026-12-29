package tunnel

import (
	"fmt"
	"slices"
	"strings"
	stdatomic "sync/atomic"
	"testing"

	"github.com/Miku0139oao/aster-core/log"
)

// udpDropReasonSerial keeps the reasons of repeated runs apart in the retained
// log.
var udpDropReasonSerial stdatomic.Int64

func restoreUDPDropCounter(t *testing.T, counter *stdatomic.Uint64) {
	t.Helper()
	old := counter.Load()
	t.Cleanup(func() { counter.Store(old) })
}

func TestDropCountersIncrease(t *testing.T) {
	t.Run("full flow queue", func(t *testing.T) {
		restoreUDPDropCounter(t, &udpFlowQueueDrops)
		const extra = 5
		var released stdatomic.Int64
		sender := newPacketSender().(*packetSender)
		t.Cleanup(sender.Close)
		before := UDPDropStats().FlowQueueFull

		for i := 0; i < packetSenderCapacity(); i++ {
			sender.Send(newDropCountAdapter(&released))
		}
		if got := UDPDropStats().FlowQueueFull - before; got != 0 {
			t.Fatalf("%d drops counted while the queue had room", got)
		}
		for i := 0; i < extra; i++ {
			sender.Send(newDropCountAdapter(&released))
		}
		if got := UDPDropStats().FlowQueueFull - before; got != extra {
			t.Fatalf("flow queue drops = %d, want %d", got, extra)
		}
		if got := sender.droppedFull.Load(); got != extra {
			t.Fatalf("drops of this flow = %d, want %d", got, extra)
		}
		if got := released.Load(); got != extra {
			t.Fatalf("released packets = %d, want %d", got, extra)
		}

		// A closed flow is not an overloaded one.
		sender.Close()
		sender.Send(newDropCountAdapter(&released))
		if got := UDPDropStats().FlowQueueFull - before; got != extra {
			t.Fatalf("flow queue drops after close = %d, want %d", got, extra)
		}
	})

	for _, test := range []struct {
		name    string
		counter *stdatomic.Uint64
		field   func(UDPDrops) uint64
	}{
		{"worker queue", &udpWorkerQueueDrops, func(d UDPDrops) uint64 { return d.WorkerQueueFull }},
		{"flow queue", &udpFlowQueueDrops, func(d UDPDrops) uint64 { return d.FlowQueueFull }},
		{"flow table", &udpNATAdmissionDrops, func(d UDPDrops) uint64 { return d.NATAdmission }},
	} {
		t.Run(test.name, func(t *testing.T) {
			restoreUDPDropCounter(t, test.counter)
			before := test.field(UDPDropStats())
			recordUDPDrop(test.counter, "test drop")
			if got := test.field(UDPDropStats()) - before; got != 1 {
				t.Fatalf("reported drops grew by %d, want 1", got)
			}
		})
	}
}

func TestDropWarningsAreRateLimited(t *testing.T) {
	var counter stdatomic.Uint64
	reason := fmt.Sprintf("test drop reason %d", udpDropReasonSerial.Add(1))
	for i := 0; i < 10; i++ {
		recordUDPDrop(&counter, reason)
	}
	if got := counter.Load(); got != 10 {
		t.Fatalf("counted %d drops, want 10", got)
	}

	var got []string
	for _, entry := range log.Recent() {
		if strings.Contains(entry.Message, reason+";") {
			got = append(got, entry.Message)
		}
	}
	var want []string
	for _, drops := range []int{1, 2, 4, 8} {
		want = append(want, fmt.Sprintf("[UDP] %s; dropped %d packets", reason, drops))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("warnings = %q, want %q", got, want)
	}
}
