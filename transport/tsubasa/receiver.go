//go:build !no_tsubasa

package tsubasa

import (
	"math"
	"sort"
	"time"
)

const (
	// receiveSpan 是相对水位（floor）最多追踪的包号范围。超出者与丢包同等
	// 对待：不保留、不确认，由发送端重发或重建，不会中断整个连接。
	receiveSpan = 1 << 18
	// receiveStripes 是同时保存修复信息的条带上限。
	receiveStripes = 1 << 12
	// receiveBytes 是未完整条带可占用的字节上限：接收窗口的两倍，加上包内
	// 其他内容的余量。超过时丢弃新到的成员包（不确认），直到最老的条带完整。
	receiveBytes = 2*connWindow + 4<<20
	// receiveStripeSpan / receiveStripePackets 与发送端的 maxStripeSpan /
	// stripeMax 对应。
	receiveStripeSpan    = 1024
	receiveStripePackets = 256
	// reportStripes 是一份报告最多列出的条带数（发送端同样只读这么多）。
	reportStripes = 32
	// arrivalSpan / lateSpan 用于估计乱序到达的迟到时间。
	arrivalSpan = 4096
	lateSpan    = 512
	// maxRecoverFails 是同一组修复方程线性相关时，加入新修复符号后重试的
	// 次数上限。
	maxRecoverFails = 4
)

type receiver struct {
	largest, settled, floor, next uint64
	seen                          map[uint64]bool // 已到达或已重建、且不低于 floor 的包号
	stripes                       []*receiveStripe
	buffered                      int // 条带保留的成员与修复字节总数
	held                          int // 其中成员包的字节数（受 receiveBytes 限制）

	// 到达顺序的估计：largest 为真实到达（不含重建）的最大包号，
	// settled 为不再等待乱序的界线。
	topAt         time.Time
	tops          []topMark
	past          int
	below         uint64
	late, lateWas time.Duration
	lateIn        int
	paths         []*arrivalOrder
}

type topMark struct {
	n  uint64
	at time.Time
}

// arrivalOrder 记一条路径上的到达顺序。
type arrivalOrder struct {
	top           uint64
	topAt         time.Time
	below         uint64
	tops          []topMark
	past          int
	late, lateWas time.Duration
	lateIn        int
}

type receiveStripe struct {
	stripeStatus
	last     uint64 // 已知 k 时为 first+span
	k, width int
	members  map[int]receiveMember
	codes    map[uint32][]byte
	buffered int // 成员与修复符号共占的字节数
	held     int // 其中成员包占的字节数
	fails    int // 重建失败（修复方程线性相关）的次数
}

// receiveMember 是留给重建用的成员包：数据与它自己的包号（用来在 k 已知
// 后剔除不属于条带跨度的帧）。
type receiveMember struct {
	pn   uint64
	data []byte
}

// report 生成回执。trip 为到对端的往返估计：多条路径同时有到达时，
// 较慢路径上的包最多再等一个往返。
func (r *receiver) report(now time.Time, trip time.Duration) *ackReport {
	r.settle(now, trip)
	next, settled := r.next, r.settled
	if next == 0 {
		next = 1
	}
	if top := r.largest + 1; next > top {
		next = top
	}
	if settled == 0 {
		settled = 1
	}
	a := &ackReport{largest: r.largest, settled: settled, next: next}
	n := len(r.stripes)
	if n > reportStripes {
		n, a.more = reportStripes, true
	}
	a.stripes = make([]stripeStatus, n)
	for i := range a.stripes {
		a.stripes[i] = r.stripes[i].stripeStatus
	}
	return a
}

// arrive 记下一个真实到达的包号，并按乱序迟到时间推进 settled。
func (r *receiver) arrive(path byte, pn uint64, now time.Time) {
	if r.settled == 0 {
		r.settled = 1
	}
	if pn >= r.settled && pn-r.settled >= 4*arrivalSpan {
		// 超前太多：只为超出部分保留尚未决定是否丢失的区间。
		r.settleTo(pn - arrivalSpan)
	}
	r.came(pn, now)
	for int(path) >= len(r.paths) {
		r.paths = append(r.paths, nil)
	}
	o := r.paths[path]
	if o == nil {
		o = &arrivalOrder{}
		r.paths[path] = o
	}
	o.came(pn, now)
	r.settleTo(r.below)
}

func (r *receiver) came(pn uint64, now time.Time) {
	if r.lateIn++; r.lateIn >= lateSpan {
		r.lateWas, r.late, r.lateIn = r.late, 0, 0
	}
	if pn > r.largest || r.topAt.IsZero() {
		r.largest, r.topAt = pn, now
		r.tops = append(r.tops, topMark{pn, now})
		if len(r.tops) >= 2*arrivalSpan {
			r.dropPast()
		}
		return
	}
	// 乱序：迟到时间为自更大的包到达以来的时长。
	i := sort.Search(len(r.tops), func(i int) bool { return r.tops[i].n > pn })
	if i < len(r.tops) {
		if d := now.Sub(r.tops[i].at); d > r.late {
			r.late = d
		}
	}
}

// dropPast 丢掉最早的一半 tops，只保留最近 arrivalSpan 个左右。
func (r *receiver) dropPast() {
	drop := len(r.tops) - arrivalSpan
	r.pastTo(r.tops[drop-1].n + 1)
	r.past -= drop
	r.tops = append(r.tops[:0], r.tops[drop:]...)
}

func (r *receiver) pastTo(w uint64) {
	r.below = max(r.below, w)
	for r.past < len(r.tops) && r.tops[r.past].n < r.below {
		r.past++
	}
}

// pass 把已到期的最大包号之前的部分记为不再等待。
func (r *receiver) pass(now time.Time, wait time.Duration) {
	before := now.Add(-wait)
	i := r.past
	for i < len(r.tops) && !r.tops[i].at.After(before) {
		i++
	}
	if i > r.past {
		r.pastTo(r.tops[i-1].n + 1)
	}
}

// settle 按乱序迟到时间与往返时间推进 settled。
func (r *receiver) settle(now time.Time, trip time.Duration) {
	in, all := 0, ^uint64(0)
	for _, o := range r.paths {
		if o == nil {
			continue
		}
		o.pass(now, o.lateness())
		if now.Sub(o.topAt) < trip {
			in, all = in+1, min(all, o.below)
		}
	}
	wait := r.lateness()
	if in > 1 {
		wait = max(wait, trip)
		r.pastTo(all)
	}
	r.pass(now, wait)
	r.settleTo(r.below)
}

// settleTick 在报告之外按当前时间推进乱序等待：没有新包到达时，等待期
// 到期的标记也要按时判给 settled。只在 settled 越过尚未到达的包号（对端
// 等待的缺口被判丢）时返回 true；只越过已到达的包号时 next 与条带报告
// 已经说明，不必单独发一份报告。
func (r *receiver) settleTick(now time.Time, trip time.Duration) bool {
	if r.settled == 0 {
		return false
	}
	before := r.settled
	r.settle(now, trip)
	if r.settled <= before {
		return false
	}
	for pn := before; pn < r.settled; pn++ {
		if !r.got(pn) {
			return true
		}
	}
	return false
}

func (r *receiver) lateness() time.Duration { return max(r.late, r.lateWas) }

func (r *receiver) settleTo(w uint64) {
	if r.settled == 0 {
		r.settled = 1
	}
	if w <= r.settled {
		return
	}
	r.settled = w
}

func (o *arrivalOrder) lateness() time.Duration { return max(o.late, o.lateWas) }

func (o *arrivalOrder) came(pn uint64, now time.Time) {
	if o.lateIn++; o.lateIn >= lateSpan {
		o.lateWas, o.late, o.lateIn = o.late, 0, 0
	}
	if pn > o.top || o.topAt.IsZero() {
		o.top, o.topAt = pn, now
		o.tops = append(o.tops, topMark{pn, now})
		if len(o.tops) >= 2*arrivalSpan {
			drop := len(o.tops) - arrivalSpan
			o.pastTo(o.tops[drop-1].n + 1)
			o.past -= drop
			o.tops = append(o.tops[:0], o.tops[drop:]...)
		}
		return
	}
	i := sort.Search(len(o.tops), func(i int) bool { return o.tops[i].n > pn })
	if i < len(o.tops) {
		if d := now.Sub(o.tops[i].at); d > o.late {
			o.late = d
		}
	}
}

func (o *arrivalOrder) pass(now time.Time, wait time.Duration) {
	before := now.Add(-wait)
	i := o.past
	for i < len(o.tops) && !o.tops[i].at.After(before) {
		i++
	}
	if i > o.past {
		o.pastTo(o.tops[i-1].n + 1)
	}
}

func (o *arrivalOrder) pastTo(w uint64) {
	o.below = max(o.below, w)
	for o.past < len(o.tops) && o.tops[o.past].n < o.below {
		o.past++
	}
}

// got 说明包号是否已到达、已重建或已在水位之下。
func (r *receiver) got(pn uint64) bool { return pn < r.next || r.seen[pn] }

// advance 采纳对端水位 pn-back：以下的数据包都已处理完，可以丢弃。
func (r *receiver) advance(w uint64) {
	if w <= r.floor {
		return
	}
	r.floor = w
	for len(r.stripes) != 0 && r.stripes[0].first < w {
		r.buffered -= r.stripes[0].buffered
		r.held -= r.stripes[0].held
		r.stripes[0] = nil
		r.stripes = r.stripes[1:]
	}
	if r.next < w {
		// 水位之前的包视同到齐；高于水位的已到包号不受影响。
		for pn := range r.seen {
			if pn < w {
				delete(r.seen, pn)
			}
		}
		r.next = w
	}
	r.advanceNext()
}

func (r *receiver) advanceNext() {
	for r.seen[r.next] {
		delete(r.seen, r.next)
		r.next++
	}
	r.pruneWhole()
}

// pruneWhole 丢弃已完整且全部包号都在 next 之前的条带：next 本身已经向
// 对端表明它们完整，不必再占报告的位置。
func (r *receiver) pruneWhole() {
	out := r.stripes[:0]
	for _, s := range r.stripes {
		if s.whole && s.last < r.next {
			continue
		}
		out = append(out, s)
	}
	for i := len(out); i < len(r.stripes); i++ {
		r.stripes[i] = nil
	}
	r.stripes = out
}

// findStripe 返回 first 对应的条带下标，或应插入的位置。
func (r *receiver) findStripe(first uint64) (int, bool) {
	i := sort.Search(len(r.stripes), func(i int) bool { return r.stripes[i].first >= first })
	return i, i < len(r.stripes) && r.stripes[i].first == first
}

func (r *receiver) setOf(first uint64) *receiveStripe {
	i, ok := r.findStripe(first)
	if ok {
		return r.stripes[i]
	}
	r.stripes = append(r.stripes, nil)
	copy(r.stripes[i+1:], r.stripes[i:])
	r.stripes[i] = &receiveStripe{stripeStatus: stripeStatus{first: first}}
	return r.stripes[i]
}

// setFits 判断起始于 first、末号为 last 的条带能否接收：超出水位可追踪
// 范围的、或条带已满且不比最老的条带更靠前的，都按丢包处理。
func (r *receiver) setFits(first, last uint64) bool {
	if last < first || last-first >= receiveStripeSpan || last >= r.floor+receiveSpan {
		return false
	}
	if _, ok := r.findStripe(first); ok {
		return true
	}
	return len(r.stripes) < receiveStripes || first < r.stripes[0].first
}

// memberFrame 从包中找出成员帧：起始条带 first 与条带内下标。
func memberFrame(pn uint64, frames []streamFrame, own []byte) (first uint64, index int, ok bool) {
	if len(own) == 0 || len(own) > 2*0xffff {
		return 0, 0, false
	}
	for _, f := range frames {
		if f.kind == frameMember && f.offset < receiveStripeSpan && f.offset < pn && f.id < receiveStripePackets {
			return pn - f.offset, int(f.id), true
		}
	}
	return 0, 0, false
}

// repairFrameOf 返回包内最后一个修复帧（与上游检查的对象一致）。
func repairFrameOf(frames []streamFrame) (streamFrame, bool) {
	var last streamFrame
	found := false
	for _, f := range frames {
		if f.kind == frameRepair {
			last, found = f, true
		}
	}
	return last, found
}

func (r *receiver) accept(path byte, pn, back uint64, frames []streamFrame, own []byte, now time.Time, deliver func(streamFrame)) {
	if r.next == 0 {
		r.next, r.floor, r.settled = 1, 1, 1
		r.seen = make(map[uint64]bool)
	}
	if pn == 0 || pn == math.MaxUint64 || back > pn {
		return
	}
	r.advance(pn - back)
	if r.got(pn) {
		return
	}
	beyond := pn-r.floor >= receiveSpan
	first, index, isMember := memberFrame(pn, frames, own)
	if isMember {
		if beyond || r.held > receiveBytes || !r.setFits(first, pn) {
			return
		}
	} else if f, ok := repairFrameOf(frames); ok {
		// 修复符号由它所属的条带判定能否保留，与载体的包号无关（与上游一致）：
		// 超出可追踪范围的修复包照收，否则水位卡住时老条带永远补不齐。
		if !r.setFits(f.id, f.id+f.offset) {
			return
		}
	} else if beyond {
		return // 超出可追踪范围：不保留也不确认，由发送端修复
	}
	if !beyond {
		r.seen[pn] = true
	}
	r.arrive(path, pn, now)
	r.advanceNext()
	var s *receiveStripe
	if isMember {
		s = r.setOf(first)
		if s.whole {
			s = nil
		} else {
			r.addMember(s, pn, index, own)
		}
	}
	for _, f := range frames {
		// first 在载体包号之上的修复帧是坏帧：保留会让条带排到 largest 之前，
		// 使之后每份报告都被对端拒绝。
		if f.kind == frameRepair && f.id <= pn {
			r.onRepair(f, now, deliver)
		}
	}
	deliverFrames(frames, deliver)
	if s != nil && !s.whole {
		r.setTry(s, now, deliver)
	}
}

func deliverFrames(frames []streamFrame, deliver func(streamFrame)) {
	for _, f := range frames {
		if f.kind != frameMember && f.kind != frameRepair {
			deliver(f)
		}
	}
}

// addMember 保存一个成员包，供重建使用。与已知条带不一致的帧被忽略。
func (r *receiver) addMember(s *receiveStripe, pn uint64, index int, own []byte) {
	if _, ok := s.members[index]; ok {
		return
	}
	if s.k != 0 && (index >= s.k || pn > s.last || (len(own)+1)/2+2 > s.width) {
		return
	}
	if s.members == nil {
		s.members = make(map[int]receiveMember)
	}
	s.members[index] = receiveMember{pn: pn, data: own}
	s.packets++
	s.buffered += len(own)
	s.held += len(own)
	r.buffered += len(own)
	r.held += len(own)
}

// onRepair 处理一个修复符号。不合规、与条带不符或超出上限的修复被忽略。
func (r *receiver) onRepair(f streamFrame, now time.Time, deliver func(streamFrame)) {
	first, span, k := f.id, f.offset, int(f.value)
	if first == 0 || first < r.floor || k < 1 || k > receiveStripePackets || span >= receiveStripeSpan ||
		uint64(k) > span+1 || len(f.data) < 2 || len(f.data) > 0xffff+2 || first+span < first {
		return
	}
	if !r.setFits(first, first+span) {
		return
	}
	i, ok := r.findStripe(first)
	if !ok {
		if first < r.next {
			return // 条带已完整并被裁剪：next 已告知对端
		}
		r.stripes = append(r.stripes, nil)
		copy(r.stripes[i+1:], r.stripes[i:])
		r.stripes[i] = &receiveStripe{stripeStatus: stripeStatus{first: first}}
	}
	s := r.stripes[i]
	if s.whole {
		return
	}
	if s.k == 0 {
		r.learnStripe(s, k, first+span, len(f.data))
	} else if k != s.k || first+span != s.last || len(f.data) != s.width {
		return
	}
	if _, dup := s.codes[f.seed]; dup {
		return
	}
	if len(s.codes) >= 2*s.k+8 {
		return
	}
	if s.codes == nil {
		s.codes = make(map[uint32][]byte)
	}
	// f.data 指向 handle 为该包单独复制的缓冲，本包不再被其他处引用。
	s.codes[f.seed] = f.data
	s.repairs = len(s.codes)
	s.buffered += len(f.data)
	r.buffered += len(f.data)
	r.setTry(s, now, deliver)
}

// learnStripe 由第一个修复符号确定条带的 k、跨度与符号宽度，并丢弃与
// 之不符的现有成员，免得它们妨碍重建。
func (r *receiver) learnStripe(s *receiveStripe, k int, last uint64, width int) {
	s.k, s.last, s.width = k, last, width
	for i, m := range s.members {
		// 首个修复到来前收到的成员帧只凭 (first, index) 关联；包号在条带
		// 跨度外或下标的帧不属于它，留着会被当成已有成员误报完整。
		if i >= s.k || m.pn > s.last || (len(m.data)+1)/2+2 > s.width {
			delete(s.members, i)
			s.packets--
			s.buffered -= len(m.data)
			s.held -= len(m.data)
			r.buffered -= len(m.data)
			r.held -= len(m.data)
		}
	}
	if s.members == nil {
		s.members = make(map[int]receiveMember)
	}
}

// setTry 在修复符号足够时尝试重建缺失的成员。
func (r *receiver) setTry(s *receiveStripe, now time.Time, deliver func(streamFrame)) {
	if s.k == 0 || s.whole {
		return
	}
	missing := s.k - s.packets
	if missing <= 0 {
		r.wholeStripe(s)
		return
	}
	if len(s.codes) < 2*missing || s.fails >= maxRecoverFails {
		return
	}
	if !r.recover(s, missing, deliver) {
		// 修复方程线性相关（随机矩阵在恰好 2*missing 个方程时偶有发生）：
		// 等下一个修复符号再试，次数有限，免得反复消元占满 CPU。
		s.fails++
		return
	}
	r.wholeStripe(s)
}

func (r *receiver) wholeStripe(s *receiveStripe) {
	if s.whole {
		return
	}
	s.whole, s.packets = true, s.k
	r.buffered -= s.buffered
	r.held -= s.held
	s.buffered, s.held, s.members, s.codes = 0, 0, nil, nil
}

// recover 用修复符号重建缺失的成员并交付其帧。修复符号线性相关时返回
// false，等更多修复到达再试；重建出的包不合规时只丢弃该包。
func (r *receiver) recover(s *receiveStripe, missing int, deliver func(streamFrame)) bool {
	var missingIdx []int
	sources := make([][]byte, 2*s.k)
	for i, m := range s.members {
		if i >= s.k {
			continue
		}
		mid := (len(m.data) + 1) / 2
		sources[2*i], sources[2*i+1] = m.data[:mid], m.data[mid:]
	}
	for i := 0; i < s.k; i++ {
		if _, ok := s.members[i]; !ok {
			missingIdx = append(missingIdx, i)
		}
	}
	if len(missingIdx) != missing || !streamFEC.recoverSources(sources, s.codes) {
		return false
	}
	first, last := s.first, s.last
	r.wholeStripe(s)
	for _, i := range missingIdx {
		left, right := sources[2*i], sources[2*i+1]
		if len(left) < len(right) || len(left) > len(right)+1 {
			continue
		}
		raw := make([]byte, len(left)+len(right))
		copy(raw, left)
		copy(raw[len(left):], right)
		pn, _, frames, own, err := parseStreamPacket(raw)
		if err != nil || len(own) != len(raw) || pn < first || pn > last {
			continue
		}
		// 重建的 own 不带报告，也不能再发起递归修复；不合规的重建包只丢弃。
		if r.got(pn) {
			continue
		}
		r.seen[pn] = true
		r.advanceNext()
		deliverFrames(frames, deliver)
	}
	return true
}
