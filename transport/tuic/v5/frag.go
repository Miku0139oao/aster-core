package v5

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/lru"

	"github.com/metacubex/quic-go"
)

// MaxFragSize is a safe udp relay packet size
// because tuicv5 support udp fragment so we unneeded to do a magic modify for quic-go to increase MaxDatagramFrameSize
// it may not work fine in some platform
// "1200" from quic-go's MaxDatagramSize
// "-3" from quic-go's DatagramFrame.MaxDataLen
var MaxFragSize = 1200 - PacketOverHead - 3

const (
	// maxFragBags bounds the number of fragment reassembly entries kept by one
	// deFragger.
	maxFragBags = 1024
	// maxFragBytes bounds the total fragment payload bytes retained by one
	// deFragger across all bags.
	maxFragBytes = 4 << 20
	// maxFragPacketBytes is the largest UDP payload a TUIC packet can carry;
	// the wire SIZE field is a uint16.
	maxFragPacketBytes = 0xffff
	// maxFragReassemblyAge bounds how long fragments of one packet may take to
	// arrive. Fragments of one datagram are sent back to back, so a fragment
	// arriving later cannot belong to the same packet.
	maxFragReassemblyAge = 2 * time.Second
	// maxFragReorderWindow bounds how long after the previous fragment a
	// fragment 0 may arrive and still be treated as out-of-order for the same
	// packet. A fragment 0 arriving after other fragments is ambiguous: it is
	// either a reordered first fragment or the start of a new packet that
	// reused the 16-bit packet id after the old packet lost its first fragment.
	// Same-packet fragments are sent back to back, so only accept the reordered
	// interpretation while the earlier fragments are still this fresh; mixing
	// stale fragments into a new packet would corrupt its payload and address.
	maxFragReorderWindow = 250 * time.Millisecond
)

func fragWriteNative(quicConn *quic.Conn, packet Packet, buf *bytes.Buffer, fragSize int) (err error) {
	if fragSize <= 0 {
		return fmt.Errorf("invalid TUIC fragment size %d", fragSize)
	}
	fullPayload := packet.DATA
	fragCount := (len(fullPayload) + fragSize - 1) / fragSize // round up
	if fragCount > int(^uint8(0)) {
		return fmt.Errorf("TUIC packet requires %d fragments, maximum is %d", fragCount, ^uint8(0))
	}
	off := 0
	fragID := uint8(0)
	packet.FRAG_TOTAL = uint8(fragCount)
	for off < len(fullPayload) {
		payloadSize := len(fullPayload) - off
		if payloadSize > fragSize {
			payloadSize = fragSize
		}
		frag := packet
		frag.FRAG_ID = fragID
		frag.SIZE = uint16(payloadSize)
		frag.DATA = fullPayload[off : off+payloadSize]
		off += payloadSize
		fragID++
		buf.Reset()
		err = frag.WriteTo(buf)
		if err != nil {
			return
		}
		data := buf.Bytes()
		err = quicConn.SendDatagram(data)
		if err != nil {
			return
		}
		packet.ADDR.TYPE = AtypNone // avoid "fragment 2/2: address in non-first fragment"
	}
	return
}

type deFragger struct {
	lru   *lru.LruCache[uint32, *packetBag]
	once  sync.Once
	mu    sync.Mutex
	bytes int64
}

type packetBag struct {
	mutex     sync.Mutex
	frags     []*Packet
	total     uint8
	count     uint8
	bytes     atomic.Int64
	updated   time.Time
	completed bool
}

func newPacketBag() *packetBag {
	return new(packetBag)
}

func (b *packetBag) takeBytes() int64 {
	return b.bytes.Swap(0)
}

func (d *deFragger) init() {
	d.lru = lru.New(
		lru.WithSize[uint32, *packetBag](maxFragBags),
		lru.WithAge[uint32, *packetBag](10),
		lru.WithEvict[uint32, *packetBag](func(_ uint32, bag *packetBag) {
			d.releaseBytes(bag.takeBytes())
		}),
	)
}

func (d *deFragger) chargeBytes(n int) bool {
	if n <= 0 {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bytes+int64(n) > maxFragBytes {
		return false
	}
	d.bytes += int64(n)
	return true
}

func (d *deFragger) releaseBytes(n int64) {
	if n <= 0 {
		return
	}
	d.mu.Lock()
	d.bytes -= n
	if d.bytes < 0 {
		d.bytes = 0
	}
	d.mu.Unlock()
}

func (d *deFragger) resetCache() {
	// Reset the accounting before clearing the cache; concurrent feed calls can
	// at worst over-count afterwards, never under-count.
	d.mu.Lock()
	d.bytes = 0
	d.mu.Unlock()
	d.lru.Clear()
}

// resetBag discards the partial state held by bag and starts it as a new packet
// with the given fragment count.
func (d *deFragger) resetBag(bag *packetBag, now time.Time, total uint8) {
	d.releaseBytes(bag.takeBytes())
	bag.frags = nil
	bag.total = total
	bag.count = 0
	bag.updated = now
	bag.completed = false
}

func (d *deFragger) Feed(m *Packet) *Packet {
	return d.FeedKey(uint32(m.PKT_ID), m)
}

// FeedKey reassembles a fragment. key identifies the packet, so callers sharing
// one deFragger between associations can fold the association id into it.
func (d *deFragger) FeedKey(key uint32, m *Packet) *Packet {
	if m.FRAG_TOTAL <= 1 {
		return m
	}
	if m.FRAG_ID >= m.FRAG_TOTAL {
		// wtf is this?
		return nil
	}
	d.once.Do(d.init) // lazy init
	bag, _ := d.lru.GetOrStore(key, newPacketBag)
	bag.mutex.Lock()
	defer bag.mutex.Unlock()

	now := time.Now()
	if bag.completed {
		// Ignore late duplicates of an assembled packet, but let a new fragment
		// 0 restart the bag: the packet id is only 16 bits and is reused while
		// the completed marker is still cached.
		if m.FRAG_ID != 0 && now.Sub(bag.updated) <= maxFragReassemblyAge {
			return nil
		}
		bag.completed = false
	}
	if bag.total != m.FRAG_TOTAL {
		// A new packet started: its fragment count differs from the partial bag.
		d.resetBag(bag, now, m.FRAG_TOTAL)
	}
	if int(m.FRAG_ID) < len(bag.frags) && bag.frags[m.FRAG_ID] != nil {
		if m.FRAG_ID != 0 {
			// Duplicate of a fragment already stored for the in-progress packet;
			// ignore it without refreshing the bag's age.
			return nil
		}
		// A new packet started: fragment 0 replaces the stored first fragment of
		// the previous packet (reused packet id).
		d.resetBag(bag, now, m.FRAG_TOTAL)
	}
	if now.Sub(bag.updated) > maxFragReassemblyAge {
		// The partial packet went stale; discard it and start over.
		d.resetBag(bag, now, m.FRAG_TOTAL)
	}
	if m.FRAG_ID == 0 && bag.count > 0 && now.Sub(bag.updated) > maxFragReorderWindow {
		// Fragment 0 arrived too long after the other fragments to be a
		// reordered first fragment of the same packet; treat it as the start of
		// a new packet so stale fragments cannot complete it.
		d.resetBag(bag, now, m.FRAG_TOTAL)
	}
	if bag.bytes.Load()+int64(len(m.DATA)) > maxFragPacketBytes {
		// The reassembled payload would exceed the maximum UDP datagram size.
		return nil
	}
	if !d.chargeBytes(len(m.DATA)) {
		// Fragment storage budget exhausted: flush all pending bags rather than
		// grow without bound.
		d.resetCache()
		return nil
	}
	bag.bytes.Add(int64(len(m.DATA)))
	if int(m.FRAG_ID) >= len(bag.frags) {
		// Grow the fragment table only up to the highest fragment actually
		// received; FRAG_TOTAL comes from the untrusted header.
		frags := make([]*Packet, int(m.FRAG_ID)+1)
		copy(frags, bag.frags)
		bag.frags = frags
	}
	bag.frags[m.FRAG_ID] = m
	bag.count++
	bag.updated = now
	if bag.count != m.FRAG_TOTAL {
		return nil
	}

	// all fragments received, assemble
	var data []byte
	for _, frag := range bag.frags {
		data = append(data, frag.DATA...)
	}
	p := *bag.frags[0] // recover from first fragment
	p.SIZE = uint16(len(data))
	p.DATA = data
	p.FRAG_ID = 0
	p.FRAG_TOTAL = 1
	d.releaseBytes(bag.takeBytes())
	bag.frags = nil
	bag.total = 0
	bag.count = 0
	bag.completed = true
	return &p
}
