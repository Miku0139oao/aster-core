//go:build !no_tsubasa

package tsubasa

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func testStream(t *testing.T) (*Client, *stream) {
	t.Helper()
	c, _ := testPacketConn(t)
	c.initialMax, c.connMax = streamWindow, connWindow
	conn, err := c.OpenStream(context.Background(), "example.org:443")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return c, conn.(*stream)
}

func TestStreamReassembly(t *testing.T) {
	c, s := testStream(t)
	// FIN 先到，重传段覆盖两个非连续片段，并与右端重叠。
	for _, p := range []struct {
		start uint64
		data  string
		fin   bool
	}{
		{10, "kl", true},
		{6, "gh", false},
		{4, "ef", false},
		{6, "gh", false},
		{3, "defghijk", false},
		{0, "abcde", false},
	} {
		c.deliver(streamFrame{kind: frameData, id: s.id, offset: p.start, data: []byte(p.data), fin: p.fin})
	}
	s.SetReadDeadline(time.Now().Add(time.Second))
	b, err := io.ReadAll(s)
	if err != nil || string(b) != "abcdefghijkl" || c.buffered != 0 || c.consumed != 12 {
		t.Fatalf("reassembly %q, buffered=%d consumed=%d err=%v", b, c.buffered, c.consumed, err)
	}
}

func TestStreamHalfCloseAndCredit(t *testing.T) {
	c, s := testStream(t)
	c.deliver(streamFrame{kind: frameLimit, id: s.id, value: 3})
	s.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
	if n, err := s.Write([]byte("abcd")); n != 3 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("short write %d: %v", n, err)
	}
	c.deliver(streamFrame{kind: frameLimit, id: s.id, value: 4})
	s.SetWriteDeadline(time.Time{})
	if n, err := s.Write([]byte("d")); n != 1 || err != nil {
		t.Fatalf("resumed write %d: %v", n, err)
	}
	if err := s.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write([]byte("e")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after FIN: %v", err)
	}
	c.deliver(streamFrame{kind: frameData, id: s.id, data: []byte("ok")})
	var b [2]byte
	if _, err := io.ReadFull(s, b[:]); err != nil || string(b[:]) != "ok" {
		t.Fatalf("read after FIN: %v", err)
	}
	s.Close()
	for _, end := range []uint64{creditStep, creditStep - 1, creditStep, creditStep + 2} {
		c.deliver(streamFrame{kind: frameData, id: s.id, offset: end - 1, data: []byte{0}, fin: end > creditStep})
	}
	if c.buffered != 0 || c.consumed != creditStep+2 || c.lastCredit != creditStep || len(c.retired) != 0 {
		t.Fatalf("lost connection credit: buffered=%d consumed=%d last=%d", c.buffered, c.consumed, c.lastCredit)
	}
}

func TestStreamOpenBackpressure(t *testing.T) {
	c, _ := testStream(t)
	c.sender.window = 1
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.OpenStream(ctx, "example.org:80"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked open: %v", err)
	}
	c.sender.ack(&ackReport{largest: 1, next: 2}, time.Now())
	if _, err := c.OpenStream(context.Background(), "example.org:80"); err != nil {
		t.Fatal(err)
	}
}

func TestAckFrequencyFrame(t *testing.T) {
	c, _ := testPacketConn(t)
	if got := c.ackThreshold(); got != defaultAckEvery {
		t.Fatalf("default ack threshold %d", got)
	}
	c.deliver(streamFrame{kind: frameAckFrequency, id: 1, value: 3, offset: 2500})
	if c.ackEvery != 3 || c.ackDelay != 2500*time.Microsecond {
		t.Fatalf("ack frequency %d/%v", c.ackEvery, c.ackDelay)
	}
	c.deliver(streamFrame{kind: frameAckFrequency, id: 2, value: 0, offset: 1 << 40})
	if c.ackEvery != 1 || c.ackDelay != maxAckDelay {
		t.Fatalf("upper clamped ack frequency %d/%v", c.ackEvery, c.ackDelay)
	}
	c.deliver(streamFrame{kind: frameAckFrequency, id: 3, value: 99, offset: 0})
	if c.ackEvery != maxAckEvery || c.ackDelay != 0 {
		t.Fatalf("lower clamped ack frequency %d/%v", c.ackEvery, c.ackDelay)
	}
	c.deliver(streamFrame{kind: frameAckFrequency, id: 2, value: 1, offset: 999})
	if c.ackEvery != maxAckEvery || c.ackDelay != 0 {
		t.Fatalf("stale ack frequency applied %d/%v", c.ackEvery, c.ackDelay)
	}
}

func TestEmitPacingSkipsReportPacket(t *testing.T) {
	c := &Client{budget: 1200, done: make(chan struct{}), wake: make(chan struct{}), out: make(chan outgoing, 4)}
	c.sender.init()
	now := time.Now()
	c.sender.paceGap = time.Millisecond
	c.sender.paceNext = now
	// sendAck 的纯报告/回执包（own 首字节 0）不经过 stream.Write 的节流等待，
	// 不能占用节奏额度，否则下载时 ACK 会一路推高 paceNext。
	if err := c.emit([]byte{0, frameTally}); err != nil {
		t.Fatal(err)
	}
	if !c.sender.paceNext.Equal(now) {
		t.Fatalf("report-only emit advanced pacing to %v", c.sender.paceNext.Sub(now))
	}
	if err := c.emit([]byte{1, framePing}); err != nil {
		t.Fatal(err)
	}
	// paceAccount 以 emit 内的当前时刻记账；调度延迟超过 paceCredit（2ms）时
	// 从当前时刻减 paceCredit 起算，所以按区间断言，不依赖 <2ms 的墙钟。
	if done := time.Now(); c.sender.paceNext.Before(now.Add(time.Millisecond)) || c.sender.paceNext.After(done.Add(time.Millisecond)) {
		t.Fatalf("data emit pacing advance %v", c.sender.paceNext.Sub(now))
	}
}

func TestStreamAckIncludesPathReport(t *testing.T) {
	c, _ := testPacketConn(t)
	c.paths = []net.Conn{nil, nil}
	defer func() { c.paths = nil }()
	c.reportEvery = 250 * time.Millisecond
	now := time.Now()
	c.stats[1] = pathStats{highest: 31, packets: 25, bytes: 13000, arrived: now, reported: now, dirty: true}
	c.receiver = receiver{largest: 10, next: 11}
	c.sendAck()
	p := <-c.out
	if p.path != 1 || p.frame[0] != 0x8f {
		t.Fatalf("path %d frame %x", p.path, p.frame)
	}
	n := int(binary.BigEndian.Uint16(p.frame[1:]))
	fields := p.frame[7+n:]
	if len(fields) != 41 || fields[0] != 1 || fields[1] != 37 || fields[2] != 1 ||
		binary.BigEndian.Uint64(fields[3:]) != 31 || binary.BigEndian.Uint16(fields[39:]) != 39 {
		t.Fatalf("wrong report %x", fields)
	}
}

func TestMaintenanceReportsSettledAtDeadline(t *testing.T) {
	c := &Client{budget: 1200, done: make(chan struct{}), wake: make(chan struct{}), out: make(chan outgoing, 8)}
	c.sender.init()
	base := time.Now()
	// 与 TestReceiverSettlesAtDeadline 相同的到达序列：pn 3 先到、pn 2 迟到
	// 20ms，pn 5 丢失。等待期满后不再有新包触发回执，maintenance 的定时器
	// 须按时把缺口判丢并发出报告，对端才不会把 pn 5 当成仍在途中。
	ping := func(pn uint64, at time.Time) {
		c.receiver.accept(0, pn, pn-1, []streamFrame{{kind: framePing}}, nil, at, func(streamFrame) {})
	}
	ping(1, base)
	c.receiver.report(base, 0)
	ping(3, base.Add(10*time.Millisecond))
	ping(2, base.Add(30*time.Millisecond))
	ping(4, base.Add(31*time.Millisecond))
	ping(6, base.Add(32*time.Millisecond))
	c.lastRecv = time.Now()
	go c.maintenance()
	defer close(c.done)
	check := func(p outgoing) {
		t.Helper()
		if p.path != 0 || p.frame[0] != 0x0f {
			t.Fatalf("path %d frame %x", p.path, p.frame[0])
		}
		n := int(binary.BigEndian.Uint16(p.frame[1:]))
		_, _, frames, _, err := parseStreamPacket(p.frame[7 : 7+n])
		if err != nil || len(frames) != 1 || frames[0].kind != frameTally {
			t.Fatalf("frames %+v err %v", frames, err)
		}
		if a := frames[0].tally; a == nil || a.largest != 6 || a.next != 5 || a.settled != 7 {
			t.Fatalf("unexpected tally %+v", a)
		}
	}
	select {
	case p := <-c.out:
		check(p)
	case <-time.After(5 * time.Second):
		t.Fatal("no report at reorder deadline")
	}
	// 之后没有新包到达：同一份报告按 reportGap 再重发两次，丢一份也有兜底。
	for i := 0; i < settleRepeats; i++ {
		select {
		case p := <-c.out:
			check(p)
		case <-time.After(5 * time.Second):
			t.Fatalf("missing repeat %d of deadline report", i+1)
		}
	}
	select {
	case p := <-c.out:
		t.Fatalf("unexpected extra packet %x", p.frame)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestRoundTripFallsBackToInitial(t *testing.T) {
	c := &Client{}
	c.sender.init()
	if c.roundTrip() != initialRTT {
		t.Fatalf("unsampled round trip %v, want initial %v", c.roundTrip(), initialRTT)
	}
	c.sender.rtt = 40 * time.Millisecond
	if c.roundTrip() != 40*time.Millisecond {
		t.Fatalf("sampled round trip %v", c.roundTrip())
	}
}

func TestReportGapMatchesRoundTripSixteenth(t *testing.T) {
	c := &Client{}
	if got, want := c.reportGap(), initialRTT/16; got != want {
		t.Fatalf("default reportGap = %v, want %v", got, want)
	}
	c.sender.rtt = 10 * time.Millisecond
	if got := c.reportGap(); got != 2*time.Millisecond {
		t.Fatalf("low reportGap = %v, want 2ms", got)
	}
	c.sender.rtt = time.Second
	if got := c.reportGap(); got != 20*time.Millisecond {
		t.Fatalf("high reportGap = %v, want 20ms", got)
	}
}

func TestRetiredStreamEvictionKeepsWindow(t *testing.T) {
	c, s := testStream(t)
	// 最早关闭的流号反而最大：淘汰依关闭先后，不依流号。
	const first = 1 << 20
	for i := uint64(0); i < maxRetired; i++ {
		c.retire(first-2*i, retiredStream{0, streamWindow})
	}
	c.deliver(streamFrame{kind: frameReset, id: s.id, value: 1})
	if _, ok := c.retired[first]; ok || len(c.retired) != maxRetired {
		t.Fatalf("earliest closed stream kept, %d retired", len(c.retired))
	}
	if _, ok := c.retired[s.id]; !ok {
		t.Fatal("closed stream not retired")
	}
	// 对端一个字节也没发过，连接额度不能增加。
	if c.consumed != 0 || c.lastCredit != 0 {
		t.Fatalf("credited unsent data: consumed=%d last=%d", c.consumed, c.lastCredit)
	}
}

func TestRetiredStreamCreditSurvivesNewStreams(t *testing.T) {
	c, s := testStream(t)
	s.Close()
	for i := 0; i < 2*maxRetired+maxStreams; i++ {
		// 确认已发的包并清空输出，只观察已关闭流的记录。
		c.sender.ack(&ackReport{largest: c.sender.next - 1, next: c.sender.next}, time.Now())
		for len(c.out) > 0 {
			<-c.out
		}
		next, err := c.openLocked("example.org:443")
		if err != nil {
			t.Fatal(err)
		}
		next.closeLocked()
		c.deliver(streamFrame{kind: frameData, id: next.id, fin: true})
	}
	if len(c.retired) != 1 || len(c.retiredOrder) > 2*maxRetired {
		t.Fatalf("%d retired, %d queued", len(c.retired), len(c.retiredOrder))
	}
	c.deliver(streamFrame{kind: frameData, id: s.id, data: make([]byte, 1<<20), fin: true})
	if c.consumed != 1<<20 || c.lastCredit != 1<<20 || len(c.retired) != 0 {
		t.Fatalf("lost connection credit: consumed=%d last=%d retired=%d", c.consumed, c.lastCredit, len(c.retired))
	}
}
