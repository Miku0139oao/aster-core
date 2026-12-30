package wgbind

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/constant/features"

	wireguard "github.com/metacubex/sing-wireguard"
	M "github.com/metacubex/sing/common/metadata"
	N "github.com/metacubex/sing/common/network"
	"github.com/metacubex/wireguard-go/conn"
	"golang.org/x/net/ipv4"
)

// testTimeout bounds every wait on the network or on another goroutine.
const testTimeout = 10 * time.Second

var testModes = []struct {
	name      string
	isConnect bool
}{
	{name: "connected", isConnect: true},
	{name: "listening", isConnect: false},
}

type errorCounter struct {
	count atomic.Int32
}

func (c *errorCounter) NewError(context.Context, error) {
	c.count.Add(1)
}

// testDialer opens loopback sockets and publishes every one of them, so a test
// can wait for a dial or break the socket behind the bind's back.
type testDialer struct {
	opened chan *net.UDPConn
	wrap   func(*net.UDPConn) *maskedConn
}

var _ N.Dialer = (*testDialer)(nil)

func newTestDialer() *testDialer {
	return &testDialer{opened: make(chan *net.UDPConn, 16)}
}

func (d *testDialer) DialContext(_ context.Context, _ string, destination M.Socksaddr) (net.Conn, error) {
	udpConn, err := net.DialUDP("udp4", nil, destination.UDPAddr())
	if err != nil {
		return nil, err
	}
	d.opened <- udpConn
	if d.wrap != nil {
		return d.wrap(udpConn), nil
	}
	return udpConn, nil
}

func (d *testDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	d.opened <- udpConn
	if d.wrap != nil {
		return d.wrap(udpConn), nil
	}
	return udpConn, nil
}

func (d *testDialer) waitOpened(t *testing.T) *net.UDPConn {
	t.Helper()
	select {
	case udpConn := <-d.opened:
		return udpConn
	case <-time.After(testTimeout):
		t.Fatal("the bind did not open a socket")
		return nil
	}
}

func listenLoopback(t testing.TB) (*net.UDPConn, netip.AddrPort) {
	t.Helper()
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	_ = server.SetReadBuffer(1 << 20)
	if err = server.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	local := server.LocalAddr().(*net.UDPAddr).AddrPort()
	return server, netip.AddrPortFrom(local.Addr().Unmap(), local.Port())
}

func openTestBind(t testing.TB, dialer N.Dialer, isConnect bool, connectAddr netip.AddrPort, reserved [3]uint8) (*Bind, conn.ReceiveFunc, *errorCounter) {
	t.Helper()
	failures := new(errorCounter)
	bind := New(context.Background(), failures, dialer, isConnect, connectAddr, reserved)
	fns, _, err := bind.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(fns) != 1 {
		t.Fatalf("Open returned %d receive functions, want 1", len(fns))
	}
	t.Cleanup(func() { _ = bind.Close() })
	return bind, fns[0], failures
}

// testPackets returns packets that carry their index and differ in length. The
// reserved bytes hold a marker, so a test can tell whether they were rewritten.
func testPackets(count int) [][]byte {
	packets := make([][]byte, count)
	for i := range packets {
		packet := make([]byte, 64+i*20)
		packet[0] = 4
		packet[1], packet[2], packet[3] = 7, 8, 9
		binary.BigEndian.PutUint32(packet[4:8], uint32(i))
		for j := 8; j < len(packet); j++ {
			packet[j] = byte(i + j)
		}
		packets[i] = packet
	}
	return packets
}

func withReserved(packet []byte, reserved [3]uint8) []byte {
	packet = bytes.Clone(packet)
	copy(packet[1:4], reserved[:])
	return packet
}

// sendAndCheck sends packets to destination and checks that server gets exactly
// them, in order and with the given reserved bytes. It returns their source.
func sendAndCheck(t *testing.T, bind *Bind, server *net.UDPConn, destination netip.AddrPort, packets [][]byte, reserved [3]uint8) netip.AddrPort {
	t.Helper()
	if err := bind.Send(packets, wireguard.Endpoint(destination)); err != nil {
		t.Fatalf("send: %v", err)
	}
	var source netip.AddrPort
	buffer := make([]byte, 2048)
	for i, packet := range packets {
		n, from, err := server.ReadFromUDPAddrPort(buffer)
		if err != nil {
			t.Fatalf("read packet %d: %v", i, err)
		}
		if want := withReserved(packet, reserved); !bytes.Equal(buffer[:n], want) {
			t.Fatalf("packet %d: got %d bytes with header %x, want %d bytes with header %x", i, n, buffer[:min(n, 8)], len(want), want[:8])
		}
		source = from
	}
	return source
}

type receivedPacket struct {
	data     []byte
	endpoint netip.AddrPort
	call     int
}

// pumpReceive runs the receive loop the way a device does, until it fails.
func pumpReceive(bind *Bind, receive conn.ReceiveFunc) (<-chan receivedPacket, <-chan error) {
	packets := make(chan receivedPacket, 256)
	done := make(chan error, 1)
	go func() {
		bufs := make([][]byte, bind.BatchSize())
		for i := range bufs {
			bufs[i] = make([]byte, 2048)
		}
		sizes := make([]int, len(bufs))
		eps := make([]conn.Endpoint, len(bufs))
		for call := 0; ; call++ {
			n, err := receive(bufs, sizes, eps)
			if err != nil {
				done <- err
				return
			}
			for i := range n {
				packets <- receivedPacket{
					data:     bytes.Clone(bufs[i][:sizes[i]]),
					endpoint: netip.AddrPort(eps[i].(wireguard.Endpoint)),
					call:     call,
				}
			}
		}
	}()
	return packets, done
}

func waitPacket(t *testing.T, packets <-chan receivedPacket) receivedPacket {
	t.Helper()
	select {
	case packet := <-packets:
		return packet
	case <-time.After(testTimeout):
		t.Fatal("no packet was received")
		return receivedPacket{}
	}
}

func waitClosed(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("receive returned %v after Close, want net.ErrClosed", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("Close did not end the receive loop")
	}
}

// roundTrip sends one packet through the bind and has server answer it.
func roundTrip(t *testing.T, bind *Bind, packets <-chan receivedPacket, server *net.UDPConn, address netip.AddrPort) {
	t.Helper()
	request := testPackets(1)
	source := sendAndCheck(t, bind, server, address, request, [3]uint8{})
	if _, err := server.WriteToUDPAddrPort(request[0], source); err != nil {
		t.Fatal(err)
	}
	got := waitPacket(t, packets)
	if !bytes.Equal(got.data, request[0]) {
		t.Fatalf("received %x, want %x", got.data, request[0])
	}
	if got.endpoint != address {
		t.Fatalf("received from %v, want %v", got.endpoint, address)
	}
}

func TestBatchSize(t *testing.T) {
	want := 1
	if (runtime.GOOS == "linux" || runtime.GOOS == "android") && !features.WithLowMemory {
		want = 32
	}
	bind := New(context.Background(), new(errorCounter), newTestDialer(), true, netip.AddrPort{}, [3]uint8{})
	if got := bind.BatchSize(); got != want {
		t.Fatalf("BatchSize = %d, want %d", got, want)
	}
}

func TestBatchSendOrder(t *testing.T) {
	for _, mode := range testModes {
		t.Run(mode.name, func(t *testing.T) {
			server, address := listenLoopback(t)
			bind, _, _ := openTestBind(t, newTestDialer(), mode.isConnect, address, [3]uint8{})
			sendAndCheck(t, bind, server, address, testPackets(64), [3]uint8{})
			// The pooled messages must not remember anything of the last send.
			sendAndCheck(t, bind, server, address, testPackets(5), [3]uint8{})
			sendAndCheck(t, bind, server, address, testPackets(1), [3]uint8{})
		})
	}
}

func TestReceiveOrder(t *testing.T) {
	const packetCount = 20
	for _, mode := range testModes {
		t.Run(mode.name, func(t *testing.T) {
			server, address := listenLoopback(t)
			bind, receive, _ := openTestBind(t, newTestDialer(), mode.isConnect, address, [3]uint8{})
			source := sendAndCheck(t, bind, server, address, testPackets(1), [3]uint8{})
			replies := testPackets(packetCount)
			for _, reply := range replies {
				if _, err := server.WriteToUDPAddrPort(reply, source); err != nil {
					t.Fatal(err)
				}
			}
			// Everything is queued in the socket before the first receive.
			packets, _ := pumpReceive(bind, receive)
			lastCall := 0
			for i, reply := range replies {
				got := waitPacket(t, packets)
				if want := withReserved(reply, [3]uint8{}); !bytes.Equal(got.data, want) {
					t.Fatalf("packet %d: got %d bytes with header %x, want %d bytes with header %x", i, len(got.data), got.data[:min(len(got.data), 8)], len(want), want[:8])
				}
				if got.endpoint != address {
					t.Fatalf("packet %d came from %v, want %v", i, got.endpoint, address)
				}
				lastCall = got.call
			}
			if bind.BatchSize() > 1 && runtime.GOOS == "linux" && lastCall+1 >= packetCount {
				t.Fatalf("%d queued packets took %d receive calls, want batches", packetCount, lastCall+1)
			}
		})
	}
}

// fakeBatch accepts at most limit messages per call and records them.
type fakeBatch struct {
	limit     int
	err       error
	calls     int
	oversized bool
	sent      [][]byte
	addresses []netip.AddrPort
}

func (f *fakeBatch) ReadBatch([]ipv4.Message, int) (int, error) {
	return 0, net.ErrClosed
}

func (f *fakeBatch) WriteBatch(messages []ipv4.Message, _ int) (int, error) {
	f.calls++
	if f.err != nil {
		return 0, f.err
	}
	if len(messages) > maxBatchSize {
		f.oversized = true
	}
	count := min(len(messages), f.limit)
	for i := range messages[:count] {
		f.sent = append(f.sent, bytes.Clone(messages[i].Buffers[0]))
		var address netip.AddrPort
		if messages[i].Addr != nil {
			address = messages[i].Addr.(*net.UDPAddr).AddrPort()
		}
		f.addresses = append(f.addresses, address)
	}
	return count, nil
}

// idlePacketConn stands in for the socket next to a fakeBatch.
type idlePacketConn struct {
	net.PacketConn
}

func (idlePacketConn) Close() error {
	return nil
}

func TestPartialBatchSendIsCompleted(t *testing.T) {
	destinations := map[string]netip.AddrPort{
		"ipv4":   netip.MustParseAddrPort("127.0.0.1:2480"),
		"ipv6":   netip.MustParseAddrPort("[2001:db8::1]:2480"),
		"mapped": netip.MustParseAddrPort("[::ffff:127.0.0.1]:2480"),
	}
	for _, mode := range testModes {
		for name, destination := range destinations {
			t.Run(mode.name+"/"+name, func(t *testing.T) {
				batch := &fakeBatch{limit: 7}
				udpConn := &wireConn{PacketConn: idlePacketConn{}, batch: batch, connected: mode.isConnect}
				packets := testPackets(64)
				if err := udpConn.send(packets, destination); err != nil {
					t.Fatal(err)
				}
				if batch.oversized {
					t.Fatalf("a call got more than %d messages", maxBatchSize)
				}
				// Two groups of 32, each sent as 7+7+7+7+4.
				if batch.calls != 10 {
					t.Fatalf("WriteBatch was called %d times, want 10", batch.calls)
				}
				if len(batch.sent) != len(packets) {
					t.Fatalf("%d packets were sent, want %d", len(batch.sent), len(packets))
				}
				var wantAddress netip.AddrPort // a connected socket must not get an address
				if !mode.isConnect {
					wantAddress = destination
				}
				for i, packet := range packets {
					if !bytes.Equal(batch.sent[i], packet) {
						t.Fatalf("packet %d is out of order or changed: header %x, want %x", i, batch.sent[i][:8], packet[:8])
					}
					if batch.addresses[i] != wantAddress {
						t.Fatalf("packet %d was sent to %v, want %v", i, batch.addresses[i], wantAddress)
					}
				}
			})
		}
	}
}

func TestBatchSendWithoutProgressFails(t *testing.T) {
	udpConn := &wireConn{PacketConn: idlePacketConn{}, batch: &fakeBatch{}, connected: true}
	err := udpConn.send(testPackets(2), netip.AddrPort{})
	if !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("send returned %v, want io.ErrNoProgress", err)
	}
}

func TestSendRejectsForeignEndpoint(t *testing.T) {
	_, address := listenLoopback(t)
	bind, _, _ := openTestBind(t, newTestDialer(), true, address, [3]uint8{})
	err := bind.Send(testPackets(1), &conn.StdNetEndpoint{AddrPort: address})
	if !errors.Is(err, conn.ErrWrongEndpointType) {
		t.Fatalf("Send returned %v, want conn.ErrWrongEndpointType", err)
	}
}

func TestReservedPerEndpoint(t *testing.T) {
	base := [3]uint8{1, 2, 3}
	special := [3]uint8{4, 5, 6}
	first, firstAddress := listenLoopback(t)
	second, secondAddress := listenLoopback(t)
	bind, receive, _ := openTestBind(t, newTestDialer(), false, netip.AddrPort{}, base)
	bind.SetReservedForEndpoint(firstAddress, special)

	source := sendAndCheck(t, bind, first, firstAddress, testPackets(2), special)
	sendAndCheck(t, bind, second, secondAddress, testPackets(2), base)

	// Dual-stack sockets report IPv4 peers in the IPv4-mapped form.
	mapped := netip.AddrPortFrom(netip.AddrFrom16(firstAddress.Addr().As16()), firstAddress.Port())
	sendAndCheck(t, bind, first, mapped, testPackets(2), special)

	packets, _ := pumpReceive(bind, receive)
	for _, server := range []struct {
		conn     *net.UDPConn
		address  netip.AddrPort
		reserved [3]uint8
	}{
		{first, firstAddress, special},
		{second, secondAddress, base},
	} {
		reply := withReserved(testPackets(1)[0], server.reserved)
		if _, err := server.conn.WriteToUDPAddrPort(reply, source); err != nil {
			t.Fatal(err)
		}
		got := waitPacket(t, packets)
		if want := withReserved(reply, [3]uint8{}); !bytes.Equal(got.data, want) {
			t.Fatalf("received header %x, want %x", got.data[:8], want[:8])
		}
		if got.endpoint != server.address {
			t.Fatalf("received from %v, want %v", got.endpoint, server.address)
		}
	}

	bind.ResetReservedForEndpoint()
	sendAndCheck(t, bind, first, firstAddress, testPackets(2), base)
}

func TestSetParseReservedDisabled(t *testing.T) {
	untouched := [3]uint8{7, 8, 9} // what testPackets puts there
	for _, mode := range testModes {
		t.Run(mode.name, func(t *testing.T) {
			server, address := listenLoopback(t)
			bind, receive, _ := openTestBind(t, newTestDialer(), mode.isConnect, address, [3]uint8{1, 2, 3})
			bind.SetReservedForEndpoint(address, [3]uint8{4, 5, 6})
			bind.SetParseReserved(false)
			source := sendAndCheck(t, bind, server, address, testPackets(3), untouched)

			reply := testPackets(1)[0]
			if _, err := server.WriteToUDPAddrPort(reply, source); err != nil {
				t.Fatal(err)
			}
			packets, _ := pumpReceive(bind, receive)
			if got := waitPacket(t, packets); !bytes.Equal(got.data, reply) {
				t.Fatalf("received header %x, want %x", got.data[:8], reply[:8])
			}
		})
	}
}

func TestReservedConcurrentUpdate(t *testing.T) {
	const rounds = 500
	base := [3]uint8{1, 1, 1}
	special := [3]uint8{2, 2, 2}
	destination := netip.MustParseAddrPort("127.0.0.1:2480")
	bind, _, _ := openTestBind(t, newTestDialer(), false, netip.AddrPort{}, base)
	batch := &fakeBatch{limit: maxBatchSize}
	bind.conn = &wireConn{PacketConn: idlePacketConn{}, batch: batch}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range rounds {
			bind.SetReservedForEndpoint(destination, special)
			bind.SetReservedForEndpoint(netip.AddrPortFrom(destination.Addr(), 1), base)
			bind.ResetReservedForEndpoint()
		}
	}()
	packets := testPackets(2)
	for range rounds {
		if err := bind.Send(packets, wireguard.Endpoint(destination)); err != nil {
			t.Errorf("send: %v", err)
			break
		}
	}
	wg.Wait()
	for i := 0; i+1 < len(batch.sent); i += 2 {
		reserved := [3]uint8(batch.sent[i][1:4])
		if reserved != base && reserved != special {
			t.Fatalf("packet %d carries reserved %v", i, reserved)
		}
		if other := [3]uint8(batch.sent[i+1][1:4]); other != reserved {
			t.Fatalf("one send used both %v and %v", reserved, other)
		}
	}
}

func TestSetConnectAddrMovesTraffic(t *testing.T) {
	first, firstAddress := listenLoopback(t)
	second, secondAddress := listenLoopback(t)
	dialer := newTestDialer()
	bind, receive, _ := openTestBind(t, dialer, true, firstAddress, [3]uint8{})
	packets, _ := pumpReceive(bind, receive)

	roundTrip(t, bind, packets, first, firstAddress)
	dialer.waitOpened(t)

	bind.SetConnectAddr(secondAddress)
	roundTrip(t, bind, packets, second, secondAddress)
	dialer.waitOpened(t)

	// Setting the same address again keeps the socket.
	bind.SetConnectAddr(secondAddress)
	roundTrip(t, bind, packets, second, secondAddress)
	if extra := len(dialer.opened); extra != 0 {
		t.Fatalf("%d more sockets were opened, want none", extra)
	}
}

func TestReceiveReconnectsAfterError(t *testing.T) {
	for _, mode := range testModes {
		t.Run(mode.name, func(t *testing.T) {
			server, address := listenLoopback(t)
			dialer := newTestDialer()
			bind, receive, failures := openTestBind(t, dialer, mode.isConnect, address, [3]uint8{})
			packets, done := pumpReceive(bind, receive)
			roundTrip(t, bind, packets, server, address)

			_ = dialer.waitOpened(t).Close()
			dialer.waitOpened(t)
			roundTrip(t, bind, packets, server, address)
			if failures.count.Load() == 0 {
				t.Fatal("the read error was not reported")
			}
			select {
			case err := <-done:
				t.Fatalf("a recoverable error ended the receive loop: %v", err)
			default:
			}
		})
	}
}

func TestSendReconnectsAfterError(t *testing.T) {
	for _, mode := range testModes {
		for _, count := range []int{1, 3} {
			t.Run(mode.name, func(t *testing.T) {
				server, address := listenLoopback(t)
				dialer := newTestDialer()
				bind, _, _ := openTestBind(t, dialer, mode.isConnect, address, [3]uint8{})
				sendAndCheck(t, bind, server, address, testPackets(count), [3]uint8{})

				_ = dialer.waitOpened(t).Close()
				if err := bind.Send(testPackets(count), wireguard.Endpoint(address)); err == nil {
					t.Fatal("sending on a broken socket succeeded")
				}
				sendAndCheck(t, bind, server, address, testPackets(count), [3]uint8{})
				dialer.waitOpened(t)
			})
		}
	}
}

func TestBatchSendErrorClosesSocket(t *testing.T) {
	server, address := listenLoopback(t)
	bind, _, _ := openTestBind(t, newTestDialer(), true, address, [3]uint8{})
	failure := errors.New("send failed")
	broken := &wireConn{PacketConn: idlePacketConn{}, batch: &fakeBatch{err: failure}, connected: true}
	bind.conn = broken
	if err := bind.Send(testPackets(2), wireguard.Endpoint(address)); !errors.Is(err, failure) {
		t.Fatalf("Send returned %v, want %v", err, failure)
	}
	if !broken.closed.Load() {
		t.Fatal("the failed socket was not closed")
	}
	sendAndCheck(t, bind, server, address, testPackets(2), [3]uint8{})
}

// addressRecorder remembers which address the last write was given.
type addressRecorder struct {
	*net.UDPConn
	last net.Addr
}

func (c *addressRecorder) WriteTo(b []byte, addr net.Addr) (int, error) {
	c.last = addr
	return c.UDPConn.WriteTo(b, addr)
}

func TestSendErrorKeepsItsAddress(t *testing.T) {
	_, firstAddress := listenLoopback(t)
	second, secondAddress := listenLoopback(t)
	bind, _, _ := openTestBind(t, newTestDialer(), false, netip.AddrPort{}, [3]uint8{})
	// A non-nil batch selects the pooled address on every platform. Single
	// packets are still written to the socket itself.
	useSocket := func() *addressRecorder {
		udpConn, _ := listenLoopback(t)
		recorder := &addressRecorder{UDPConn: udpConn}
		bind.conn = &wireConn{PacketConn: recorder, batch: &fakeBatch{}}
		return recorder
	}

	broken := useSocket()
	_ = broken.Close()
	err := bind.Send(testPackets(1), wireguard.Endpoint(firstAddress))
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Send returned %v, want net.ErrClosed", err)
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("Send returned a %T, want a *net.OpError", err)
	}
	if broken.last == nil {
		t.Fatal("the packet was not written to the socket")
	}
	if opErr.Addr == broken.last {
		t.Fatal("the error holds the address that goes back to the pool")
	}
	if got := opErr.Addr.String(); got != firstAddress.String() {
		t.Fatalf("the error names %s, want %s", got, firstAddress)
	}

	message := err.Error()
	useSocket()
	sendAndCheck(t, bind, second, secondAddress, testPackets(1), [3]uint8{})
	if got := err.Error(); got != message {
		t.Fatalf("a later send changed the error from %q to %q", message, got)
	}
}

func TestCloseUnblocksReceive(t *testing.T) {
	for _, mode := range testModes {
		t.Run(mode.name, func(t *testing.T) {
			server, address := listenLoopback(t)
			dialer := newTestDialer()
			bind, receive, _ := openTestBind(t, dialer, mode.isConnect, address, [3]uint8{})
			_, done := pumpReceive(bind, receive)
			dialer.waitOpened(t)
			if err := bind.Close(); err != nil {
				t.Fatal(err)
			}
			waitClosed(t, done)
			if err := bind.Send(testPackets(1), wireguard.Endpoint(address)); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Send returned %v after Close, want net.ErrClosed", err)
			}

			// Devices reuse the bind when they come up again.
			fns, _, err := bind.Open(0)
			if err != nil {
				t.Fatal(err)
			}
			packets, _ := pumpReceive(bind, fns[0])
			roundTrip(t, bind, packets, server, address)
		})
	}
}

// stuckDialer never connects on its own.
type stuckDialer struct {
	started chan struct{}
	once    sync.Once
}

func (d *stuckDialer) DialContext(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	d.once.Do(func() { close(d.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (d *stuckDialer) ListenPacket(ctx context.Context, _ M.Socksaddr) (net.PacketConn, error) {
	d.once.Do(func() { close(d.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCloseCancelsPendingDial(t *testing.T) {
	for _, mode := range testModes {
		t.Run(mode.name, func(t *testing.T) {
			dialer := &stuckDialer{started: make(chan struct{})}
			bind, receive, _ := openTestBind(t, dialer, mode.isConnect, netip.MustParseAddrPort("127.0.0.1:2480"), [3]uint8{})
			_, done := pumpReceive(bind, receive)
			select {
			case <-dialer.started:
			case <-time.After(testTimeout):
				t.Fatal("the bind did not dial")
			}
			closed := make(chan struct{})
			go func() {
				_ = bind.Close()
				close(closed)
			}()
			select {
			case <-closed:
			case <-time.After(testTimeout):
				t.Fatal("Close waited for the dial")
			}
			waitClosed(t, done)
		})
	}
}

// maskedConn stands for the connection of a dialer-proxy: datagrams change on
// their way to the socket, and Upstream still leads to that socket.
type maskedConn struct {
	*net.UDPConn
	writes atomic.Int32
}

func mask(data []byte) []byte {
	masked := make([]byte, len(data))
	for i, b := range data {
		masked[i] = ^b
	}
	return masked
}

func (c *maskedConn) Read(b []byte) (int, error) {
	n, err := c.UDPConn.Read(b)
	copy(b, mask(b[:n]))
	return n, err
}

func (c *maskedConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := c.UDPConn.ReadFrom(b)
	copy(b, mask(b[:n]))
	return n, addr, err
}

func (c *maskedConn) Write(b []byte) (int, error) {
	c.writes.Add(1)
	return c.UDPConn.Write(mask(b))
}

func (c *maskedConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	c.writes.Add(1)
	return c.UDPConn.WriteTo(mask(b), addr)
}

func (c *maskedConn) Upstream() any {
	return c.UDPConn
}

func TestWrappedConnIsNotBypassed(t *testing.T) {
	const packetCount = 40
	for _, mode := range testModes {
		t.Run(mode.name, func(t *testing.T) {
			server, address := listenLoopback(t)
			var wrapped *maskedConn
			dialer := newTestDialer()
			dialer.wrap = func(udpConn *net.UDPConn) *maskedConn {
				wrapped = &maskedConn{UDPConn: udpConn}
				return wrapped
			}
			bind, receive, _ := openTestBind(t, dialer, mode.isConnect, address, [3]uint8{})
			packets := testPackets(packetCount)
			if err := bind.Send(packets, wireguard.Endpoint(address)); err != nil {
				t.Fatal(err)
			}
			if got := wrapped.writes.Load(); got != packetCount {
				t.Fatalf("%d packets passed the wrapper, want %d", got, packetCount)
			}
			var source netip.AddrPort
			buffer := make([]byte, 2048)
			for i, packet := range packets {
				n, from, err := server.ReadFromUDPAddrPort(buffer)
				if err != nil {
					t.Fatalf("read packet %d: %v", i, err)
				}
				if want := mask(withReserved(packet, [3]uint8{})); !bytes.Equal(buffer[:n], want) {
					t.Fatalf("packet %d has header %x, want %x", i, buffer[:min(n, 8)], want[:8])
				}
				source = from
			}

			received, _ := pumpReceive(bind, receive)
			for i, packet := range packets[:3] {
				if _, err := server.WriteToUDPAddrPort(mask(packet), source); err != nil {
					t.Fatal(err)
				}
				got := waitPacket(t, received)
				if want := withReserved(packet, [3]uint8{}); !bytes.Equal(got.data, want) {
					t.Fatalf("reply %d has header %x, want %x", i, got.data[:min(len(got.data), 8)], want[:8])
				}
				if got.endpoint != address {
					t.Fatalf("reply %d came from %v, want %v", i, got.endpoint, address)
				}
			}
		})
	}
}
