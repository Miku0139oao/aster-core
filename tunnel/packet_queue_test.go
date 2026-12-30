package tunnel

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
)

// queueTestTimeout only bounds a broken run; no test waits for it to pass.
const queueTestTimeout = 30 * time.Second

var queueTestLocalAddr = net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.1:12345"))

// sequencePacket carries its sequence number as payload and counts how often it
// was released.
type sequencePacket struct {
	payload [4]byte
	drops   atomic.Int32
}

func newSequencePacket(sequence int) *sequencePacket {
	packet := &sequencePacket{}
	binary.BigEndian.PutUint32(packet.payload[:], uint32(sequence))
	return packet
}

func (p *sequencePacket) Data() []byte                                { return p.payload[:] }
func (p *sequencePacket) WriteBack(b []byte, _ net.Addr) (int, error) { return len(b), nil }
func (p *sequencePacket) Drop()                                       { p.drops.Add(1) }
func (p *sequencePacket) LocalAddr() net.Addr                         { return queueTestLocalAddr }

// queueTestConn runs hooks in the Process goroutine.
type queueTestConn struct {
	stubUDPPacketConn
	onWrite   func(payload []byte)
	onResolve func(metadata *C.Metadata)
	deadline  time.Time
}

func (c *queueTestConn) WriteTo(payload []byte, _ net.Addr) (int, error) {
	if c.onWrite != nil {
		c.onWrite(payload)
	}
	return len(payload), nil
}

func (c *queueTestConn) SetReadDeadline(deadline time.Time) error {
	c.deadline = deadline
	return nil
}

func (c *queueTestConn) ResolveUDP(_ context.Context, metadata *C.Metadata) error {
	if c.onResolve != nil {
		c.onResolve(metadata)
	}
	return nil
}

func queueTestMetadata() *C.Metadata {
	return &C.Metadata{NetWork: C.UDP, Type: C.TUN, DstIP: netip.MustParseAddr("198.51.100.1"), DstPort: 443}
}

// newMappedSender returns a sender that can write to metadata without resolving
// it first.
func newMappedSender(metadata *C.Metadata) *packetSender {
	sender := newPacketSender().(*packetSender)
	sender.AddMapping(metadata, metadata)
	return sender
}

func startSenderProcess(sender *packetSender, conn C.PacketConn) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		sender.Process(conn, nil)
	}()
	return done
}

func waitQueueTestSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(queueTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func assertReleasedOnce(t *testing.T, packets []*sequencePacket) {
	t.Helper()
	for i, packet := range packets {
		if got := packet.drops.Load(); got != 1 {
			t.Fatalf("packet %d was released %d times, want once", i, got)
		}
	}
}

func TestPacketQueueCapacity(t *testing.T) {
	for _, limit := range []int{senderCapacityLowMemory, senderCapacity} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			restoreUDPDropCounter(t, &udpFlowQueueDrops)
			metadata := queueTestMetadata()
			sender := newPacketSender().(*packetSender)
			t.Cleanup(sender.Close)
			// Cover the limits of both builds.
			sender.ch = make(chan C.PacketAdapter, limit)

			all := make([]*sequencePacket, limit+3)
			for i := range all {
				all[i] = newSequencePacket(i)
			}
			send := func(i int) { sender.Send(C.NewPacketAdapter(all[i], metadata)) }

			for i := 0; i < limit; i++ {
				send(i)
				if got := all[i].drops.Load(); got != 0 {
					t.Fatalf("packet %d of %d was dropped", i+1, limit)
				}
			}
			if got := len(sender.ch); got != limit {
				t.Fatalf("queued packets = %d, want %d", got, limit)
			}
			if got := sender.droppedFull.Load(); got != 0 {
				t.Fatalf("%d drops counted while the queue had room", got)
			}
			send(limit)
			if got := all[limit].drops.Load(); got != 1 {
				t.Fatalf("packet above the limit was released %d times, want once", got)
			}
			if got := sender.droppedFull.Load(); got != 1 {
				t.Fatalf("drops above the limit = %d, want 1", got)
			}

			for i := 0; i < limit; i++ {
				select {
				case packet := <-sender.ch:
					if got := binary.BigEndian.Uint32(packet.Data()); got != uint32(i) {
						t.Fatalf("packet %d was queued in place of %d", got, i)
					}
					packet.Drop()
				default:
					t.Fatalf("queue empty at packet %d", i)
				}
			}

			// The queue stays usable after a burst, and Close releases the rest.
			send(limit + 1)
			if got := len(sender.ch); got != 1 {
				t.Fatalf("queued packets after draining = %d, want 1", got)
			}
			sender.Close()
			send(limit + 2)
			sender.Close()
			if got := len(sender.ch); got != 0 {
				t.Fatalf("%d packets left in a closed queue", got)
			}
			if got := sender.droppedFull.Load(); got != 1 {
				t.Fatalf("drops after Close = %d, want 1", got)
			}
			assertReleasedOnce(t, all)
		})
	}
}

func TestPacketQueueSteadyStateDoesNotAllocate(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)
	packet := C.NewPacketAdapter(newSequencePacket(0), queueTestMetadata())
	received := 0
	allocs := testing.AllocsPerRun(1000, func() {
		sender.Send(packet)
		if <-sender.ch == packet {
			received++
		}
	})
	if allocs != 0 {
		t.Fatalf("queueing allocates %v times per packet", allocs)
	}
	if received != 1001 { // AllocsPerRun adds one warm-up call
		t.Fatalf("received %d packets, want 1001", received)
	}
}

func TestPacketQueueBurstKeepsOrder(t *testing.T) {
	const packets = 10000
	burst := packetSenderCapacity()
	metadata := queueTestMetadata()
	sender := newMappedSender(metadata)
	t.Cleanup(sender.Close)

	written := make(chan uint32, packets)
	conn := &queueTestConn{onWrite: func(payload []byte) { written <- binary.BigEndian.Uint32(payload) }}
	all := make([]*sequencePacket, packets)
	for i := range all {
		all[i] = newSequencePacket(i)
	}

	timeout := time.After(queueTestTimeout)
	var done <-chan struct{}
	for start := 0; start < packets; start += burst {
		end := min(start+burst, packets)
		for _, packet := range all[start:end] {
			sender.Send(C.NewPacketAdapter(packet, metadata))
		}
		if dropped := sender.droppedFull.Load(); dropped != 0 {
			t.Fatalf("a burst of %d packets lost %d", end-start, dropped)
		}
		if done == nil {
			// The first burst arrives while the flow is still being dialed, so
			// the queue alone has to hold it.
			if got := len(sender.ch); got != burst {
				t.Fatalf("queued packets before Process = %d, want %d", got, burst)
			}
			done = startSenderProcess(sender, conn)
		}
		for want := start; want < end; want++ {
			select {
			case got := <-written:
				if got != uint32(want) {
					t.Fatalf("packet %d was written in place of %d", got, want)
				}
			case <-timeout:
				t.Fatalf("timed out waiting for packet %d", want)
			}
		}
	}

	sender.Close()
	waitQueueTestSignal(t, done, "Process to return")
	assertReleasedOnce(t, all)
}

func TestPacketQueueReleasesOnce(t *testing.T) {
	const (
		rounds      = 200
		producers   = 4
		perProducer = 64
	)
	for round := 0; round < rounds; round++ {
		// The queue accepts at least senderCapacityLowMemory packets in every
		// build, so Process always gets to this many writes.
		closeAfter := round % senderCapacityLowMemory
		metadata := queueTestMetadata()
		sender := newMappedSender(metadata)
		reached := make(chan struct{})
		if closeAfter == 0 {
			close(reached)
		}
		writes := 0
		conn := &queueTestConn{onWrite: func([]byte) {
			writes++
			if writes == closeAfter {
				close(reached)
			}
		}}
		done := startSenderProcess(sender, conn)

		all := make([]*sequencePacket, producers*perProducer)
		for i := range all {
			all[i] = newSequencePacket(i)
		}
		var wg sync.WaitGroup
		for producer := 0; producer < producers; producer++ {
			part := all[producer*perProducer : (producer+1)*perProducer]
			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, packet := range part {
					sender.Send(C.NewPacketAdapter(packet, metadata))
				}
			}()
		}
		waitQueueTestSignal(t, reached, "packets to be written")
		// The dial path and the reply path may both close the sender.
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sender.Close()
			}()
		}
		wg.Wait()
		waitQueueTestSignal(t, done, "Process to return")

		if got := len(sender.ch); got != 0 {
			t.Fatalf("round %d: %d packets left in a closed queue", round, got)
		}
		assertReleasedOnce(t, all)
	}
}

func TestPacketSenderCloseReleasesQueuedPackets(t *testing.T) {
	const packets = senderCapacityLowMemory // fits the queue of every build
	metadata := queueTestMetadata()
	sender := newMappedSender(metadata)
	t.Cleanup(sender.Close)

	entered := make(chan struct{})
	release := make(chan struct{})
	writes := 0
	conn := &queueTestConn{onWrite: func([]byte) {
		writes++
		if writes == 1 {
			close(entered)
			<-release
		}
	}}
	all := make([]*sequencePacket, packets)
	for i := range all {
		all[i] = newSequencePacket(i)
		sender.Send(C.NewPacketAdapter(all[i], metadata))
	}
	done := startSenderProcess(sender, conn)
	waitQueueTestSignal(t, entered, "the first write")
	queued := len(sender.ch)
	sender.Close()
	close(release)
	waitQueueTestSignal(t, done, "Process to return")

	if queued != packets-1 {
		t.Fatalf("%d packets were queued during the first write, want %d", queued, packets-1)
	}
	if writes != 1 {
		t.Fatalf("%d packets were written, want none after Close", writes)
	}
	assertReleasedOnce(t, all)
}

func TestPacketSenderReadsClockOncePerPacket(t *testing.T) {
	const blocked = 3 * time.Second

	t.Run("mapped destination", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			metadata := queueTestMetadata()
			sender := newMappedSender(metadata)
			defer sender.Close()
			// The fake clock starts long before the package epoch.
			sender.nextDeadlineRefresh.Store(math.MinInt64)
			conn := &queueTestConn{onWrite: func([]byte) { time.Sleep(blocked) }}

			time.Sleep(time.Second)
			started := time.Now()
			sender.processPacket(conn, C.NewPacketAdapter(newSequencePacket(0), metadata))
			if !sender.singleLastUsed.Equal(started) {
				t.Fatalf("mapping last used at %s, want %s", sender.singleLastUsed, started)
			}
			if want := started.Add(udpTimeout + udpDeadlineRefreshInterval); !conn.deadline.Equal(want) {
				t.Fatalf("read deadline = %s, want %s", conn.deadline, want)
			}
		})
	})

	t.Run("slow lookup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sender := newPacketSender().(*packetSender)
			defer sender.Close()
			sender.nextDeadlineRefresh.Store(math.MinInt64)
			conn := &queueTestConn{onResolve: func(metadata *C.Metadata) {
				time.Sleep(blocked)
				metadata.DstIP = netip.MustParseAddr("198.51.100.1")
			}}

			started := time.Now()
			metadata := &C.Metadata{NetWork: C.UDP, Type: C.TUN, Host: "lookup.example", DstPort: 443}
			sender.processPacket(conn, C.NewPacketAdapter(newSequencePacket(0), metadata))
			resolved := started.Add(blocked)
			if !sender.singleLastUsed.Equal(resolved) {
				t.Fatalf("mapping last used at %s, want %s", sender.singleLastUsed, resolved)
			}
			if want := resolved.Add(udpTimeout + udpDeadlineRefreshInterval); !conn.deadline.Equal(want) {
				t.Fatalf("read deadline = %s, want %s", conn.deadline, want)
			}
		})
	})
}
