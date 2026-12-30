package tunnel

const (
	// senderCapacity is the most packets one flow may queue while its Process
	// loop is busy dialing, resolving or writing. A TUN device with GSO can hand
	// over up to 128 datagrams of one flow at once, so a lower limit loses part
	// of a single burst. The channel allocates every slot up front, which is
	// 2 KiB per flow on 64-bit platforms.
	senderCapacity          = 128
	senderCapacityLowMemory = 16 // under with_low_memory
)
