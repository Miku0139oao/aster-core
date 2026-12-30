package tunnel

import (
	stdatomic "sync/atomic"

	"github.com/Miku0139oao/aster-core/log"
)

// Drop counters by reason. NAT admission drops are counted by
// udpNATAdmissionDrops next to the NAT table.
var (
	udpWorkerQueueDrops stdatomic.Uint64
	udpFlowQueueDrops   stdatomic.Uint64
)

// UDPDrops counts inbound UDP packets the tunnel discarded since startup.
type UDPDrops struct {
	// WorkerQueueFull counts packets dropped because the shared worker queue
	// was full.
	WorkerQueueFull uint64 `json:"worker_queue_full"`
	// FlowQueueFull counts packets dropped because the queue of their flow
	// reached its limit.
	FlowQueueFull uint64 `json:"flow_queue_full"`
	// NATAdmission counts packets dropped because the flow table was full.
	NATAdmission uint64 `json:"nat_admission"`
	// LocalConnRejected counts reply sockets refused by the NAT table limit.
	LocalConnRejected uint64 `json:"local_conn_rejected"`
}

// recordUDPDrop counts one dropped packet. It warns only when the total reaches a
// power of two, so sustained overload is visible without flooding the log.
// reason is a fixed phrase; it must not contain addresses or other packet data.
func recordUDPDrop(counter *stdatomic.Uint64, reason string) {
	if drops := counter.Add(1); drops&(drops-1) == 0 {
		log.Warnln("[UDP] %s; dropped %d packets", reason, drops)
	}
}

// UDPDropStats returns a snapshot of the UDP drop counters.
func UDPDropStats() UDPDrops {
	return UDPDrops{
		WorkerQueueFull:   udpWorkerQueueDrops.Load(),
		FlowQueueFull:     udpFlowQueueDrops.Load(),
		NATAdmission:      udpNATAdmissionDrops.Load(),
		LocalConnRejected: natTable.LocalConnRejected(),
	}
}
