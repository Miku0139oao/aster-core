package outbound

// singlePacketDevice moves one packet per call between the IP stack and a
// userspace WireGuard device. Everything else goes to the wrapped device.
type singlePacketDevice struct {
	wireguardDevice
}

func (singlePacketDevice) BatchSize() int {
	return 1
}

// limitDeviceBatch keeps the packet buffers of a WireGuard device small in low
// memory builds. The WireGuard device takes its batch size from the larger of
// the bind and the IP stack, and its TUN reader holds a buffer of up to 64 KiB
// per slot. The bind already asks for one slot in these builds, but the MIPS
// stack always asks for 64, which is about 4 MiB per outbound.
func limitDeviceBatch(tunDevice wireguardDevice, lowMemory bool) wireguardDevice {
	if !lowMemory || tunDevice.BatchSize() <= 1 {
		return tunDevice
	}
	return singlePacketDevice{tunDevice}
}
