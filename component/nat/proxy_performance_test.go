package nat

import (
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
)

type benchmarkWriteBack struct{}

type benchmarkPacketSender struct {
	C.PacketSender
}

func (*benchmarkWriteBack) WriteBack(b []byte, _ net.Addr) (int, error) {
	return len(b), nil
}

func BenchmarkWriteBackProxyUpdate(b *testing.B) {
	proxy := NewWriteBackProxy(&benchmarkWriteBack{})
	target := &benchmarkWriteBack{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		proxy.UpdateWriteBack(target)
	}
}

func BenchmarkWriteBackProxyCall(b *testing.B) {
	proxy := NewWriteBackProxy(&benchmarkWriteBack{})
	payload := make([]byte, 1200)
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := proxy.WriteBack(payload, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTableExistingFlow(b *testing.B) {
	table := New()
	key := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345")}
	sender := &benchmarkPacketSender{}
	maker := func() C.PacketSender { return sender }
	if _, loaded, admitted := table.GetOrCreate(key, maker); loaded || !admitted {
		b.Fatal("first lookup unexpectedly loaded")
	}
	if _, loaded, admitted := table.GetOrCreate(key, maker); !loaded || !admitted {
		b.Fatal("failed to prime NAT last-hit cache")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, loaded, admitted := table.GetOrCreate(key, maker)
		if !loaded || !admitted || got != sender {
			b.Fatal("existing NAT flow was not found")
		}
	}
}

func BenchmarkTableExistingFlowParallel(b *testing.B) {
	table := New()
	key := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345")}
	sender := &benchmarkPacketSender{}
	maker := func() C.PacketSender { return sender }
	if _, loaded, admitted := table.GetOrCreate(key, maker); loaded || !admitted {
		b.Fatal("first lookup unexpectedly loaded")
	}
	if _, loaded, admitted := table.GetOrCreate(key, maker); !loaded || !admitted {
		b.Fatal("failed to prime NAT last-hit cache")
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			got, loaded, admitted := table.GetOrCreate(key, maker)
			if !loaded || !admitted || got != sender {
				b.Fatal("existing NAT flow was not found")
			}
		}
	})
}

func BenchmarkTableExistingFlow64(b *testing.B) {
	table := New()
	sender := &benchmarkPacketSender{}
	maker := func() C.PacketSender { return sender }
	keys := make([]C.UDPNatKey, 64)
	for i := range keys {
		keys[i] = C.UDPNatKey{AddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), uint16(10000+i))}
		if _, loaded, admitted := table.GetOrCreate(keys[i], maker); loaded || !admitted {
			b.Fatal("failed to create NAT flow")
		}
	}
	for i := range keys {
		if _, loaded, admitted := table.GetOrCreate(keys[i], maker); !loaded || !admitted {
			b.Fatal("failed to prime NAT last-hit cache")
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := keys[i&63]
		got, loaded, admitted := table.GetOrCreate(key, maker)
		if !loaded || !admitted || got != sender {
			b.Fatal("existing NAT flow was not found")
		}
	}
}

// BenchmarkTableExistingFlowK sweeps concurrent flow counts. The last-hit
// cache is sticky per slot, so above natHitSlots flows every extra flow pays a
// full xsync lookup on each packet. This is the regime that matters for a real
// UDP association table; the fixed 64-flow benchmark cannot see it. Ports are
// unique randomized ephemeral ports like a real client population instead of a
// fixed odd stride that artificially avoided slot collisions.
func BenchmarkTableExistingFlowK(b *testing.B) {
	for _, flows := range []int{32, 256, 1024} {
		b.Run(strconv.Itoa(flows), func(b *testing.B) {
			table := New()
			sender := &benchmarkPacketSender{}
			maker := func() C.PacketSender { return sender }
			keys := make([]C.UDPNatKey, flows)
			rng := rand.New(rand.NewSource(1))
			ports := rng.Perm(28232)
			for i := range keys {
				keys[i] = C.UDPNatKey{AddrPort: netip.AddrPortFrom(
					netip.AddrFrom4([4]byte{192, 0, 2, 1}), uint16(32768+ports[i]))}
				if _, loaded, admitted := table.GetOrCreate(keys[i], maker); loaded || !admitted {
					b.Fatal("failed to create NAT flow")
				}
			}
			for i := range keys {
				if _, loaded, admitted := table.GetOrCreate(keys[i], maker); !loaded || !admitted {
					b.Fatal("failed to prime NAT last-hit cache")
				}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, loaded, admitted := table.GetOrCreate(keys[i%flows], maker)
				if !loaded || !admitted || got != sender {
					b.Fatal("existing NAT flow was not found")
				}
			}
		})
	}
}

// BenchmarkTableExistingFlowSharedPort exercises many LAN clients that reuse
// the same fixed source port (game consoles, QUIC, WireGuard, VoIP). Hashing
// only the port collapsed all of these onto one sticky slot; hashing the full
// flow identity spreads them across the cache.
func BenchmarkTableExistingFlowSharedPort(b *testing.B) {
	for _, flows := range []int{32, 256, 1024} {
		b.Run(strconv.Itoa(flows), func(b *testing.B) {
			table := New()
			sender := &benchmarkPacketSender{}
			maker := func() C.PacketSender { return sender }
			keys := make([]C.UDPNatKey, flows)
			for i := range keys {
				keys[i] = C.UDPNatKey{AddrPort: netip.AddrPortFrom(
					netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), 3074)}
				if _, loaded, admitted := table.GetOrCreate(keys[i], maker); loaded || !admitted {
					b.Fatal("failed to create NAT flow")
				}
			}
			for i := range keys {
				if _, loaded, admitted := table.GetOrCreate(keys[i], maker); !loaded || !admitted {
					b.Fatal("failed to prime NAT last-hit cache")
				}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, loaded, admitted := table.GetOrCreate(keys[i%flows], maker)
				if !loaded || !admitted || got != sender {
					b.Fatal("existing NAT flow was not found")
				}
			}
		})
	}
}

// BenchmarkTableLocalConnHit measures the real sticky-hit path for a reply
// datagram: last-hit slot lookup, localMu, netip.AddrPort map lookup and the
// atomic last-used refresh. It should stay allocation-free.
func BenchmarkTableLocalConnHit(b *testing.B) {
	table := New()
	flow := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345")}
	if _, _, admitted := table.GetOrCreate(flow, func() C.PacketSender { return nil }); !admitted {
		b.Fatal("failed to create NAT entry")
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close(); table.Delete(flow) })
	remote := netip.MustParseAddrPort("198.51.100.1:53")
	if _, err := table.GetOrCreateLocalConn(flow, remote, localConnMaker(func(func()) (*net.UDPConn, error) {
		return conn, nil
	})); err != nil {
		b.Fatal(err)
	}
	missingMaker := localConnMaker(func(func()) (*net.UDPConn, error) { b.Fatal("maker called on hit"); return nil, nil })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := table.GetOrCreateLocalConn(flow, remote, missingMaker)
		if err != nil || got != conn {
			b.Fatalf("conn=%v err=%v", got, err)
		}
	}
}

// BenchmarkTableLocalConnTouch measures the reader-side idle refresh callback
// bound to a created local socket: no table lookup and no mutex.
func BenchmarkTableLocalConnTouch(b *testing.B) {
	table := New()
	flow := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.2:12345")}
	if _, _, admitted := table.GetOrCreate(flow, func() C.PacketSender { return nil }); !admitted {
		b.Fatal("failed to create NAT entry")
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close(); table.Delete(flow) })
	var touch func()
	if _, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.2:53"), localConnMaker(func(t func()) (*net.UDPConn, error) {
		touch = t
		return conn, nil
	})); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		touch()
	}
}

// BenchmarkTableExistingFlowRawK mirrors BenchmarkTableExistingFlowK for
// inbounds whose NAT keys carry a raw custom address instead of an AddrPort.
func BenchmarkTableExistingFlowRawK(b *testing.B) {
	for _, flows := range []int{32, 256, 1024} {
		b.Run(strconv.Itoa(flows), func(b *testing.B) {
			table := New()
			sender := &benchmarkPacketSender{}
			maker := func() C.PacketSender { return sender }
			keys := make([]C.UDPNatKey, flows)
			for i := range keys {
				keys[i] = C.UDPNatKey{Raw: fmt.Sprintf("00000000-0000-4000-8000-%012d", i)}
				if _, loaded, admitted := table.GetOrCreate(keys[i], maker); loaded || !admitted {
					b.Fatal("failed to create NAT flow")
				}
			}
			for i := range keys {
				if _, loaded, admitted := table.GetOrCreate(keys[i], maker); !loaded || !admitted {
					b.Fatal("failed to prime NAT last-hit cache")
				}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, loaded, admitted := table.GetOrCreate(keys[i%flows], maker)
				if !loaded || !admitted || got != sender {
					b.Fatal("existing NAT flow was not found")
				}
			}
		})
	}
}

func BenchmarkTableFill4096(b *testing.B) {
	maker := func() C.PacketSender { return &benchmarkPacketSender{} }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		table := New()
		for j := 0; j < 4096; j++ {
			key := C.UDPNatKey{AddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, byte(j >> 16), byte(j >> 8), byte(j)}), uint16(j+1))}
			if _, loaded, admitted := table.GetOrCreate(key, maker); loaded || !admitted {
				b.Fatal("fill lookup failed")
			}
		}
	}
}

func BenchmarkWriteBackProxyParallel(b *testing.B) {
	proxy := NewWriteBackProxy(&benchmarkWriteBack{})
	target := &benchmarkWriteBack{}
	payload := make([]byte, 1200)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			if i&7 == 0 {
				proxy.UpdateWriteBack(target)
			}
			if _, err := proxy.WriteBack(payload, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestWriteBackProxyConcurrentUpdateAndCall(t *testing.T) {
	proxy := NewWriteBackProxy(&benchmarkWriteBack{})
	targets := []*benchmarkWriteBack{{}, {}, {}}
	payload := make([]byte, 64)
	const workers = 8
	const iters = 10000
	var wg sync.WaitGroup
	wg.Add(workers * 2)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for n := 0; n < iters; n++ {
				proxy.UpdateWriteBack(targets[n%len(targets)])
			}
		}()
		go func() {
			defer wg.Done()
			for n := 0; n < iters; n++ {
				if got, err := proxy.WriteBack(payload, nil); err != nil || got != len(payload) {
					t.Errorf("WriteBack = %d, %v", got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestWriteBackProxyIgnoresNilUpdate(t *testing.T) {
	proxy := NewWriteBackProxy(&benchmarkWriteBack{})
	proxy.UpdateWriteBack(nil)
	payload := []byte("x")
	n, err := proxy.WriteBack(payload, nil)
	if err != nil || n != len(payload) {
		t.Fatalf("nil update dropped the target: n=%d err=%v", n, err)
	}
}
