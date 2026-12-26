//go:build !no_tsubasa

package tsubasa

import (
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
	if a := r.report(base.Add(2*time.Millisecond), 0); a.next != 2 || len(a.stripes) != 1 || a.stripes[0] != (stripeStatus{first: 1, packets: 2, repairs: 1}) {
		t.Fatalf("unexpected partial report %+v", a)
	}
	last := appendStreamFrame([]byte{7, 6}, repairFrame(1, 4, packets...))
	send(base.Add(3*time.Millisecond), last)
	send(base.Add(4*time.Millisecond), last)
	send(base.Add(4*time.Millisecond), packets[1])
	send(base.Add(5*time.Millisecond), []byte{4, 3, framePing})
	send(base.Add(6*time.Millisecond), []byte{2, 1, framePing})
	if got != "ABlost" || r.buffered != 0 {
		t.Fatalf("delivered %q, retained %d bytes", got, r.buffered)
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
	if a := r.report(now, 0); a.next != 65 || a.more || len(a.stripes) != 1 || a.stripes[0].first != 66 || r.buffered != 5 {
		t.Fatalf("unexpected report after advancing floor %+v buffered %d", a, r.buffered)
	}
	// 超出水位可追踪范围的包被当作丢包：不保留也不确认，连接继续。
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
	if len(r.stripes) != 1 || r.stripes[0].repairs != 1 || r.buffered != len(first.data) {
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
	if len(r.stripes) != 1 || r.stripes[0].repairs != 1 || r.buffered != width || got != "" {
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
	saved := r.buffered
	r.buffered = receiveBytes + 1
	send(memberPacket(3, 2, "C"))
	if delivered != 2 || r.got(3) || r.largest != 2 || r.buffered != receiveBytes+1 {
		t.Fatalf("accepted member beyond receive cap: delivered %d largest %d buffered %d", delivered, r.largest, r.buffered)
	}
	r.buffered = saved
	send(memberPacket(3, 2, "C"))
	if delivered != 3 || !r.got(3) || r.largest != 3 {
		t.Fatalf("dropped member that fits: delivered %d largest %d", delivered, r.largest)
	}
}

func TestReceiverStripeLimitDropsNewest(t *testing.T) {
	r := receiver{floor: 1, next: 1}
	for i := 0; i < receiveStripes; i++ {
		r.stripes = append(r.stripes, &receiveStripe{stripeStatus: stripeStatus{first: uint64(2 + i)}})
	}
	// 满员时只接收已有条带或比最老条带更靠前的条带，更新的按丢包处理。
	if r.setFits(uint64(2+receiveStripes), uint64(2+receiveStripes)) {
		t.Fatal("accepted stripe beyond limit")
	}
	if !r.setFits(1, 1) || !r.setFits(uint64(2+receiveStripes-1), uint64(2+receiveStripes-1)) {
		t.Fatal("rejected older or existing stripe")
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
		t.Fatalf("dependent repairs: stripes %+v got %q", r.stripes, got)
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
	// 两条路径都在最近一个往返内有到达：较慢路径上的包再等一个往返。
	if a := r.report(base.Add(10*time.Millisecond), 50*time.Millisecond); a.largest != 2 || a.settled != 2 {
		t.Fatalf("settled too early across paths: %+v", a)
	}
	if a := r.report(base.Add(60*time.Millisecond), 50*time.Millisecond); a.settled != 3 {
		t.Fatalf("settled did not advance after round trip: %+v", a)
	}
}
