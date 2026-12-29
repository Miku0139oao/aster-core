package outbound

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/constant/features"
)

func newWGBatchTestDevice(t *testing.T, mode string) wireguardDevice {
	t.Helper()
	stack, err := newIPStack(IPStackOption{Mode: mode}, []netip.Prefix{netip.PrefixFrom(wgTestClientIP, 32)}, 1408)
	if err != nil {
		t.Fatal(err)
	}
	tunDevice, err := newWireguardDevice(stack)
	if err != nil {
		_ = stack.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tunDevice.Close() })
	return tunDevice
}

func wgBatchTestModes() []string {
	if features.WithGVisor {
		return []string{ipStackMips, ipStackGVisor}
	}
	return []string{ipStackMips}
}

func TestLimitDeviceBatch(t *testing.T) {
	for _, mode := range wgBatchTestModes() {
		t.Run(mode, func(t *testing.T) {
			tunDevice := newWGBatchTestDevice(t, mode)
			if got := limitDeviceBatch(tunDevice, false); got != tunDevice {
				t.Fatalf("a standard build got %T, want the device unchanged", got)
			}
			if got := limitDeviceBatch(tunDevice, true).BatchSize(); got != 1 {
				t.Fatalf("BatchSize = %d in a low memory build, want 1", got)
			}
		})
	}
}

// TestLimitedDeviceDeliversQueuedPackets checks that packets which are already
// queued when the reader arrives come out one by one and none is lost.
func TestLimitedDeviceDeliversQueuedPackets(t *testing.T) {
	const packetCount = 8
	tunDevice := limitDeviceBatch(newWGBatchTestDevice(t, ipStackMips), true)
	pc, err := tunDevice.ListenUDP(context.Background(), "udp", netip.AddrPort{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	destination := net.UDPAddrFromAddrPort(netip.AddrPortFrom(wgTestServerIP, wgTestEchoPort))
	missing := make(map[string]struct{}, packetCount)
	for i := range packetCount {
		payload := fmt.Sprintf("datagram-%d", i)
		missing[payload] = struct{}{}
		if _, err = pc.WriteTo([]byte(payload), destination); err != nil {
			t.Fatal(err)
		}
	}

	// Closing the device ends a Read that would otherwise wait forever.
	timer := time.AfterFunc(wgTestTimeout, func() { _ = tunDevice.Close() })
	defer timer.Stop()
	const offset = 16
	buffers := make([][]byte, tunDevice.BatchSize())
	for i := range buffers {
		buffers[i] = make([]byte, 2048)
	}
	sizes := make([]int, len(buffers))
	for len(missing) > 0 {
		n, err := tunDevice.Read(buffers, sizes, offset)
		if err != nil {
			t.Fatalf("read with %d of %d packets missing: %v", len(missing), packetCount, err)
		}
		if n != 1 {
			t.Fatalf("Read returned %d packets, want 1", n)
		}
		packet := string(buffers[0][offset : offset+sizes[0]])
		for payload := range missing {
			if strings.HasSuffix(packet, payload) {
				delete(missing, payload)
				break
			}
		}
	}
}

// TestWireGuardDeviceBatchSize checks the batch size the WireGuard devices end
// up with, which decides how many packet buffers they hold.
func TestWireGuardDeviceBatchSize(t *testing.T) {
	newAmneziaOption := func(version int) *AmneziaWGOption {
		return &AmneziaWGOption{
			Version: version,
			S1:      15,
			S2:      20,
			H1:      "1001",
			H2:      "1002",
			H3:      "1003",
			H4:      "1004",
		}
	}
	testCases := []struct {
		name    string
		amnezia *AmneziaWGOption
	}{
		{name: "wireguard"},
		{name: "amneziawg v1", amnezia: newAmneziaOption(0)},
		{name: "amneziawg v3", amnezia: newAmneziaOption(3)},
	}
	for _, mode := range wgBatchTestModes() {
		for _, tc := range testCases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				// A loopback endpoint keeps the device startup off the network.
				peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = peer.Close() })

				option := validWireGuardOption()
				option.Server = "127.0.0.1"
				option.Port = peer.LocalAddr().(*net.UDPAddr).Port
				option.IPStack = IPStackOption{Mode: mode}
				option.AmneziaWGOption = tc.amnezia
				proxy, err := NewWireGuard(option)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = proxy.Close() })
				ctx, cancel := context.WithTimeout(context.Background(), wgTestTimeout)
				defer cancel()
				if err = proxy.init0(ctx); err != nil {
					t.Fatal(err)
				}

				wgDevice, _ := proxy.devices()
				sized, ok := wgDevice.(interface{ BatchSize() int })
				if !ok {
					t.Fatalf("%T does not report its batch size", wgDevice)
				}
				want := 1
				if features.WithLowMemory {
					if got := proxy.bind.BatchSize(); got != 1 {
						t.Fatalf("bind BatchSize = %d, want 1", got)
					}
				} else {
					want = max(proxy.bind.BatchSize(), newWGBatchTestDevice(t, mode).BatchSize())
				}
				if got := sized.BatchSize(); got != want {
					t.Fatalf("device BatchSize = %d, want %d", got, want)
				}
			})
		}
	}
}
