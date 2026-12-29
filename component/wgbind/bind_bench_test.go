package wgbind

import (
	"context"
	"net/netip"
	"testing"

	wireguard "github.com/metacubex/sing-wireguard"
	N "github.com/metacubex/sing/common/network"
	"github.com/metacubex/wireguard-go/conn"
)

const (
	benchmarkPackets    = 32
	benchmarkPacketSize = 1400
)

// BenchmarkWireGuardSend compares sing-wireguard's ClientBind with Bind on a
// connected loopback socket, the setup of every single-peer node.
func BenchmarkWireGuardSend(b *testing.B) {
	b.Run("old", func(b *testing.B) {
		benchmarkSend(b, func(dialer N.Dialer, server netip.AddrPort) conn.Bind {
			return wireguard.NewClientBind(context.Background(), new(errorCounter), dialer, true, server, [3]uint8{})
		})
	})
	b.Run("new", func(b *testing.B) {
		benchmarkSend(b, func(dialer N.Dialer, server netip.AddrPort) conn.Bind {
			return New(context.Background(), new(errorCounter), dialer, true, server, [3]uint8{})
		})
	})
}

func benchmarkSend(b *testing.B, newBind func(dialer N.Dialer, server netip.AddrPort) conn.Bind) {
	// Nothing reads the server socket. Once its buffer is full the kernel drops
	// the rest, so both variants pay the same cost behind the send.
	_, address := listenLoopback(b)
	bind := newBind(newTestDialer(), address)
	if _, _, err := bind.Open(0); err != nil {
		b.Fatal(err)
	}
	defer bind.Close()
	endpoint := conn.Endpoint(wireguard.Endpoint(address))
	packets := make([][]byte, benchmarkPackets)
	for i := range packets {
		packets[i] = make([]byte, benchmarkPacketSize)
	}
	// The first send opens the socket.
	if err := bind.Send(packets, endpoint); err != nil {
		b.Fatal(err)
	}

	b.SetBytes(benchmarkPackets * benchmarkPacketSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := bind.Send(packets, endpoint); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*benchmarkPackets), "ns/packet")
}
