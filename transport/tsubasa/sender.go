//go:build !no_tsubasa

package tsubasa

import (
	"errors"
	"math"
	"time"
)

const (
	sendWindow     = 512
	controlReserve = maxStreams
	retryBatch     = 16
	stripeSize     = 8
	stripeWait     = 10 * time.Millisecond
	// initialRTT 是 roundTrip 在 sender.rtt 為 0 時回傳的常數。
	initialRTT = 300 * time.Millisecond

	// 每个恢复期最多缩窗一次，乘性减少系数与 CUBIC 常数（RFC 9438）。
	lossBeta      = 0.7
	cubicC        = 0.4
	minSendWindow = 8
	// minRTT 超过这段时间没有更新就重新取样，避免路径改变后沿用旧值。
	minRTTMemory = 10 * time.Second
	// paceCredit 是 paceAccount 允許 paceNext 落後 now 的上限。
	paceCredit = 2 * time.Millisecond
	// 距离上次重传超过这段时间视为干净路径：整条带省略修复包，有重传就恢复。
	fecHold = 5 * time.Second
)

var errSendWindow = errors.New("tsubasa: send window exhausted")

type sentPacket struct {
	pn      uint64
	own     []byte
	sent    time.Time
	retries int
}

type sender struct {
	next, acked, settled uint64
	// recovery 是恢复点：进入恢复期时已送出的最大包号，累计确认越过后才离开。
	recovery uint64
	pending  []sentPacket
	// window 以包计；ssthresh 之上改用 CUBIC 增窗。
	window, ssthresh int
	rtt, jitter, rto time.Duration
	minRTT           time.Duration
	minRTTAt         time.Time
	cursor           int

	wmax        float64
	cubicEpoch  time.Time
	cubicK      time.Duration
	cubicCredit float64
	paceGap     time.Duration
	paceNext    time.Time
	fec         bool
	first       uint64
	started     time.Time
	sources     [][]byte
	lossAt      time.Time
	// 为哪个累计确认缺口发过水位线探针、何时发的。
	probeAck uint64
	probeAt  time.Time
}

func (s *sender) init() {
	*s = sender{next: 1, acked: 1, window: 32, ssthresh: sendWindow, rto: initialRTT}
}

func (s *sender) path(n int) byte {
	if n <= 1 {
		return 0
	}
	i := s.cursor % n
	s.cursor = (i + 1) % n
	return byte(i)
}

// 未刷出的条带可能包含已确认的包。两份修复都发出前仍需对端保留这些源。
func (s *sender) floor() uint64 {
	pn := s.next
	if len(s.pending) != 0 {
		pn = s.pending[0].pn
	}
	if s.first != 0 && s.first < pn {
		pn = s.first
	}
	return pn
}

func (s *sender) full() bool {
	return len(s.pending) >= s.window || s.next-s.floor() >= 4096
}

func (s *sender) ack(t *ackReport, now time.Time) bool {
	if t == nil || t.next < s.acked || t.next > t.largest+1 || t.largest >= s.next {
		return false
	}
	// 累计确认不动时，settled 仍能表明缺口后有更新的包已越过重排等待期。
	if t.settled > s.settled && t.settled <= t.largest+1 {
		s.settled = t.settled
	}
	if t.next == s.acked {
		return false
	}
	s.acked = t.next
	// 累计确认越过恢复点后离开恢复期；恢复期内不增窗，结束后交给 CUBIC。
	if s.recovery != 0 && s.acked > s.recovery {
		s.recovery = 0
	}
	n := 0
	for n < len(s.pending) && s.pending[n].pn < t.next {
		n++
	}
	if n == 0 {
		return true
	}

	// 重传后的累计确认无法区分原包和重传包，不用来测量往返时间。
	last := s.pending[n-1]
	if s.pending[0].retries == 0 && last.retries == 0 && last.pn+1 == t.next {
		if sample := now.Sub(last.sent); sample > 0 {
			s.sampleRTT(sample, now)
		}
	}
	if s.recovery == 0 {
		s.grow(n, now)
	}
	s.paceUpdate()
	for i := 0; i < n; i++ {
		s.pending[i] = sentPacket{}
	}
	s.pending = s.pending[n:]
	return true
}

// grow 按确认的包数增窗：ssthresh 以下慢启动翻倍，之上按 CUBIC 增长。
// 队列延迟（rtt 明显高于 minRTT）出现时停止增窗，让窗口停在瓶颈 BDP 附近。
func (s *sender) grow(n int, now time.Time) {
	if s.queued() {
		if s.window < s.ssthresh {
			s.ssthresh = s.window
		}
		return
	}
	if s.window < s.ssthresh {
		s.window += n
		if s.window > sendWindow {
			s.window = sendWindow
		}
		return
	}
	if s.window >= sendWindow {
		s.cubicCredit = 0
		return
	}
	if s.cubicEpoch.IsZero() || s.wmax < 1 {
		s.wmax, s.cubicEpoch, s.cubicK = float64(s.window), now, 0
	}
	t := now.Sub(s.cubicEpoch).Seconds()
	if t < 0 {
		t = 0
	}
	k := s.cubicK.Seconds()
	dt := t - k
	target := cubicC*dt*dt*dt + s.wmax
	rtt := s.rtt
	if rtt <= 0 {
		rtt = 100 * time.Millisecond
	}
	// TCP 友善区：取 CUBIC 目标与线性估计的较大者，短连线不致长期卡在 Wmax 下。
	if est := s.wmax*lossBeta + 3*(1-lossBeta)/(1+lossBeta)*t/rtt.Seconds(); est > target {
		target = est
	}
	w := float64(s.window)
	if target < w {
		target = w
	}
	s.cubicCredit += (target - w) * float64(n) / w
	if inc := int(s.cubicCredit); inc > 0 {
		s.cubicCredit -= float64(inc)
		s.window += inc
		if s.window > sendWindow {
			s.window = sendWindow
		}
	}
}

// enterRecovery 把丢包当作拥塞信号：记录恢复点、乘性缩窗并重设 CUBIC 周期。
func (s *sender) enterRecovery(now time.Time) {
	w := float64(s.window)
	if w < 1 {
		w = 1
	}
	s.wmax = w
	nw := int(w * lossBeta)
	if nw < minSendWindow {
		nw = minSendWindow
	}
	if nw > s.window {
		nw = s.window
	}
	s.window, s.ssthresh = nw, nw
	s.recovery = s.next - 1
	s.cubicEpoch = now
	s.cubicK = time.Duration(math.Cbrt(s.wmax*(1-lossBeta)/cubicC) * float64(time.Second))
	s.cubicCredit = 0
	s.paceUpdate()
}

// queued 表示量到的往返时间已明显超过最小往返时间：路上有队列在堆积。
func (s *sender) queued() bool {
	if s.minRTT <= 0 {
		return false
	}
	limit := s.minRTT + 12*time.Millisecond
	if j := 2 * s.jitter; s.minRTT+j > limit {
		limit = s.minRTT + j
	}
	return s.rtt > limit
}

// paceUpdate 依窗口与最小往返时间决定每包间隔：把整个窗口（含条带修复的
// 额外封包）摊平在一个最小 RTT 内送出，避免一次把整窗倒进瓶颈队列。
func (s *sender) paceUpdate() {
	if s.minRTT <= 0 {
		s.paceGap = 0
		return
	}
	packets := float64(s.window)
	if s.fec {
		packets *= float64(stripeSize+2) / stripeSize
	}
	if packets < 1 {
		packets = 1
	}
	gap := s.minRTT.Seconds() / packets
	if gap < 20e-6 {
		gap = 20e-6
	}
	s.paceGap = time.Duration(gap * float64(time.Second))
}

// paceWait 回传距离下一包可送出还需等待的时间；paceAccount 为每个送出的封包记账。
// 节奏按绝对时间排程：计时器晚醒造成的小幅落后由连续送出追上，平均速率不漂移。
func (s *sender) paceWait(now time.Time) time.Duration {
	if s.paceGap <= 0 || !s.paceNext.After(now) {
		return 0
	}
	return s.paceNext.Sub(now)
}

func (s *sender) paceAccount(now time.Time) {
	if s.paceGap <= 0 {
		return
	}
	if s.paceNext.IsZero() {
		s.paceNext = now
	}
	// paceNext+paceCredit 早於 now 時，把 paceNext 拉回 now-paceCredit。
	if ceiling := s.paceNext.Add(paceCredit); ceiling.Before(now) {
		s.paceNext = now.Add(-paceCredit)
	}
	s.paceNext = s.paceNext.Add(s.paceGap)
}

func (s *sender) sampleRTT(sample time.Duration, now time.Time) {
	if s.rtt == 0 {
		s.rtt, s.jitter = sample, sample/2
	} else {
		s.jitter = (3*s.jitter + (s.rtt - sample).Abs()) / 4
		s.rtt = (7*s.rtt + sample) / 8
	}
	s.rto = s.rtt + 4*s.jitter
	if s.rto < 100*time.Millisecond {
		s.rto = 100 * time.Millisecond
	}
	if s.rto > 3*time.Second {
		s.rto = 3 * time.Second
	}
	if s.minRTT == 0 || sample < s.minRTT {
		s.minRTT, s.minRTTAt = sample, now
	} else if now.Sub(s.minRTTAt) > minRTTMemory {
		s.minRTT, s.minRTTAt = s.rtt, now
	}
}

func (c *Client) send(f streamFrame) error {
	if c.err != nil {
		return c.err
	}
	err := c.sender.queue(f, c.fec, c.budget, time.Now(), c.emit)
	if err != nil {
		c.fail(err)
	}
	return err
}

func (s *sender) queue(f streamFrame, fec bool, budget int, now time.Time, emit func([]byte) error) error {
	// 拥塞时仍允许存量流关闭或更新额度。携带数据的 FIN 也遵守普通写窗口。
	if s.full() {
		switch f.kind {
		case framePing, frameLimit, frameReset, frameWindows, frameAckFrequency:
		case frameData:
			if !f.fin || len(f.data) != 0 {
				return errSendWindow
			}
		default:
			return errSendWindow
		}
	}
	if len(s.pending) >= sendWindow+controlReserve || s.next-s.floor() >= 1<<15 || s.next >= math.MaxUint64-16 {
		return errSendWindow
	}
	if len(f.data) > budget {
		return errStreamPacket
	}
	s.fec = fec
	if s.lossAt.IsZero() {
		s.lossAt = now
	}
	pn := s.next
	own := appendFrameInts(make([]byte, 0, len(f.data)+48), pn, pn-s.floor())
	if fec {
		if s.first == 0 {
			s.first, s.started = pn, now
		}
		own = appendStreamFrame(own, streamFrame{kind: frameMember, id: uint64(len(s.sources) / 2), offset: pn - s.first})
	}
	own = appendStreamFrame(own, f)
	if len(own) > budget {
		return errStreamPacket
	}
	if err := emit(own); err != nil {
		return err
	}
	s.next++
	if f.kind != frameDatagram {
		s.pending = append(s.pending, sentPacket{pn: pn, own: own, sent: now})
	}
	if fec {
		mid := (len(own) + 1) / 2
		s.sources = append(s.sources, own[:mid], own[mid:])
		if len(s.sources) == 2*stripeSize {
			return s.flush(emit, now, true)
		}
	}
	return nil
}

// flush 送出条带的修复包；full 为 false 是闲置计时器触发的尾条带，
// 大小不定、最可能落在请求或回应的结尾，遗失代价高，一律补上修复。
// 完整的条带只在最近有重传（fecHold 内）时加送修复，干净路径省下固定开销。
func (s *sender) flush(emit func([]byte) error, now time.Time, full bool) error {
	if full && now.Sub(s.lossAt) > fecHold {
		s.sources, s.first = nil, 0
		return nil
	}
	// 种子 0、1 在八个相邻源对上均线性独立，可恢复任一完整成员。
	f := streamFrame{kind: frameRepair, id: s.first, offset: s.next - 1 - s.first, value: uint64(len(s.sources) / 2)}
	for f.seed = 0; f.seed < 2; f.seed++ {
		f.data = streamFEC.encodeRepair(s.sources, f.seed)
		own := appendFrameInts(nil, s.next, s.next-s.floor())
		if err := emit(appendStreamFrame(own, f)); err != nil {
			return err
		}
		s.next++
	}
	s.sources, s.first = nil, 0
	return nil
}

func (c *Client) retry(now time.Time) bool {
	if c.err != nil {
		return false
	}
	ok, err := c.sender.tick(now, c.emit)
	if err != nil {
		c.fail(err)
	}
	return ok
}

func (s *sender) due(p *sentPacket, now time.Time) bool {
	wait := s.rto << p.retries
	if p.retries == 0 && s.settled > p.pn+3 {
		// 缺口后至少三包已过重排期，首次重传可缩短等待，仍为乱序留出时间。
		if early := s.rtt + 2*s.jitter + 20*time.Millisecond; early < wait {
			wait = early
		}
	}
	if wait > 3*time.Second {
		wait = 3 * time.Second
	}
	return now.Sub(p.sent) >= wait
}

// probeWait 是探针发出后等水位线往返一轮的时间。
func (s *sender) probeWait() time.Duration {
	return s.rtt + 2*s.jitter + 25*time.Millisecond
}

// probe 发一个带当前下界的新包。累计确认停在非 pending 的包号上时（丢失的
// 修复包、数据报或探针），对端 next 卡在缺口上不动；这个包让对端 base 越过
// 缺口，累计确认才能继续前进。
func (s *sender) probe(now time.Time, emit func([]byte) error, floor uint64) error {
	s.probeAck, s.probeAt = s.acked, now
	p := appendFrameInts(nil, s.next, s.next-floor)
	if err := emit(append(p, framePing)); err != nil {
		return err
	}
	s.next++
	return nil
}

func (s *sender) tick(now time.Time, emit func([]byte) error) (bool, error) {
	if s.first != 0 && now.Sub(s.started) >= stripeWait {
		if err := s.flush(emit, now, false); err != nil {
			return false, err
		}
	}
	if len(s.pending) == 0 {
		return true, nil
	}
	head := &s.pending[0]
	if s.acked < head.pn {
		// 缺口在非 pending 的包号上：丢的是修复包、数据报或探针，不是队首，
		// 重传队首推不动水位线。立刻发探针，等一个往返；条带刷出前插探针会
		// 打乱条带内的包号，等下一拍 stripeWait 刷出后再发。
		if s.first != 0 {
			return true, nil
		}
		if s.probeAck != s.acked {
			if err := s.probe(now, emit, head.pn); err != nil {
				return false, err
			}
		}
		if now.Sub(s.probeAt) < s.probeWait() {
			return true, nil
		}
	}
	if !s.due(head, now) {
		return true, nil
	}
	if head.retries >= 8 {
		return false, nil
	}
	// 一轮恢复期内只缩窗一次；同一窗口内接连到期的多个丢包不再重复砍半。
	if s.recovery == 0 || s.acked > s.recovery {
		s.enterRecovery(now)
	}
	s.lossAt = now
	// 仅在最早缺口附近补发超时候选。累计 ACK 不前进时不向后扫描，
	// 已补发的候选只有成为队首后才能再次重传。
	n := len(s.pending)
	if n > retryBatch {
		n = retryBatch
	}
	if s.acked < head.pn {
		n = 1
	}
	for i := 0; i < n; i++ {
		p := &s.pending[i]
		if i != 0 && (p.retries != 0 || !s.due(p, now)) {
			continue
		}
		if err := emit(p.own); err != nil {
			return false, err
		}
		p.sent, p.retries = now, p.retries+1
	}
	// 前面的数据报或修复包可能已丢。重发的 own 不能改，用新包通告最新下界。
	if s.acked < head.pn && s.first == 0 {
		if err := s.probe(now, emit, head.pn); err != nil {
			return false, err
		}
	}
	return true, nil
}
