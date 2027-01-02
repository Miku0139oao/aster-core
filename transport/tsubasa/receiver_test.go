//go:build !no_tsubasa

package tsubasa

import (
	"math/rand"
	"testing"
	"time"
)

func memberPacket(pn, id uint64, data string) []byte {
	p := appendFrameInts(nil, pn, pn-1)
	p = appendStreamFrame(p, streamFrame{kind: frameMember, id: id, offset: pn - 1})
	return appendStreamFrame(p, streamFrame{kind: frameData, id: 1, data: []byte(data)})
}

// packetAt 构造属于起始于 first 的条带、下标为 index 的成员包。
func packetAt(pn, first uint64, index int, data string) []byte {
	p := appendFrameInts(nil, pn, pn-1)
	p = appendStreamFrame(p, streamFrame{kind: frameMember, id: uint64(index), offset: pn - first})
	return appendStreamFrame(p, streamFrame{kind: frameData, id: 1, data: []byte(data)})
}

func repairFrame(seed uint32, span uint64, packets ...[]byte) streamFrame {
	var sources [][]byte
	for _, p := range packets {
		mid := (len(p) + 1) / 2
		sources = append(sources, p[:mid], p[mid:])
	}
	return streamFrame{
		kind: frameRepair, id: 1, offset: span, value: uint64(len(packets)),
		seed: seed, data: streamFEC.encodeRepair(sources, seed),
	}
}

func TestReceiverRecovery(t *testing.T) {
	var r receiver
	var got string
	base := time.Unix(1700000000, 0)
	send := func(at time.Time, raw []byte) {
		t.Helper()
		pn, back, frames, own, err := parseStreamPacket(raw)
		if err != nil {
			t.Fatal(err)
		}
		if len(frames) > 0 && frames[0].kind == frameGone {
			frames = frames[1:]
		}
		r.accept(0, pn, back, frames, own, at, func(f streamFrame) {
			if f.kind != frameData && f.kind != framePing {
				t.Fatalf("unexpected frame %d", f.kind)
			}
			if f.kind == frameData {
				got += string(f.data)
			}
		})
	}
	packets := [][]byte{packetAt(1, 1, 0, "A"), packetAt(3, 1, 1, "lost"), packetAt(5, 1, 2, "B")}
	send(base, appendStreamFrame([]byte{6, 5}, repairFrame(0, 4, packets...)))
	send(base.Add(time.Millisecond), append([]byte{0, 1, frameGone}, packets[0]...))
	send(base.Add(2*time.Millisecond), packets[2])
	if a := r.report(base.Add(2*time.Millisecond), 0); a.next != 2 || len(a.stripes) != 1 || a.stripes[0] != (stripeSummary{first: 1, received: 2, parity: 1}) {
		t.Fatalf("unexpected partial report %+v", a)
	}
	last := appendStreamFrame([]byte{7, 6}, repairFrame(1, 4, packets...))
	send(base.Add(3*time.Millisecond), last)
	send(base.Add(4*time.Millisecond), last)
	send(base.Add(4*time.Millisecond), packets[1])
	send(base.Add(5*time.Millisecond), []byte{4, 3, framePing})
	send(base.Add(6*time.Millisecond), []byte{2, 1, framePing})
	if got != "ABlost" || r.buffered != 0 || r.held != 0 {
		t.Fatalf("delivered %q, retained %d bytes (%d member)", got, r.buffered, r.held)
	}
	a := r.report(base.Add(6*time.Millisecond), 0)
	if a.largest != 7 || a.next != 8 || a.settled != 7 || len(a.stripes) != 0 {
		t.Fatalf("unexpected report after recovery %+v", a)
	}
	// 乱序迟到测得的等待期（6ms）过后，settled 才追上最大包号。
	if a := r.report(base.Add(20*time.Millisecond), 0); a.settled != 8 || a.largest != 7 || a.next != 8 {
		t.Fatalf("settled did not pass reorder wait: %+v", a)
	}
	send(base.Add(21*time.Millisecond), []byte{9, 1, framePing})
	send(base.Add(22*time.Millisecond), packets[0])
	if a := r.report(base.Add(30*time.Millisecond), 0); len(a.stripes) != 0 || a.next != 8 || got != "ABlost" || a.largest != 9 {
		t.Fatalf("unexpected report after retirement %+v, data %q", a, got)
	}
}

func TestReceiverReportWindow(t *testing.T) {
	var r receiver
	deliver := func(streamFrame) {}
	now := time.Unix(1700000000, 0)
	if a := r.report(now, 0); a.next != 1 || a.largest != 0 || a.settled != 1 {
		t.Fatalf("unexpected initial report %+v", a)
	}
	for pn := uint64(66); pn > 0; pn -= 2 {
		own := []byte{byte(pn), byte(pn - 1), frameMember, 0, 0}
		r.accept(0, pn, pn-1, []streamFrame{{kind: frameMember}}, own, now, deliver)
	}
	a := r.report(now, 0)
	if len(a.stripes) != 32 || !a.more || a.next != 1 || a.largest != 66 || a.settled != 67 {
		t.Fatalf("unexpected truncated report %+v", a)
	}
	for i, s := range a.stripes {
		if s.first != uint64(2*i+2) {
			t.Fatalf("stripe %d out of order: %+v", i, s)
		}
	}
	r.accept(0, 67, 2, nil, nil, now, deliver)
	if a := r.report(now, 0); a.next != 65 || a.more || len(a.stripes) != 1 || a.stripes[0].first != 66 || r.buffered != 5 || r.held != 5 {
		t.Fatalf("unexpected report after advancing floor %+v buffered %d held %d", a, r.buffered, r.held)
	}
	// 超过水位追踪范围的封包直接放弃：不进状态也不确认，连接照常继续。
	dropped := uint64(65 + receiveSpan)
	r.accept(0, dropped, receiveSpan, nil, nil, now, func(streamFrame) {
		t.Fatal("delivered out-of-span packet")
	})
	if r.got(dropped) || r.largest != 67 {
		t.Fatalf("accepted out-of-span packet: largest %d", r.largest)
	}
	last := dropped - 1
	r.accept(0, last, receiveSpan-1, nil, nil, now, deliver)
	if !r.got(last) || r.largest != last {
		t.Fatalf("dropped in-span packet: largest %d", r.largest)
	}
}

func TestReceiverIgnoresMalformedFrames(t *testing.T) {
	var r receiver
	base := time.Unix(1700000000, 0)
	delivered := 0
	deliver := func(f streamFrame) {
		delivered++
		if f.kind != framePing {
			t.Fatalf("unexpected frame %+v", f)
		}
	}
	bad := []streamFrame{
		{kind: frameRepair, id: 0, offset: 4, value: 3, data: make([]byte, 8)},
		{kind: frameRepair, id: 1, offset: receiveStripeSpan, value: 2, data: make([]byte, 8)},
		{kind: frameRepair, id: 1, offset: 4, value: 0, data: make([]byte, 8)},
		{kind: frameRepair, id: 1, offset: 4, value: receiveStripePackets + 1, data: make([]byte, 8)},
		{kind: frameRepair, id: 1, offset: 0, value: 2, data: make([]byte, 8)},
		{kind: frameRepair, id: 1, offset: 4, value: 3, data: []byte{1}},
		{kind: frameRepair, id: 1, offset: 4, value: 3, data: make([]byte, 0xffff+3)},
		// first 在载体包号之上：忽略，否则条带会排到 largest 之前，之后每份报告都被拒。
		{kind: frameRepair, id: 2, offset: 0, value: 1, data: make([]byte, 8)},
	}
	frames := append(append([]streamFrame{}, bad...), streamFrame{kind: framePing})
	r.accept(0, 1, 0, frames, nil, base, deliver)
	if delivered != 1 || len(r.stripes) != 0 || r.buffered != 0 {
		t.Fatalf("malformed repairs not ignored: delivered %d stripes %d buffered %d", delivered, len(r.stripes), r.buffered)
	}
	// 成员帧下标或偏移越界时按非成员包处理：数据帧照常交付，不建条带。
	r.accept(0, 2, 1, []streamFrame{{kind: frameMember, id: receiveStripePackets, offset: 0}}, []byte{2, 1, 9}, base, func(f streamFrame) {
		if f.kind == frameMember {
			t.Fatal("member frame delivered")
		}
	})
	if len(r.stripes) != 0 {
		t.Fatalf("malformed member frame created stripe: %+v", r.stripes)
	}
}

func TestReceiverIgnoresConflictingRepairs(t *testing.T) {
	var r receiver
	base := time.Unix(1700000000, 0)
	var got string
	deliver := func(f streamFrame) {
		if f.kind == frameData {
			got += string(f.data)
		}
	}
	packets := [][]byte{packetAt(1, 1, 0, "A"), packetAt(2, 1, 1, "B")}
	first := repairFrame(7, 1, packets...)
	r.accept(0, 10, 9, []streamFrame{first}, nil, base, deliver)
	if len(r.stripes) != 1 || r.stripes[0].parity != 1 || r.buffered != len(first.data) {
		t.Fatalf("first repair not kept: %+v", r.stripes)
	}
	width := len(first.data)
	bad := []streamFrame{
		{kind: frameRepair, id: 1, offset: 1, value: 3, seed: 8, data: make([]byte, width)},
		{kind: frameRepair, id: 1, offset: 2, value: 2, seed: 9, data: make([]byte, width)},
		{kind: frameRepair, id: 1, offset: 1, value: 2, seed: 10, data: make([]byte, width+1)},
		{kind: frameRepair, id: 1, offset: 1, value: 2, seed: 7, data: make([]byte, width)},
	}
	for i, f := range bad {
		pn := uint64(11 + i)
		r.accept(0, pn, pn-1, []streamFrame{f}, nil, base, deliver)
	}
	if len(r.stripes) != 1 || r.stripes[0].parity != 1 || r.buffered != width || got != "" {
		t.Fatalf("conflicting repairs changed stripe: %+v buffered %d got %q", r.stripes[0], r.buffered, got)
	}
	for i, seed := range []uint32{8, 9, 10} {
		pn := uint64(20 + i)
		r.accept(0, pn, pn-1, []streamFrame{repairFrame(seed, 1, packets...)}, nil, base, deliver)
	}
	if got != "AB" || r.buffered != 0 || len(r.stripes) != 0 {
		t.Fatalf("stripe not recovered and retired: got %q buffered %d stripes %+v", got, r.buffered, r.stripes)
	}
}

func TestReceiverDropsBeyondCapacity(t *testing.T) {
	var r receiver
	base := time.Unix(1700000000, 0)
	delivered := 0
	deliver := func(streamFrame) { delivered++ }
	send := func(raw []byte) {
		t.Helper()
		pn, back, frames, own, err := parseStreamPacket(raw)
		if err != nil {
			t.Fatal(err)
		}
		r.accept(0, pn, back, frames, own, base, deliver)
	}
	send(memberPacket(1, 0, "A"))
	send(memberPacket(2, 1, "B"))
	// 只有成员字节受上限约束：修复字节再多也不挡成员包。
	r.buffered = receiveBytes + 1
	send(memberPacket(3, 2, "C"))
	if delivered != 3 || !r.got(3) || r.largest != 3 {
		t.Fatalf("repair bytes blocked member admission: delivered %d largest %d buffered %d", delivered, r.largest, r.buffered)
	}
	// 成员字节超过上限时丢弃新成员，不确认。
	r.held = receiveBytes + 1
	send(memberPacket(4, 3, "D"))
	if delivered != 3 || r.got(4) || r.largest != 3 {
		t.Fatalf("accepted member beyond receive cap: delivered %d largest %d held %d", delivered, r.largest, r.held)
	}
}

func TestReceiverMemberCapCountsOnlyMembers(t *testing.T) {
	var r receiver
	base := time.Unix(1700000000, 0)
	deliver := func(streamFrame) {}
	packets := [][]byte{packetAt(1, 1, 0, "A"), packetAt(2, 1, 1, "B")}
	pn, back, frames, own, err := parseStreamPacket(packets[0])
	if err != nil {
		t.Fatal(err)
	}
	r.accept(0, pn, back, frames, own, base, deliver)
	held := r.held
	if held == 0 || held != r.buffered {
		t.Fatalf("member bytes not counted: held %d buffered %d", r.held, r.buffered)
	}
	first := repairFrame(5, 1, packets...)
	r.accept(0, 3, 2, []streamFrame{first}, nil, base, deliver)
	if r.held != held || r.buffered != held+len(first.data) {
		t.Fatalf("repair bytes counted as held: held %d (want %d) buffered %d (want %d)", r.held, held, r.buffered, held+len(first.data))
	}
	r.accept(0, 4, 3, []streamFrame{repairFrame(6, 1, packets...)}, nil, base, deliver)
	if r.held != 0 || r.buffered != 0 {
		t.Fatalf("stripe bytes not released: held %d buffered %d", r.held, r.buffered)
	}
}

// bulkSymbol 是最長的修復符號，用較少的封包就能達到預算。
var bulkSymbol = make([]byte, 0xffff+2)

// bulkRepair 屬於 256 個成員的條帶，少量符號不會觸發重建。
func bulkRepair(first uint64, seed uint32, data []byte) streamFrame {
	return streamFrame{
		kind: frameRepair, id: first, offset: receiveStripePackets - 1,
		value: receiveStripePackets, seed: seed, data: data,
	}
}

// fillRepairBudget 用起點 10 以後的條帶把預算剛好用完，載體包號從 10000 起。
func fillRepairBudget(t *testing.T, r *receiver, now time.Time) {
	t.Helper()
	for i := uint64(0); r.repairHeld < repairBudget; i++ {
		data := bulkSymbol[:min(len(bulkSymbol), repairBudget-r.repairHeld)]
		pn := 10000 + i
		r.accept(0, pn, pn-1, []streamFrame{bulkRepair(10+i, 0, data)}, nil, now, func(streamFrame) {})
		if !r.got(pn) {
			t.Fatalf("repair %d refused within budget: held %d", i, r.repairHeld)
		}
	}
	checkRepairAccounting(t, r)
}

// checkRepairAccounting 由條帶內容重算計數，並確認預算與 oldest 正確。
func checkRepairAccounting(t *testing.T, r *receiver) {
	t.Helper()
	var oldest *receiveStripe
	total, exempt := 0, 0
	for _, s := range r.stripes {
		n := 0
		for _, data := range s.repairs {
			n += len(data)
		}
		if oldest == nil && !s.whole {
			oldest, exempt = s, n
		}
		total += n
	}
	if r.repairHeld != total {
		t.Fatalf("repair bytes counted as %d, stripes hold %d", r.repairHeld, total)
	}
	if r.oldest != oldest {
		t.Fatalf("oldest incomplete stripe not tracked: %d stripes, tracked %v, expected %v", len(r.stripes), r.oldest != nil, oldest != nil)
	}
	if total-exempt > repairBudget {
		t.Fatalf("stripes past the oldest hold %d repair bytes, budget %d", total-exempt, repairBudget)
	}
}

func TestReceiverRepairBudget(t *testing.T) {
	var r receiver
	now := time.Unix(1700000000, 0)
	deliver := func(streamFrame) {}
	want := repairBudget / len(bulkSymbol)
	send := func(i int) uint64 {
		pn := uint64(10000 + i)
		r.accept(0, pn, pn-1, []streamFrame{bulkRepair(uint64(2+i), 0, bulkSymbol)}, nil, now, deliver)
		return pn
	}
	for i := 0; i < 2*want; i++ {
		pn := send(i)
		if r.got(pn) != (i < want) {
			t.Fatalf("repair %d: acknowledged %v with %d bytes held", i, r.got(pn), r.repairHeld)
		}
		if r.repairHeld > repairBudget {
			t.Fatalf("repair %d: %d bytes held, budget %d", i, r.repairHeld, repairBudget)
		}
	}
	checkRepairAccounting(t, &r)
	if len(r.stripes) != want || r.largest != uint64(10000+want-1) {
		t.Fatalf("refused repairs changed state: %d stripes, largest %d", len(r.stripes), r.largest)
	}
	// floor 越過第一個條帶後空出額度，重送同一個封包就會收下。
	r.accept(0, 20000, 20000-3, []streamFrame{{kind: framePing}}, nil, now, deliver)
	checkRepairAccounting(t, &r)
	if pn := send(want); !r.got(pn) || r.repairHeld != want*len(bulkSymbol) {
		t.Fatalf("resent repair refused after release: held %d", r.repairHeld)
	}
	checkRepairAccounting(t, &r)
	// 裁剪全部條帶後歸零。
	r.accept(0, 20001, 5001, []streamFrame{{kind: framePing}}, nil, now, deliver)
	checkRepairAccounting(t, &r)
	if r.repairHeld != 0 || r.buffered != 0 || len(r.stripes) != 0 {
		t.Fatalf("bytes left after pruning: repair %d buffered %d stripes %d", r.repairHeld, r.buffered, len(r.stripes))
	}
}

func TestReceiverRepairBudgetWithOlderStripes(t *testing.T) {
	// 每個新條帶都比先前的更舊，因此一律放行；失去豁免的條帶不可繼續累積。
	var r receiver
	now := time.Unix(1700000000, 0)
	pn := uint64(10000)
	for i := uint64(0); i < 700; i++ {
		for seed := uint32(0); seed < 2; seed++ {
			r.accept(0, pn, pn-1, []streamFrame{bulkRepair(3000-i, seed, bulkSymbol)}, nil, now, func(streamFrame) {})
			if !r.got(pn) {
				t.Fatalf("repair for the oldest stripe %d refused", 3000-i)
			}
			pn++
		}
		if s := r.stripes[0]; s.first != 3000-i || s.parity != 2 {
			t.Fatalf("oldest stripe did not keep its repairs: %+v", s.stripeSummary)
		}
		checkRepairAccounting(t, &r)
	}
}

func TestReceiverOldestStripeCompletesOverBudget(t *testing.T) {
	var r receiver
	now := time.Unix(1700000000, 0)
	var got string
	deliver := func(f streamFrame) {
		if f.kind == frameData {
			got += string(f.data)
		}
	}
	fillRepairBudget(t, &r, now)
	r.held = receiveBytes + 1
	packets := [][]byte{packetAt(1, 1, 0, "A"), packetAt(2, 1, 1, "B")}
	for _, raw := range packets {
		pn, back, frames, own, err := parseStreamPacket(raw)
		if err != nil {
			t.Fatal(err)
		}
		r.accept(0, pn, back, frames, own, now, deliver)
		if r.got(pn) {
			t.Fatalf("member %d accepted beyond receive cap", pn)
		}
	}
	r.accept(0, 20000, 19999, []streamFrame{bulkRepair(5000, 0, bulkSymbol)}, nil, now, deliver)
	if r.got(20000) {
		t.Fatal("repair for a newer stripe accepted beyond budget")
	}
	for i, seed := range []uint32{7, 8, 9, 10} {
		pn := uint64(20001 + i)
		r.accept(0, pn, pn-1, []streamFrame{repairFrame(seed, 1, packets...)}, nil, now, deliver)
		if !r.got(pn) {
			t.Fatalf("repair %d for the oldest stripe refused", i)
		}
		checkRepairAccounting(t, &r)
	}
	if got != "AB" || r.next != 3 || r.repairHeld != repairBudget {
		t.Fatalf("oldest stripe not recovered: got %q next %d held %d", got, r.next, r.repairHeld)
	}
}

func TestReceiverRepairBudgetPerPacket(t *testing.T) {
	var r receiver
	now := time.Unix(1700000000, 0)
	delivered := 0
	deliver := func(streamFrame) { delivered++ }
	fillRepairBudget(t, &r, now)

	// 同一封包的資料也不交付，等重送時一起處理。
	r.accept(0, 20000, 19999, []streamFrame{bulkRepair(5000, 0, bulkSymbol), {kind: framePing}}, nil, now, deliver)
	if r.got(20000) || delivered != 0 {
		t.Fatalf("refused packet acknowledged or delivered: %d frames", delivered)
	}
	// 成員封包夾帶的修復幀同樣受限。
	member := []streamFrame{{kind: frameMember}, bulkRepair(5000, 0, bulkSymbol)}
	r.accept(0, 20001, 20000, member, []byte{1}, now, deliver)
	if r.got(20001) || r.held != 0 {
		t.Fatalf("member carried a repair past the budget: held %d", r.held)
	}
	// 重複的符號不佔額度，照常確認。
	r.accept(0, 20002, 20001, []streamFrame{bulkRepair(11, 0, bulkSymbol)}, nil, now, deliver)
	if !r.got(20002) || r.repairHeld != repairBudget {
		t.Fatalf("duplicate repair refused or counted: held %d", r.repairHeld)
	}
	// 因最舊條帶放行的封包，不能順便替其他條帶超額保留。
	r.accept(0, 20003, 20002, []streamFrame{bulkRepair(5000, 0, bulkSymbol), bulkRepair(10, 1, bulkSymbol)}, nil, now, deliver)
	if !r.got(20003) || r.repairHeld != repairBudget+len(bulkSymbol) {
		t.Fatalf("oldest stripe repair not kept alone: held %d", r.repairHeld)
	}
	if _, found := r.locateStripe(5000); found {
		t.Fatal("stripe created for a repair past the budget")
	}
	checkRepairAccounting(t, &r)

	refused := []streamFrame{bulkRepair(5000, 0, bulkSymbol)}
	if n := testing.AllocsPerRun(100, func() {
		if r.repairsFit(20004, refused) {
			t.Error("repair past the budget fits")
		}
	}); n != 0 {
		t.Fatalf("budget check allocates %v times", n)
	}
}

func TestReceiverRepairAccountingRandom(t *testing.T) {
	const seed = 1
	rng := rand.New(rand.NewSource(seed))
	var r receiver
	now := time.Unix(1700000000, 0)
	deliver := func(streamFrame) {}
	floor := uint64(1)
	completed := false
	for i := uint64(0); i < 3000; i++ {
		first := floor + 8*uint64(rng.Intn(900))
		carrier := 100000 + i
		switch n := rng.Intn(100); {
		case n < 5:
			floor += 8
			r.accept(0, carrier, carrier-floor, []streamFrame{{kind: framePing}}, nil, now, deliver)
		case n < 50:
			index := uint64(rng.Intn(2))
			pn := first + index
			r.accept(0, pn, pn-floor, []streamFrame{{kind: frameMember, id: index, offset: index}}, []byte{1, 2, 3}, now, deliver)
		default:
			f := streamFrame{kind: frameRepair, id: first, offset: 1, value: 2, seed: uint32(rng.Intn(12)), data: bulkSymbol}
			r.accept(0, carrier, carrier-floor, []streamFrame{f}, nil, now, deliver)
		}
		checkRepairAccounting(t, &r)
		if r.buffered != r.held+r.repairHeld {
			t.Fatalf("seed %d step %d: buffered %d, held %d, repair %d", seed, i, r.buffered, r.held, r.repairHeld)
		}
		for _, s := range r.stripes {
			completed = completed || s.whole
		}
	}
	if !completed {
		t.Fatalf("seed %d completed no stripe", seed)
	}
	r.accept(0, 110000, 0, []streamFrame{{kind: framePing}}, nil, now, deliver)
	if r.repairHeld != 0 || r.buffered != 0 || r.held != 0 || r.oldest != nil {
		t.Fatalf("seed %d: bytes left after pruning: repair %d buffered %d held %d", seed, r.repairHeld, r.buffered, r.held)
	}
}

func TestReceiverIgnoresOutOfRangeMember(t *testing.T) {
	// 首个修复到达前收到的成员帧只凭 (first, index) 关联条带；包号落在条带
	// 跨度外的成员不算数，否则缺包的条带会被误报完整。
	var r receiver
	base := time.Unix(1700000000, 0)
	var got string
	deliver := func(f streamFrame) {
		if f.kind == frameData {
			got += string(f.data)
		}
	}
	packets := [][]byte{packetAt(1, 1, 0, "A"), packetAt(2, 1, 1, "B")}
	send := func(raw []byte) {
		t.Helper()
		pn, back, frames, own, err := parseStreamPacket(raw)
		if err != nil {
			t.Fatal(err)
		}
		r.accept(0, pn, back, frames, own, base, deliver)
	}
	// 真实 pn=2 丢失；pn=3 的成员帧冒充条带 first=1 的 index 1。
	send(packetAt(3, 1, 1, "X"))
	send(packets[0])
	// 首个修复到来：k=2、跨度 first+span=2，伪成员的 pn=3 在跨度外应被剔除。
	r.accept(0, 10, 9, []streamFrame{repairFrame(7, 1, packets...)}, nil, base, deliver)
	if len(r.stripes) != 1 || r.stripes[0].whole || r.stripes[0].received != 1 || r.held == 0 {
		t.Fatalf("stripe treated as whole with out-of-range member: %+v held %d", r.stripes, r.held)
	}
	// 第二个独立修复符号补足方程后按真实成员重建。
	r.accept(0, 11, 10, []streamFrame{repairFrame(8, 1, packets...)}, nil, base, deliver)
	if got != "XAB" || r.held != 0 || r.buffered != 0 || len(r.stripes) != 0 {
		t.Fatalf("stripe not recovered after dropping bogus member: got %q held %d buffered %d stripes %d", got, r.held, r.buffered, len(r.stripes))
	}
}

func TestReceiverAcceptsRepairBeyondSpan(t *testing.T) {
	var r receiver
	base := time.Unix(1700000000, 0)
	var got string
	deliver := func(f streamFrame) {
		if f.kind == frameData {
			got += string(f.data)
		}
	}
	packets := [][]byte{packetAt(1, 1, 0, "A"), packetAt(2, 1, 1, "B")}
	pn, back, frames, own, err := parseStreamPacket(packets[0])
	if err != nil {
		t.Fatal(err)
	}
	r.accept(0, pn, back, frames, own, base, deliver)
	// 载体 pn 取 receiveSpan+5（已超出水位追踪范围），但修复指向的条带
	// first=1、span=1 仍在范围内；下面验证 next/largest/settled 的预期值。
	beyond := uint64(receiveSpan + 5)
	for i, seed := range []uint32{0, 1} {
		p := beyond + uint64(i)
		r.accept(0, p, p-1, []streamFrame{repairFrame(seed, 1, packets...)}, nil, base, deliver)
	}
	if got != "AB" || r.held != 0 || r.buffered != 0 || r.next != 3 ||
		r.largest != beyond+1 || r.settled != beyond-peakMemory {
		t.Fatalf("repair beyond span not accepted: got %q held %d buffered %d next %d largest %d settled %d",
			got, r.held, r.buffered, r.next, r.largest, r.settled)
	}
	// 范围外又没有任何修复符号的封包仍视为丢失，不留也不确认。
	var q receiver
	q.accept(0, 1, 0, []streamFrame{{kind: framePing}}, nil, base, func(streamFrame) {})
	q.accept(0, receiveSpan+10, receiveSpan+9, []streamFrame{{kind: framePing}}, nil, base, func(streamFrame) {})
	if q.got(receiveSpan+10) || q.largest != 1 {
		t.Fatalf("kept far packet without repair: got %v largest %d", q.got(receiveSpan+10), q.largest)
	}
}

func TestReceiverStripeLimitKeepsOldest(t *testing.T) {
	r := receiver{floor: 1, next: 1}
	for i := 0; i < receiveStripes; i++ {
		r.stripes = append(r.stripes, &receiveStripe{stripeSummary: stripeSummary{first: uint64(2 + i)}})
	}
	// 满员时更新的条带按丢包处理；已有条带与更靠前的条带照收，由后者挤掉最新的。
	if r.stripeAllowed(uint64(2+receiveStripes), uint64(2+receiveStripes)) {
		t.Fatal("accepted stripe beyond limit")
	}
	if !r.stripeAllowed(1, 1) {
		t.Fatal("rejected older stripe")
	}
	if !r.stripeAllowed(uint64(2+receiveStripes-1), uint64(2+receiveStripes-1)) {
		t.Fatal("rejected existing stripe")
	}
	r.setOf(1)
	if n := len(r.stripes); n != receiveStripes || r.stripes[0].first != 1 || r.stripes[n-1].first != receiveStripes {
		t.Fatalf("%d stripes, first %d, last %d", n, r.stripes[0].first, r.stripes[n-1].first)
	}
}

func acceptRaw(t *testing.T, r *receiver, raw []byte, back uint64, deliver func(streamFrame)) {
	t.Helper()
	pn, _, frames, own, err := parseStreamPacket(raw)
	if err != nil {
		t.Fatal(err)
	}
	r.accept(0, pn, back, frames, own, time.Unix(1700000000, 0), deliver)
}

func TestReceiverFullStripeTableRecovers(t *testing.T) {
	// 队首条带全部丢失，之后的条带占满表；重传必须能补上缺口并清空表。
	var r receiver
	delivered := 0
	deliver := func(streamFrame) { delivered++ }
	for i := uint64(0); i < receiveStripes; i++ {
		acceptRaw(t, &r, packetAt(9+i, 9+i, 0, "x"), 8+i, deliver)
	}
	acceptRaw(t, &r, packetAt(9+receiveStripes, 9+receiveStripes, 0, "x"), 8+receiveStripes, deliver)
	if r.got(9 + receiveStripes) {
		t.Fatal("accepted newer stripe beyond limit")
	}
	for pn := uint64(1); pn <= 8; pn++ {
		acceptRaw(t, &r, packetAt(pn, 1, int(pn-1), "h"), pn-1, deliver)
		checkRepairAccounting(t, &r)
		if len(r.stripes) > receiveStripes {
			t.Fatalf("%d stripes", len(r.stripes))
		}
	}
	if r.next != 9+receiveStripes || delivered != receiveStripes+8 {
		t.Fatalf("next %d, delivered %d", r.next, delivered)
	}
	held := 0
	for _, s := range r.stripes {
		held += s.held
	}
	if r.held != held || r.buffered != held {
		t.Fatalf("held %d buffered %d, stripes hold %d", r.held, r.buffered, held)
	}
}

func TestReceiverEvictsStripeOfCurrentPacket(t *testing.T) {
	// 同一封包是最新条带的成员，又带来更旧条带的修复帧：自己的条带会在处理途中被淘汰。
	var r receiver
	deliver := func(streamFrame) {}
	for i := uint64(0); i < receiveStripes; i++ {
		acceptRaw(t, &r, packetAt(9+2*i, 9+2*i, 0, "x"), 8+2*i, deliver)
	}
	last := uint64(9 + 2*(receiveStripes-1))
	member := appendStreamFrame(packetAt(last+1, last, 1, "y"), repairFrame(0, 1, packetAt(1, 1, 0, "a"), packetAt(2, 1, 1, "b")))
	acceptRaw(t, &r, member, last, deliver)
	checkRepairAccounting(t, &r)
	if _, found := r.locateStripe(last); found || len(r.stripes) != receiveStripes || r.stripes[0].first != 1 {
		t.Fatalf("newest stripe kept: %d stripes", len(r.stripes))
	}
	held := 0
	for _, s := range r.stripes {
		held += s.held
	}
	if r.held != held || r.buffered != r.held+r.repairHeld {
		t.Fatalf("held %d buffered %d repair %d, stripes hold %d", r.held, r.buffered, r.repairHeld, held)
	}
}

func TestReceiverUnusableRebuildStaysIncomplete(t *testing.T) {
	// 三个成员只收到 A；重建出的 C 无法解析。B 照常交付，条带不得报成完整。
	a, b, c := packetAt(1, 1, 0, "A"), packetAt(2, 1, 1, "B"), packetAt(3, 1, 2, "C")
	bad := append(append([]byte(nil), c...), 0xff)
	var r receiver
	var got string
	deliver := func(f streamFrame) {
		if f.kind == frameData {
			got += string(f.data)
		}
	}
	acceptRaw(t, &r, a, 0, deliver)
	now := time.Unix(1700000000, 0)
	for seed := uint32(0); seed < 4; seed++ {
		pn := uint64(4 + seed)
		r.accept(0, pn, pn-1, []streamFrame{repairFrame(seed, 2, a, b, bad)}, nil, now, deliver)
	}
	if got != "AB" || r.next != 3 || r.got(3) || len(r.stripes) != 1 || r.stripes[0].whole || r.stripes[0].received != 2 {
		t.Fatalf("got %q next %d stripes %+v", got, r.next, r.report(now, 0).stripes)
	}
	checkRepairAccounting(t, &r)
	// 对端重传 C 后条带完整，所有占用归还。
	acceptRaw(t, &r, c, 2, deliver)
	if got != "ABC" || r.next != 8 || r.buffered != 0 || r.held != 0 || r.oldest != nil {
		t.Fatalf("after retransmission: got %q next %d buffered %d held %d", got, r.next, r.buffered, r.held)
	}
}

func TestReceiverRebuildsPacketWithManyFrames(t *testing.T) {
	a, b := packetAt(1, 1, 0, "A"), packetAt(2, 1, 1, "B")
	for i := uint64(0); i < 100; i++ {
		b = appendStreamFrame(b, streamFrame{kind: frameLimit, id: 2*i + 1, value: streamWindow})
	}
	var r receiver
	limits := 0
	deliver := func(f streamFrame) {
		if f.kind == frameLimit {
			limits++
		}
	}
	acceptRaw(t, &r, a, 0, deliver)
	for seed := uint32(0); seed < 2; seed++ {
		pn := uint64(3 + seed)
		r.accept(0, pn, pn-1, []streamFrame{repairFrame(seed, 1, a, b)}, nil, time.Unix(1700000000, 0), deliver)
	}
	if limits != 100 || r.next != 5 {
		t.Fatalf("delivered %d limits, next %d", limits, r.next)
	}
}

func TestReceiverInvalidRebuiltPackets(t *testing.T) {
	base := time.Unix(1700000000, 0)
	cases := []struct {
		name string
		raw  []byte
		got  string
		seen int
		next uint64
	}{
		// 包号超出条带范围：丢弃，不标记到达。
		{"outside span", memberPacket(2, 0, "outside"), "", 1, 1},
		// 带报告前缀（含 fGone）：不作为重建包接受，报告帧不被处理。
		{"report prefix", append([]byte{0, 1, frameGone}, memberPacket(1, 0, "report")...), "", 1, 1},
		// 嵌套的修复帧被忽略，其余帧照常交付。
		{"nested repair", appendStreamFrame(memberPacket(1, 0, "nested"), streamFrame{kind: frameRepair}), "nested", 0, 3},
		// 成员帧下标与条带不符：恢复的包仍按到达处理并交付数据。
		{"wrong index", memberPacket(1, 1, "wrong index"), "wrong index", 0, 3},
	}
	for _, tc := range cases {
		var r receiver
		var got string
		frames := []streamFrame{repairFrame(0, 0, tc.raw), repairFrame(1, 0, tc.raw)}
		r.accept(0, 2, 1, frames, nil, base, func(f streamFrame) {
			if f.kind == frameData {
				got += string(f.data)
			} else if f.kind != framePing {
				t.Fatalf("%s: delivered unexpected frame %d", tc.name, f.kind)
			}
		})
		if got != tc.got || r.buffered != 0 || r.largest != 2 {
			t.Fatalf("%s: got %q buffered %d largest %d", tc.name, got, r.buffered, r.largest)
		}
		if n := len(r.seen); n != tc.seen {
			t.Fatalf("%s: %d seen entries, want %d", tc.name, n, tc.seen)
		}
		if r.next != tc.next {
			t.Fatalf("%s: next %d, want %d", tc.name, r.next, tc.next)
		}
	}
	// 无法解析的重建包不交付也不改变状态。
	var r receiver
	r.accept(0, 2, 1, []streamFrame{repairFrame(0, 0, []byte{0xff}), repairFrame(1, 0, []byte{0xff})}, nil, base, func(streamFrame) {
		t.Fatal("delivered unparsable rebuilt packet")
	})
	if r.buffered != 0 || r.next != 1 || r.largest != 2 {
		t.Fatalf("unparsable rebuilt packet changed state: buffered %d next %d largest %d", r.buffered, r.next, r.largest)
	}
}

func TestReceiverRetriesDependentRepairs(t *testing.T) {
	// 收集同一个 seed 的流层系数（与 sender 的编码一致）。
	coeffs := func(seed uint32, n int) []byte {
		out := make([]byte, n)
		state := streamCoefficients(uint64(seed) + 1)
		for i := 0; i < n; i++ {
			if i > 0 && i%8 == 0 {
				state = streamCoefficients(uint64(seed) + uint64(i/8) + 1)
			}
			c := byte(state)
			state >>= 8
			if c == 0 {
				c = 1
			}
			out[i] = c
		}
		return out
	}
	// k=2 → 4 个缺失源；找 4 个线性相关的 seed，再找一个使秩满的 seed。
	rank := func(rows [][]byte) int {
		m := make([][]byte, len(rows))
		for i, r := range rows {
			m[i] = append([]byte(nil), r...)
		}
		r := 0
		for col := 0; col < 4 && r < len(m); col++ {
			p := -1
			for i := r; i < len(m); i++ {
				if m[i][col] != 0 {
					p = i
					break
				}
			}
			if p < 0 {
				continue
			}
			m[r], m[p] = m[p], m[r]
			inv := fecInv[m[r][col]]
			for j := col; j < 4; j++ {
				m[r][j] = fecMul[m[r][j]][inv]
			}
			for i := 0; i < len(m); i++ {
				if i == r || m[i][col] == 0 {
					continue
				}
				f := m[i][col]
				for j := col; j < 4; j++ {
					m[i][j] ^= fecMul[m[r][j]][f]
				}
			}
			r++
		}
		return r
	}
	// 先取 3 个线性无关的 seed，再取一个落在前三者张成空间里的。
	var dep []uint32
	for s := uint32(0); s < 100000 && len(dep) < 3; s++ {
		var rows [][]byte
		for _, d := range dep {
			rows = append(rows, coeffs(d, 4))
		}
		rows = append(rows, coeffs(s, 4))
		if rank(rows) == len(dep)+1 {
			dep = append(dep, s)
		}
	}
	for s := uint32(1000); s < 200000 && len(dep) < 4; s++ {
		rows := [][]byte{coeffs(dep[0], 4), coeffs(dep[1], 4), coeffs(dep[2], 4), coeffs(s, 4)}
		if rank(rows) == 3 {
			dep = append(dep, s)
		}
	}
	if len(dep) != 4 {
		t.Fatal("no dependent seed set found")
	}
	var extra uint32
	for s := uint32(100000); ; s++ {
		rows := [][]byte{coeffs(dep[0], 4), coeffs(dep[1], 4), coeffs(dep[2], 4), coeffs(dep[3], 4), coeffs(s, 4)}
		if rank(rows) == 4 && s != dep[0] && s != dep[1] && s != dep[2] && s != dep[3] {
			extra = s
			break
		}
	}

	var r receiver
	var got string
	deliver := func(f streamFrame) {
		if f.kind == frameData {
			got += string(f.data)
		}
	}
	base := time.Unix(1700000000, 0)
	packets := [][]byte{packetAt(1, 1, 0, "A"), packetAt(2, 1, 1, "B")}
	send := func(i int, seed uint32) {
		pn := uint64(10 + i)
		r.accept(0, pn, pn-1, []streamFrame{repairFrame(seed, 1, packets...)}, nil, base, deliver)
	}
	for i, seed := range dep {
		send(i, seed)
	}
	if len(r.stripes) != 1 || r.stripes[0].whole || r.stripes[0].fails != 1 || got != "" {
		t.Fatalf("dependent parity: stripes %+v got %q", r.stripes, got)
	}
	// 多一个独立的修复符号后重试成功。
	send(4, extra)
	if got != "AB" || r.buffered != 0 || len(r.stripes) != 0 {
		t.Fatalf("retry after dependent repairs failed: got %q buffered %d stripes %d", got, r.buffered, len(r.stripes))
	}
}

func TestReceiverSettlesAfterReorder(t *testing.T) {
	var r receiver
	deliver := func(streamFrame) {}
	base := time.Unix(1700000000, 0)
	ping := func(pn uint64, at time.Time) {
		r.accept(0, pn, pn-1, []streamFrame{{kind: framePing}}, nil, at, deliver)
	}
	ping(1, base)
	if a := r.report(base, 0); a.largest != 1 || a.settled != 2 || a.next != 2 {
		t.Fatalf("unexpected in-order report %+v", a)
	}
	ping(3, base.Add(10*time.Millisecond))
	if a := r.report(base.Add(10*time.Millisecond), 0); a.largest != 3 || a.next != 2 || a.settled != 4 {
		t.Fatalf("unexpected first gap report %+v", a)
	}
	// pn 2 迟到 20ms：此后最大包要等同样久才算 settled。
	ping(2, base.Add(30*time.Millisecond))
	ping(4, base.Add(31*time.Millisecond))
	if a := r.report(base.Add(31*time.Millisecond), 0); a.largest != 4 || a.next != 5 || a.settled != 4 {
		t.Fatalf("settled advanced before reorder wait: %+v", a)
	}
	if a := r.report(base.Add(60*time.Millisecond), 0); a.settled != 5 || a.largest != 4 || a.next != 5 {
		t.Fatalf("settled did not advance after reorder wait: %+v", a)
	}
}

func TestReceiverMultiPathWaitsRoundTrip(t *testing.T) {
	var r receiver
	deliver := func(streamFrame) {}
	base := time.Unix(1700000000, 0)
	r.accept(0, 1, 0, []streamFrame{{kind: framePing}}, nil, base, deliver)
	r.accept(1, 2, 1, []streamFrame{{kind: framePing}}, nil, base, deliver)
	// 路径 0 与路径 1 的最近新高都在 trip=50ms 内，10ms 时 settled 停在 2。
	if a := r.report(base.Add(10*time.Millisecond), 50*time.Millisecond); a.largest != 2 || a.settled != 2 {
		t.Fatalf("settled too early across paths: %+v", a)
	}
	if a := r.report(base.Add(60*time.Millisecond), 50*time.Millisecond); a.settled != 3 {
		t.Fatalf("settled did not advance after round trip: %+v", a)
	}
}

func TestReceiverSettlesAtDeadline(t *testing.T) {
	var r receiver
	deliver := func(streamFrame) {}
	base := time.Unix(1700000000, 0)
	ping := func(pn uint64, at time.Time) {
		r.accept(0, pn, pn-1, []streamFrame{{kind: framePing}}, nil, at, deliver)
	}
	ping(1, base)
	r.report(base, 0)
	// pn 3 先到、pn 2 迟到 20ms：此后最大包要等 20ms 才算结算。
	ping(3, base.Add(10*time.Millisecond))
	ping(2, base.Add(30*time.Millisecond))
	ping(4, base.Add(31*time.Millisecond))
	ping(6, base.Add(32*time.Millisecond)) // pn 5 丢失
	if a := r.report(base.Add(32*time.Millisecond), 0); a.largest != 6 || a.next != 5 || a.settled != 4 {
		t.Fatalf("unexpected report before deadline %+v", a)
	}
	// 没有新包到达：乱序迟到期未满不结算；期满后 settleTick 报告缺口被判丢。
	if r.settleTick(base.Add(50*time.Millisecond), 0) || r.settled != 4 {
		t.Fatalf("settle tick fired before reorder wait elapsed: settled %d", r.settled)
	}
	if !r.settleTick(base.Add(52*time.Millisecond), 0) || r.settled != 7 {
		t.Fatalf("settle tick missed lost gap: settled %d", r.settled)
	}
	// 只越过已到达的包号不构成要单独报告的消息。
	var q receiver
	pingQ := func(pn uint64, at time.Time) {
		q.accept(0, pn, pn-1, []streamFrame{{kind: framePing}}, nil, at, deliver)
	}
	pingQ(1, base)
	q.report(base, 0)
	pingQ(3, base.Add(10*time.Millisecond))
	pingQ(2, base.Add(30*time.Millisecond))
	pingQ(4, base.Add(31*time.Millisecond))
	pingQ(5, base.Add(32*time.Millisecond))
	if a := q.report(base.Add(32*time.Millisecond), 0); a.largest != 5 || a.next != 6 || a.settled != 4 {
		t.Fatalf("unexpected report %+v", a)
	}
	if q.settleTick(base.Add(52*time.Millisecond), 0) || q.settled != 6 {
		t.Fatalf("settle tick claimed arrival-only advance: settled %d", q.settled)
	}
}

func TestReceiverSettleTickIgnoresArrivedBeyondNext(t *testing.T) {
	var r receiver
	deliver := func(streamFrame) {}
	base := time.Unix(1700000000, 0)
	ping := func(pn uint64, at time.Time) {
		r.accept(0, pn, pn-1, []streamFrame{{kind: framePing}}, nil, at, deliver)
	}
	ping(1, base)
	r.report(base, 0) // settled=2, next=2
	// pn 4 先到、pn 3 迟到 20ms、pn 5 到达：pn 2、3 仍是缺口，next 停在 2。
	ping(4, base.Add(10*time.Millisecond))
	ping(3, base.Add(30*time.Millisecond))
	ping(5, base.Add(31*time.Millisecond))
	if a := r.report(base.Add(31*time.Millisecond), 0); a.settled != 5 || a.next != 2 || a.largest != 5 {
		t.Fatalf("unexpected report before deadline %+v", a)
	}
	// 等待期满只越过已到达的 pn 5（在 seen 中但高于 next）：不单独报告。
	if r.settleTick(base.Add(51*time.Millisecond), 0) || r.settled != 6 || r.next != 2 || !r.seen[5] {
		t.Fatalf("settle tick treated arrived packet as gap: settled %d next %d seen %v", r.settled, r.next, r.seen[5])
	}
}

func TestReceiverSettleTickWaitsRoundTrip(t *testing.T) {
	var r receiver
	deliver := func(streamFrame) {}
	base := time.Unix(1700000000, 0)
	r.accept(0, 1, 0, []streamFrame{{kind: framePing}}, nil, base, deliver)
	r.accept(1, 2, 1, []streamFrame{{kind: framePing}}, nil, base, deliver)
	r.accept(0, 4, 3, []streamFrame{{kind: framePing}}, nil, base.Add(10*time.Millisecond), deliver) // pn 3 丢失
	// pn 3 是缺口：路径 1 在 0ms、路径 0 在 10ms 各有新高，两者在 50ms 的
	// trip 内都算活跃，30ms 时 settleTick 还不应判丢。
	if a := r.report(base.Add(10*time.Millisecond), 50*time.Millisecond); a.settled != 3 || a.largest != 4 || a.next != 3 {
		t.Fatalf("unexpected report %+v", a)
	}
	if r.settleTick(base.Add(30*time.Millisecond), 50*time.Millisecond) || r.settled != 3 {
		t.Fatalf("settle tick fired within round trip: settled %d", r.settled)
	}
	if !r.settleTick(base.Add(60*time.Millisecond), 50*time.Millisecond) || r.settled != 5 {
		t.Fatalf("settle tick missed gap after round trip: settled %d", r.settled)
	}
}
