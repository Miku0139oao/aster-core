//go:build !no_tsubasa

package tsubasa

import (
	"bytes"
	"testing"
	"time"
)

type sentFrames [][]byte

func (out *sentFrames) emit(own []byte) error {
	*out = append(*out, bytes.Clone(own))
	return nil
}

func (out sentFrames) receive(t *testing.T, r *receiver, lost int, deliver func(streamFrame)) {
	t.Helper()
	for i, raw := range out {
		if i == lost {
			continue
		}
		pn, back, frames, own, err := parseStreamPacket(raw)
		if err != nil {
			t.Fatal(err)
		}
		r.accept(0, pn, back, frames, own, time.Now(), deliver)
	}
}

func TestSenderStripe(t *testing.T) {
	var s sender
	s.init()
	now := time.Now()
	var out sentFrames
	for i := 0; i < stripeSize; i++ {
		f := streamFrame{kind: frameData, data: bytes.Repeat([]byte{byte(i)}, i+1)}
		if err := s.queue(f, true, 1200, now, out.emit); err != nil {
			t.Fatal(err)
		}
		f.data[0] = 255
	}
	if len(out) != stripeSize+2 || len(s.pending) != stripeSize || len(s.sources) != 0 {
		t.Fatal("expected eight members and two repairs")
	}
	for lost := 0; lost < stripeSize; lost++ {
		var r receiver
		var counts [stripeSize]int
		out.receive(t, &r, lost, func(f streamFrame) {
			if f.kind != frameData || len(f.data) == 0 || int(f.data[0])+1 != len(f.data) {
				t.Fatalf("unexpected frame %+v", f)
			}
			counts[f.data[0]]++
		})
		for i, n := range counts {
			if n != 1 {
				t.Fatalf("dropped %d, delivered %d %d times", lost, i, n)
			}
		}
	}
}

func TestSenderPartialStripe(t *testing.T) {
	var s sender
	s.init()
	var out sentFrames
	now := time.Now()
	if err := s.queue(streamFrame{kind: framePing}, true, 1200, now, out.emit); err != nil {
		t.Fatal(err)
	}
	ack := &ackReport{largest: 1, next: 2}
	if !s.ack(ack, now) || s.ack(ack, now) || s.floor() != 1 {
		t.Fatal("early ACK retired open stripe")
	}
	if ok, err := s.tick(now.Add(stripeWait), out.emit); err != nil || !ok || len(out) != 3 || s.floor() != 4 {
		t.Fatalf("partial stripe failed to flush: %v", err)
	}
	for _, raw := range out[1:] {
		pn, back, frames, _, err := parseStreamPacket(raw)
		if err != nil || pn-back != 1 || len(frames) != 1 || frames[0].kind != frameRepair {
			t.Fatalf("unexpected repair %x", raw)
		}
	}
}

func TestSenderProbesRepairGap(t *testing.T) {
	var s sender
	s.init()
	now := time.Now()
	var out sentFrames
	queue := func() {
		for i := 0; i < stripeSize; i++ {
			if err := s.queue(streamFrame{kind: frameData, offset: uint64(i)}, true, 1200, now, out.emit); err != nil {
				t.Fatal(err)
			}
		}
	}
	queue()
	var r receiver
	// 第一条带的第二份修复（pn 10）丢失：成员都到了，对端 next 停在 10。
	out[:stripeSize+1].receive(t, &r, -1, func(streamFrame) {})
	// 下一条带的第一个成员（pn 11）在得知缺口前就已发出，下界还停在 1。
	if err := s.queue(streamFrame{kind: frameData, offset: uint64(stripeSize)}, true, 1200, now, out.emit); err != nil {
		t.Fatal(err)
	}
	out[stripeSize+2:].receive(t, &r, -1, func(streamFrame) {})
	ack := r.report(time.Now(), 0)
	if ack.next != 10 || !s.ack(ack, now) || s.acked != 10 || len(s.pending) != 1 {
		t.Fatalf("unexpected report %+v acked %d pending %d", ack, s.acked, len(s.pending))
	}
	window := s.window
	before := len(out)
	// 尾条带刷出后，缺口在非 pending 的包号上：先发探针，不重传队首、不缩窗。
	if ok, err := s.tick(now.Add(stripeWait), out.emit); !ok || err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(out) != before+3 || s.window != window {
		t.Fatalf("expected two tail repairs and a probe: got %d packets, window %d", len(out)-before, s.window)
	}
	pn, back, frames, _, err := parseStreamPacket(out[len(out)-1])
	if err != nil || pn != 14 || pn-back != 11 || len(frames) != 1 || frames[0].kind != framePing {
		t.Fatalf("unexpected probe %x (%v)", out[len(out)-1], err)
	}
	// 探针到达后对端 base 越过缺口，累计确认恢复前进。
	out[before:].receive(t, &r, -1, func(streamFrame) {})
	if report := r.report(time.Now(), 0); report.next != 15 || !s.ack(report, now) || len(s.pending) != 0 {
		t.Fatalf("probe failed to advance ACK: next %d pending %d", report.next, len(s.pending))
	}
}

func TestSenderSkipsLostDatagram(t *testing.T) {
	var s sender
	s.init()
	var out sentFrames
	now := time.Now()
	for _, kind := range []byte{framePing, frameDatagram, frameData} {
		if err := s.queue(streamFrame{kind: kind}, false, 1200, now, out.emit); err != nil {
			t.Fatal(err)
		}
	}
	var r receiver
	data := 0
	deliver := func(f streamFrame) {
		if f.kind == frameData {
			data++
		}
	}
	out.receive(t, &r, 1, deliver)
	if !s.ack(r.report(time.Now(), 0), now) || s.floor() != 3 {
		t.Fatal("failed to skip lost datagram")
	}
	// 缺口在丢失的数据报号上：tick 立刻发探针推进水位线，不重传已到的数据。
	if ok, err := s.tick(now, out.emit); err != nil || !ok || len(out) != 4 {
		t.Fatalf("expected watermark probe: %v", err)
	}
	pn, back, frames, _, err := parseStreamPacket(out[3])
	if err != nil || pn != 4 || pn-back != 3 || len(frames) != 1 || frames[0].kind != framePing {
		t.Fatalf("unexpected probe %x (%v)", out[3], err)
	}
	out[3:].receive(t, &r, -1, deliver)
	if !s.ack(r.report(time.Now(), 0), now) || data != 1 || len(s.pending) != 0 {
		t.Fatal("probe failed to advance ACK or duplicate data delivered")
	}
}

func TestSenderBurstRecovery(t *testing.T) {
	var s sender
	s.init()
	now := time.Now()
	var out sentFrames
	for i := 0; i < 32; i++ {
		if err := s.queue(streamFrame{kind: frameData, offset: uint64(i)}, false, 1200, now, out.emit); err != nil {
			t.Fatal(err)
		}
	}
	var r receiver
	delivered := 0
	deliver := func(streamFrame) { delivered++ }
	// 前 20 包连续丢失，其余已到达。未推进累计确认的报告也能触发提前重传。
	out[20:].receive(t, &r, -1, deliver)
	if s.ack(r.report(time.Now(), 0), now) {
		t.Fatal("gap report falsely advanced cumulative ACK")
	}
	if ok, err := s.tick(now.Add(time.Millisecond), out.emit); !ok || err != nil || len(out) != 32 {
		t.Fatal("retried before reorder delay")
	}
	now = now.Add(30 * time.Millisecond)
	if ok, err := s.tick(now, out.emit); !ok || err != nil || len(out) != 32+retryBatch {
		t.Fatalf("unexpected initial batch: %d packets, %v", len(out)-32, err)
	}
	out[32:].receive(t, &r, -1, deliver)
	if !s.ack(r.report(time.Now(), 0), now) || s.floor() != retryBatch+1 {
		t.Fatal("first batch did not advance cumulative ACK")
	}
	before := len(out)
	if ok, err := s.tick(now, out.emit); !ok || err != nil || len(out)-before > retryBatch {
		t.Fatalf("unexpected follow-up batch: %d packets, %v", len(out)-before, err)
	}
	out[before:].receive(t, &r, -1, deliver)
	if !s.ack(r.report(time.Now(), 0), now) || len(s.pending) != 0 || delivered != 32 {
		t.Fatalf("burst not recovered, delivered %d frames", delivered)
	}
}

func TestSenderControlReserve(t *testing.T) {
	var s sender
	s.init()
	s.window = sendWindow
	now := time.Now()
	queue := func(f streamFrame) error {
		return s.queue(f, false, 1200, now, func([]byte) error { return nil })
	}
	for i := 0; i < sendWindow; i++ {
		if err := queue(streamFrame{kind: frameData}); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []streamFrame{
		{kind: frameData},
		{kind: frameData, fin: true, data: []byte{1}},
		{kind: frameOpen},
		{kind: frameDatagram},
	} {
		if err := queue(f); err != errSendWindow {
			t.Fatalf("frame %+v consumed control reserve", f)
		}
	}
	for i := 0; i < controlReserve; i++ {
		f := streamFrame{kind: frameData, fin: true, id: uint64(i)}
		if i%2 == 1 {
			f = streamFrame{kind: frameLimit, id: uint64(i)}
		}
		if err := queue(f); err != nil {
			t.Fatalf("control %d: %v", i, err)
		}
	}
	if err := queue(streamFrame{kind: frameReset}); err != errSendWindow {
		t.Fatal("unbounded control queue")
	}
}

func TestSenderTimeout(t *testing.T) {
	var s sender
	s.init()
	now := time.Now()
	var out sentFrames
	for i := 0; i < 32; i++ {
		if err := s.queue(streamFrame{kind: framePing}, false, 1200, now, out.emit); err != nil {
			t.Fatal(err)
		}
	}
	if !s.full() {
		t.Fatal("window not enforced")
	}
	for i := 0; i < 10; i++ {
		now = now.Add(4 * time.Second)
		ok, err := s.tick(now, out.emit)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			if len(out) != 32+retryBatch+7 || s.window != 22 {
				t.Fatal("unexpected retry count or window size")
			}
			for _, retry := range out[32+retryBatch:] {
				if !bytes.Equal(retry, out[0]) {
					t.Fatal("stalled ACK triggered retransmission beyond first batch")
				}
			}
			return
		}
	}
	t.Fatal("missing timeout")
}

func TestSenderRecoveryHalvesOnce(t *testing.T) {
	var s sender
	s.init()
	s.window, s.ssthresh = 100, 100
	now := time.Now()
	var out sentFrames
	for i := 0; i < 100; i++ {
		if err := s.queue(streamFrame{kind: frameData, offset: uint64(i)}, false, 1200, now, out.emit); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Second)
	if ok, err := s.tick(now, out.emit); !ok || err != nil {
		t.Fatal(err)
	}
	after := int(100 * lossBeta)
	if s.window != after || s.recovery != 100 || s.ssthresh != after {
		t.Fatalf("window=%d ssthresh=%d recovery=%d", s.window, s.ssthresh, s.recovery)
	}
	base := len(out)
	now = now.Add(time.Second)
	if ok, err := s.tick(now, out.emit); !ok || err != nil {
		t.Fatal(err)
	}
	if s.window != after || len(out) == base {
		t.Fatalf("recovery halved again: window=%d retransmits=%d", s.window, len(out)-base)
	}
	if !s.ack(&ackReport{largest: 5, next: 4, settled: 6}, now) {
		t.Fatal("partial ack rejected")
	}
	if s.window != after || s.recovery != 100 {
		t.Fatalf("window grew inside recovery: %d", s.window)
	}
	if !s.ack(&ackReport{largest: 100, next: 101, settled: 101}, now) || s.recovery != 0 {
		t.Fatal("recovery did not exit")
	}
}

func TestSenderCubicGrowth(t *testing.T) {
	var s sender
	s.init()
	now := time.Now()
	s.window, s.ssthresh = 70, 70
	s.wmax, s.cubicEpoch, s.cubicK = 100, now, 4*time.Second
	s.rtt = 50 * time.Millisecond
	for i := 1; i <= 50; i++ {
		s.grow(4, now.Add(time.Duration(i)*100*time.Millisecond))
	}
	if s.window <= 70 || s.window > 130 {
		t.Fatalf("cubic window=%d after growth", s.window)
	}
	// 慢启动：ssthresh 以下每次确认直接加 n。
	var ss sender
	ss.init()
	ss.minRTT = 50 * time.Millisecond
	w := ss.window
	ss.grow(8, now)
	if ss.window != w+8 {
		t.Fatalf("slow start window=%d want %d", ss.window, w+8)
	}
}

func TestSenderPacing(t *testing.T) {
	var s sender
	s.init()
	s.window = 100
	s.minRTT = 100 * time.Millisecond
	s.fec = true
	s.paceUpdate()
	// 100 个窗口封包加 25% 修复，摊在一个最小 RTT 内：每包 0.8ms。
	if s.paceGap != 800*time.Microsecond {
		t.Fatalf("paceGap=%v", s.paceGap)
	}
	now := time.Now()
	if s.paceWait(now) != 0 {
		t.Fatal("paced before first send")
	}
	s.paceAccount(now)
	if w := s.paceWait(now); w != 800*time.Microsecond {
		t.Fatalf("wait=%v", w)
	}
	if w := s.paceWait(now.Add(300 * time.Microsecond)); w != 500*time.Microsecond {
		t.Fatalf("wait=%v", w)
	}
	s.paceAccount(now)
	if w := s.paceWait(now); w != 1600*time.Microsecond {
		t.Fatalf("wait=%v", w)
	}
	// 闲置后不累积额度：最多落后 paceCredit（2ms），补送 3 包后回到节奏。
	fresh := now.Add(2 * time.Second)
	if w := s.paceWait(fresh); w != 0 {
		t.Fatalf("idle wait=%v", w)
	}
	free := 0
	for i := 0; i < 10; i++ {
		if s.paceWait(fresh) > 0 {
			break
		}
		s.paceAccount(fresh)
		free++
	}
	if free != 3 {
		t.Fatalf("idle catch-up burst=%d packets, want 3", free)
	}
	if w := s.paceWait(fresh); w <= 0 || w > 800*time.Microsecond {
		t.Fatalf("wait after catch-up=%v", w)
	}
	// 同刻连发 20 包全部计入排程，不会被截断成小额度。
	at := fresh.Add(time.Second)
	for i := 0; i < 20; i++ {
		s.paceAccount(at)
	}
	if w := s.paceWait(at); w != 14*time.Millisecond {
		t.Fatalf("burst wait=%v", w)
	}
	// 无最小 RTT 或未启用时不节流。
	var off sender
	off.init()
	off.window = 100
	off.paceUpdate()
	if off.paceGap != 0 || off.paceWait(now) != 0 {
		t.Fatal("pacing without minRTT")
	}
	// 每次确认以最小 RTT 与新窗口重算间隔。
	var live sender
	live.init()
	live.sampleRTT(40*time.Millisecond, now)
	live.grow(8, now)
	live.paceUpdate()
	if live.minRTT != 40*time.Millisecond || live.paceGap <= 0 {
		t.Fatalf("minRTT=%v gap=%v", live.minRTT, live.paceGap)
	}
	live.window = 200
	live.paceUpdate()
	if live.paceGap != 40*time.Millisecond/200 {
		t.Fatalf("gap not scaled with window: %v", live.paceGap)
	}
}

func TestSenderFECOnlyWhenLossy(t *testing.T) {
	var s sender
	s.init()
	now := time.Now()
	var out sentFrames
	queueStripe := func() int {
		before := len(out)
		for i := 0; i < stripeSize; i++ {
			if err := s.queue(streamFrame{kind: frameData, offset: uint64(i)}, true, 1200, now, out.emit); err != nil {
				t.Fatal(err)
			}
		}
		return len(out) - before
	}
	ackAll := func() {
		need := s.next - 1
		if !s.ack(&ackReport{largest: need, next: need + 1, settled: need + 1}, now) {
			t.Fatal("ack rejected")
		}
	}
	// 刚开始（尚无丢包记录）的完整条带照旧带两份修复。
	if got := queueStripe(); got != stripeSize+2 {
		t.Fatalf("initial stripe emitted %d packets", got)
	}
	ackAll()
	// 安静超过 fecHold：完整条带只送 member，不送修复。
	now = now.Add(fecHold + time.Second)
	if got := queueStripe(); got != stripeSize {
		t.Fatalf("clean stripe emitted %d packets", got)
	}
	// 持续没收到确认，tick 到期触发重传 → 记为丢包路径。
	now = now.Add(s.rto + time.Second)
	before := len(out)
	if ok, err := s.tick(now, out.emit); !ok || err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(out) == before {
		t.Fatal("no retransmission")
	}
	// 重新排空窗口后，下一条完整条带恢复送出修复包。
	out = out[:0]
	ackAll()
	if got := queueStripe(); got != stripeSize+2 {
		t.Fatalf("stripe after loss emitted %d packets", got)
	}
}
