package shadowquic

import "time"

const (
	// maxPendingBytes bounds the datagram payload one connection keeps for
	// context IDs whose control message has not arrived yet.
	maxPendingBytes = 1 << 20

	// maxPendingSlots bounds the context IDs one connection tracks before their
	// control message arrives. The same number bounds the packet streams that
	// wait for a control message.
	maxPendingSlots = 256

	// pendingSlotTimeout is how long a context ID may stay without its control
	// message before the retained datagrams are dropped.
	pendingSlotTimeout = 10 * time.Second
)
