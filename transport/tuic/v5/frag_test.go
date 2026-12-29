package v5

import (
	"bytes"
	"net/netip"
	"testing"
	"time"
)

func fragPacket(assocID, pktID uint16, total, id uint8, addr Address, data []byte) *Packet {
	p := NewPacket(assocID, pktID, total, id, uint16(len(data)), addr, data)
	return &p
}

func TestDeFraggerReassemblesFragments(t *testing.T) {
	d := &deFragger{}
	addr := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	if p := d.Feed(fragPacket(1, 7, 3, 0, addr, []byte("abc"))); p != nil {
		t.Fatalf("unexpected packet after first fragment: %+v", p)
	}
	if p := d.Feed(fragPacket(1, 7, 3, 1, Address{TYPE: AtypNone}, []byte("def"))); p != nil {
		t.Fatalf("unexpected packet after second fragment: %+v", p)
	}
	p := d.Feed(fragPacket(1, 7, 3, 2, Address{TYPE: AtypNone}, []byte("ghi")))
	if p == nil {
		t.Fatal("expected assembled packet")
	}
	if string(p.DATA) != "abcdefghi" || p.SIZE != 9 || p.FRAG_ID != 0 || p.FRAG_TOTAL != 1 {
		t.Fatalf("unexpected reassembled packet: DATA=%q SIZE=%d FRAG_ID=%d FRAG_TOTAL=%d", p.DATA, p.SIZE, p.FRAG_ID, p.FRAG_TOTAL)
	}
	if p.ADDR.PORT != addr.PORT || !bytes.Equal(p.ADDR.ADDR, addr.ADDR) {
		t.Fatalf("unexpected address: %+v", p.ADDR)
	}
}

func TestDeFraggerResetsPartialBagOnNewFirstFragment(t *testing.T) {
	d := &deFragger{}
	addrA := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	addrB := NewAddressAddrPort(netip.MustParseAddrPort("198.51.100.2:53"))

	// Packet A loses its second fragment.
	if p := d.Feed(fragPacket(1, 9, 2, 0, addrA, []byte("AAAA"))); p != nil {
		t.Fatalf("unexpected packet after fragment 0: %+v", p)
	}
	// Packet B reuses the same PKT_ID and FRAG_TOTAL; its fragment 0 must reset
	// the stale partial state instead of mixing with packet A's data.
	if p := d.Feed(fragPacket(1, 9, 2, 0, addrB, []byte("BBBB"))); p != nil {
		t.Fatalf("unexpected packet after new fragment 0: %+v", p)
	}
	p := d.Feed(fragPacket(1, 9, 2, 1, Address{TYPE: AtypNone}, []byte("bbbb")))
	if p == nil {
		t.Fatal("expected packet B to complete")
	}
	if string(p.DATA) != "BBBBbbbb" {
		t.Fatalf("assembled DATA = %q, want %q", p.DATA, "BBBBbbbb")
	}
	if p.ADDR.PORT != addrB.PORT || !bytes.Equal(p.ADDR.ADDR, addrB.ADDR) {
		t.Fatalf("assembled address = %+v, want packet B's %+v", p.ADDR, addrB)
	}
}

func TestDeFraggerResetsPartialBagMissingFirstFragment(t *testing.T) {
	d := &deFragger{}
	addrA := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	addrB := NewAddressAddrPort(netip.MustParseAddrPort("198.51.100.2:53"))

	// Packet A loses its first fragment; only fragment 1 arrives.
	if p := d.Feed(fragPacket(1, 9, 2, 1, addrA, []byte("AAAA"))); p != nil {
		t.Fatalf("unexpected packet after fragment 1: %+v", p)
	}
	// Age the partial bag past the reorder window so a following fragment 0 is
	// a new packet, not a reordered first fragment.
	bag, ok := d.lru.Get(9)
	if !ok {
		t.Fatal("expected bag to be cached")
	}
	bag.mutex.Lock()
	bag.updated = time.Now().Add(-maxFragReorderWindow - time.Second)
	bag.mutex.Unlock()

	// Packet B reuses the same PKT_ID and FRAG_TOTAL. Its fragment 0 must start
	// a fresh bag instead of completing packet A with A's stale fragment 1.
	if p := d.Feed(fragPacket(1, 9, 2, 0, addrB, []byte("BBBB"))); p != nil {
		t.Fatalf("stale fragment 1 completed a new packet: %+v", p)
	}
	p := d.Feed(fragPacket(1, 9, 2, 1, Address{TYPE: AtypNone}, []byte("bbbb")))
	if p == nil {
		t.Fatal("expected packet B to complete")
	}
	if string(p.DATA) != "BBBBbbbb" {
		t.Fatalf("assembled DATA = %q, want %q", p.DATA, "BBBBbbbb")
	}
	if p.ADDR.PORT != addrB.PORT || !bytes.Equal(p.ADDR.ADDR, addrB.ADDR) {
		t.Fatalf("assembled address = %+v, want packet B's %+v", p.ADDR, addrB)
	}
}

func TestDeFraggerIgnoresStaleDuplicateWithoutRefreshingBag(t *testing.T) {
	d := &deFragger{}
	addrB := NewAddressAddrPort(netip.MustParseAddrPort("198.51.100.2:53"))

	// Packet A loses its first fragment; only fragment 1 arrives.
	if p := d.Feed(fragPacket(1, 14, 2, 1, Address{TYPE: AtypNone}, []byte("aaaa"))); p != nil {
		t.Fatalf("unexpected packet after fragment 1: %+v", p)
	}
	bag, ok := d.lru.Get(14)
	if !ok {
		t.Fatal("expected bag to be cached")
	}
	bag.mutex.Lock()
	bag.updated = time.Now().Add(-maxFragReassemblyAge - time.Second)
	bag.mutex.Unlock()

	// A late duplicate must not refresh the stale bag's age.
	if p := d.Feed(fragPacket(1, 14, 2, 1, Address{TYPE: AtypNone}, []byte("aaaa"))); p != nil {
		t.Fatalf("unexpected packet after duplicate fragment 1: %+v", p)
	}
	bag.mutex.Lock()
	stale := time.Since(bag.updated) > maxFragReassemblyAge
	bag.mutex.Unlock()
	if !stale {
		t.Fatal("late duplicate refreshed the stale partial bag")
	}
	// New packet reusing the PKT_ID: fragment 0 starts fresh and must not mix.
	if p := d.Feed(fragPacket(1, 14, 2, 0, addrB, []byte("BBBB"))); p != nil {
		t.Fatalf("stale duplicate refreshed the bag; mixed packet: %+v", p)
	}
	p := d.Feed(fragPacket(1, 14, 2, 1, Address{TYPE: AtypNone}, []byte("bbbb")))
	if p == nil || string(p.DATA) != "BBBBbbbb" {
		t.Fatalf("new packet assembled %+v, want %q", p, "BBBBbbbb")
	}
}

func TestDeFraggerIgnoresLateDuplicatesAfterCompletion(t *testing.T) {
	d := &deFragger{}
	addr := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	if p := d.Feed(fragPacket(1, 3, 2, 0, addr, []byte("aa"))); p != nil {
		t.Fatalf("unexpected packet: %+v", p)
	}
	if p := d.Feed(fragPacket(1, 3, 2, 1, Address{TYPE: AtypNone}, []byte("bb"))); p == nil || string(p.DATA) != "aabb" {
		t.Fatalf("unexpected assembled packet: %+v", p)
	}
	// A late duplicate must not reseed a fresh partial bag.
	if p := d.Feed(fragPacket(1, 3, 2, 1, Address{TYPE: AtypNone}, []byte("bb"))); p != nil {
		t.Fatalf("late duplicate produced packet: %+v", p)
	}
	bag, ok := d.lru.Get(3)
	if !ok || !bag.completed {
		t.Fatalf("expected completed marker to stay cached, ok=%v", ok)
	}
	// A new datagram reusing the 16-bit PKT_ID starts with fragment 0 and must
	// replace the completed marker rather than being dropped.
	if p := d.Feed(fragPacket(1, 3, 2, 0, addr, []byte("cc"))); p != nil {
		t.Fatalf("unexpected packet after new fragment 0: %+v", p)
	}
	bag, ok = d.lru.Get(3)
	if !ok || bag.completed {
		t.Fatalf("expected completed marker to be cleared, ok=%v", ok)
	}
	p := d.Feed(fragPacket(1, 3, 2, 1, Address{TYPE: AtypNone}, []byte("dd")))
	if p == nil || string(p.DATA) != "ccdd" {
		t.Fatalf("new packet assembled %+v, want %q", p, "ccdd")
	}
}

func TestDeFraggerHandlesOutOfOrderFragments(t *testing.T) {
	d := &deFragger{}
	addr := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	// Fragment 2 arrives first, then 0, then 1: the late fragment 0 fills an
	// empty slot and must not reset the already-received fragments.
	if p := d.Feed(fragPacket(1, 21, 3, 2, Address{TYPE: AtypNone}, []byte("cc"))); p != nil {
		t.Fatalf("unexpected packet after fragment 2: %+v", p)
	}
	if p := d.Feed(fragPacket(1, 21, 3, 0, addr, []byte("aa"))); p != nil {
		t.Fatalf("unexpected packet after out-of-order fragment 0: %+v", p)
	}
	p := d.Feed(fragPacket(1, 21, 3, 1, Address{TYPE: AtypNone}, []byte("bb")))
	if p == nil {
		t.Fatal("expected out-of-order packet to complete")
	}
	if string(p.DATA) != "aabbcc" {
		t.Fatalf("assembled DATA = %q, want %q", p.DATA, "aabbcc")
	}
	if p.ADDR.PORT != addr.PORT || !bytes.Equal(p.ADDR.ADDR, addr.ADDR) {
		t.Fatalf("assembled address = %+v, want %+v", p.ADDR, addr)
	}
}

func TestDeFraggerAllocatesFragmentsLazily(t *testing.T) {
	d := &deFragger{}
	addr := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	// FRAG_TOTAL=255 from the header must not allocate 255 slots up front.
	if p := d.Feed(fragPacket(1, 11, 255, 0, addr, nil)); p != nil {
		t.Fatalf("unexpected packet: %+v", p)
	}
	bag, ok := d.lru.Get(11)
	if !ok {
		t.Fatal("expected bag to be cached")
	}
	if cap(bag.frags) != 1 {
		t.Fatalf("cap(bag.frags) = %d, want 1", cap(bag.frags))
	}
}

func TestDeFraggerRejectsOversizedReassembly(t *testing.T) {
	d := &deFragger{}
	addr := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	data := make([]byte, 40000)
	if p := d.Feed(fragPacket(1, 12, 2, 0, addr, data)); p != nil {
		t.Fatalf("unexpected packet: %+v", p)
	}
	if p := d.Feed(fragPacket(1, 12, 2, 1, Address{TYPE: AtypNone}, data)); p != nil {
		t.Fatal("expected reassembly above the maximum UDP payload size to be rejected")
	}
}

func TestDeFraggerBoundsRetainedFragmentBytes(t *testing.T) {
	d := &deFragger{}
	addr := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	data := make([]byte, 60000)
	for i := uint16(0); i < 200; i++ {
		_ = d.Feed(fragPacket(1, i+1, 2, 0, addr, data))
	}
	d.mu.Lock()
	retained := d.bytes
	d.mu.Unlock()
	if retained > maxFragBytes {
		t.Fatalf("retained fragment bytes = %d, want <= %d", retained, maxFragBytes)
	}
}

func TestDeFraggerDropsStalePartialAfterReassemblyWindow(t *testing.T) {
	d := &deFragger{}
	addr := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	if p := d.Feed(fragPacket(1, 13, 2, 0, addr, []byte("aa"))); p != nil {
		t.Fatalf("unexpected packet: %+v", p)
	}
	bag, ok := d.lru.Get(13)
	if !ok {
		t.Fatal("expected bag to be cached")
	}
	bag.mutex.Lock()
	bag.updated = time.Now().Add(-maxFragReassemblyAge - time.Second)
	bag.mutex.Unlock()
	if p := d.Feed(fragPacket(1, 13, 2, 1, Address{TYPE: AtypNone}, []byte("bb"))); p != nil {
		t.Fatal("stale partial bag was completed by a late fragment")
	}
}

func TestDeFraggerKeySeparatesAssociations(t *testing.T) {
	d := &deFragger{}
	addrA := NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53"))
	addrB := NewAddressAddrPort(netip.MustParseAddrPort("198.51.100.2:53"))
	keyA := uint32(1)<<16 | 5
	keyB := uint32(2)<<16 | 5
	if p := d.FeedKey(keyA, fragPacket(1, 5, 2, 0, addrA, []byte("aa"))); p != nil {
		t.Fatalf("unexpected packet: %+v", p)
	}
	if p := d.FeedKey(keyB, fragPacket(2, 5, 2, 0, addrB, []byte("bb"))); p != nil {
		t.Fatalf("unexpected packet: %+v", p)
	}
	p := d.FeedKey(keyA, fragPacket(1, 5, 2, 1, Address{TYPE: AtypNone}, []byte("cc")))
	if p == nil || string(p.DATA) != "aacc" {
		t.Fatalf("association A assembled %+v, want %q", p, "aacc")
	}
	p = d.FeedKey(keyB, fragPacket(2, 5, 2, 1, Address{TYPE: AtypNone}, []byte("dd")))
	if p == nil || string(p.DATA) != "bbdd" {
		t.Fatalf("association B assembled %+v, want %q", p, "bbdd")
	}
}
