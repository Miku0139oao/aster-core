//go:build !no_tsubasa

package tsubasa

import (
	"math"
	"slices"
	"time"
)

const (
	// 接收端只在距 floor（對端已確認的水位）receiveSpan 個包號內保留狀態；
	// 更遠的封包不進 seen、也不寫進回執，對端自然會從缺口重建它們。
	receiveSpan = 1 << 18
	// 同時記錄未完整條帶的數量上限。
	receiveStripes = 1 << 12
	// receiveSlack 是 receiveBytes 的固定餘裕。
	receiveSlack = 4 << 20
	// receiveBytes 是 r.held 的上限，accept 在納入成員封包前以它擋下超額
	// 封包；r.buffered 另計修復符號位元組，不受這個值限制。
	receiveBytes = 2*connWindow + receiveSlack
	// repairBudget 是所有條帶合計可保留的修復符號位元組。最舊的未完成條帶
	// 不受此限，否則成員額度也用完時，接收端會無法前進。
	repairBudget = receiveBytes / 2
	// 單一條帶的包號跨度與成員數上限，發送端用同一組數值。
	receiveStripeSpan    = 1024
	receiveStripePackets = 256
	// 一份回執最多列出 reportStripes 筆條帶摘要。
	reportStripes = 32
	// 新高到達紀錄最多保留 peakMemory 筆。
	peakMemory = 4096
	// 亂序延遲每 lagWindow 次抵達輪替一次取樣視窗。
	lagWindow = 512
	// 重建方程組線性相依時，最多重試 maxRecoverFails 次。
	maxRecoverFails = 4
)

type receiver struct {
	largest, settled, floor, next uint64
	seen                          map[uint64]bool // accept 或修復還原寫入、位於 floor 以上的包號
	stripes                       []*receiveStripe
	buffered                      int            // 條帶保留的成員與修復符號位元組總數
	held                          int            // 其中屬於成員封包的位元組數
	repairHeld                    int            // 所有條帶保留的修復符號位元組，受 repairBudget 限制
	oldest                        *receiveStripe // 最舊的未完成條帶，沒有時為 nil

	allClocks arrivalClock           // 不分路徑的整體到達時序
	clocks    map[byte]*arrivalClock // 各路徑的到達時序，首次收到該路徑才建立
}

// arrivalRecord 是 history/pending 的一筆：number 為當時的最大包號，when 為
// 其抵達時刻。
type arrivalRecord struct {
	number uint64
	when   time.Time
}

// arrivalClock 觀察封包抵達的時序，估計亂序封包可能晚到多久，以及哪些
// 包號已經等得夠久而可以放棄等待（write-off 水位 release）。
//
// history 保存最近的新高紀錄，供遲到查詢比對；pending 是其中還沒被
// write-off 的部分，依包號與時間遞增。兩者分開維護：write-off 只裁
// pending 的前端，不影響 history 的查詢。
type arrivalClock struct {
	history []arrivalRecord
	pending []arrivalRecord

	release uint64    // 小於它的包號都已 write-off
	maxSeen uint64    // 至今收到過的最大包號
	maxAt   time.Time // maxSeen 抵達的時刻
	windows [2]time.Duration
	slot    uint8 // 目前寫入 windows 的哪一格
	arrived int   // 目前視窗已觀察的抵達次數
}

// wait 回傳目前的等待時間估計：取兩個輪替視窗中較大的遲到量。
func (c *arrivalClock) wait() time.Duration {
	if c.windows[0] >= c.windows[1] {
		return c.windows[0]
	}
	return c.windows[1]
}

// forgetBelow 把 write-off 水位提高到 w（只升不降），並從 pending 移除
// 所有低於 w 的紀錄。
func (c *arrivalClock) forgetBelow(w uint64) {
	if w <= c.release {
		return
	}
	c.release = w
	first, _ := slices.BinarySearchFunc(c.pending, w, func(rec arrivalRecord, target uint64) int {
		if rec.number < target {
			return -1
		}
		if rec.number > target {
			return 1
		}
		return 0
	})
	c.pending = c.pending[first:]
}

// note 記錄一次抵達。若包號 pn 沒有刷新最高紀錄，就在 history 中找出
// 第一個包號大於它的紀錄：兩者的抵達時刻差就是這次亂序的遲到量，計入
// 目前取樣視窗。
func (c *arrivalClock) note(pn uint64, at time.Time) {
	c.arrived++
	if c.arrived == lagWindow {
		c.arrived = 0
		c.slot ^= 1
		c.windows[c.slot] = 0
	}
	if c.maxAt.IsZero() || pn > c.maxSeen {
		c.maxSeen, c.maxAt = pn, at
		rec := arrivalRecord{number: pn, when: at}
		c.history = append(c.history, rec)
		c.pending = append(c.pending, rec)
		if len(c.history) == 2*peakMemory {
			// 只保留最近 peakMemory 筆；被丟棄的前半段都是較小的包號，
			// 對應的 write-off 一起提高。
			old := c.history[:peakMemory]
			c.forgetBelow(old[peakMemory-1].number + 1)
			c.history = append([]arrivalRecord(nil), c.history[peakMemory:]...)
		}
		return
	}
	pos, exact := slices.BinarySearchFunc(c.history, pn, func(rec arrivalRecord, target uint64) int {
		if rec.number < target {
			return -1
		}
		if rec.number > target {
			return 1
		}
		return 0
	})
	if exact {
		pos++
	}
	if pos == len(c.history) {
		return
	}
	if late := at.Sub(c.history[pos].when); late > c.windows[c.slot] {
		c.windows[c.slot] = late
	}
}

// releaseExpired 放行 pending 中在 now-wait 之前（含）抵達的所有新高紀錄：
// 若共有 n 筆，write-off 水位推到第 n 筆的包號加一。
func (c *arrivalClock) releaseExpired(now time.Time, wait time.Duration) {
	cutoff := now.Add(-wait)
	lo, hi := 0, len(c.pending)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if c.pending[mid].when.After(cutoff) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if lo == 0 {
		return
	}
	c.forgetBelow(c.pending[lo-1].number + 1)
}

type receiveStripe struct {
	stripeSummary
	last     uint64 // 形狀確定後為 first+span
	sources  int    // 條帶來源封包數 k
	symWidth int    // 修復符號的位元組長度
	kept     map[int]receiveMember
	repairs  map[uint32][]byte
	bytes    int // 本條帶保留的成員與修復符號位元組
	held     int // 其中成員封包的位元組
	fails    int // 重建時方程組線性相依的次數
}

// receiveMember 是留存下來供重建的成員封包副本：連同它自己的包號一起
// 保存，形狀確定後可據以剔除不屬於本條帶的成員。
type receiveMember struct {
	pn   uint64
	data []byte
}

// report 包裝一份回執：先呼叫 settle(now, trip)，再抄出 largest、settled、
// next 與前 reportStripes 個條帶摘要。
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
	a.stripes = make([]stripeSummary, n)
	for i := range a.stripes {
		a.stripes[i] = r.stripes[i].stripeSummary
	}
	return a
}

// arrive 登記一個確實收到的封包：更新整體與該路徑的到達時序，並把
// settled 推進到整體 write-off 水位。
func (r *receiver) arrive(path byte, pn uint64, now time.Time) {
	if r.settled == 0 {
		r.settled = 1
	}
	r.jumpAhead(pn)
	r.allClocks.note(pn, now)
	if pn > r.largest {
		r.largest = pn
	}
	if r.clocks == nil {
		r.clocks = make(map[byte]*arrivalClock)
	}
	c := r.clocks[path]
	if c == nil {
		c = new(arrivalClock)
		r.clocks[path] = c
	}
	c.note(pn, now)
	r.settleTo(r.allClocks.release)
}

// jumpAhead 處理遠超 settled 的包號：差距達 4 個紀錄視窗時，只留最後
// peakMemory 個包號等待亂序判定，其餘一併 write-off。
func (r *receiver) jumpAhead(pn uint64) {
	if pn < r.settled {
		return
	}
	if ahead := pn - r.settled; ahead >= 4*peakMemory {
		r.settleTo(pn - peakMemory)
	}
}

// settle 先對 r.clocks 每個時鐘呼叫 releaseExpired(now, c.wait())，再統計
// maxAt 距 now 不到 trip 的時鐘：這類時鐘超過一個時，wait 至少取 trip，
// 並以它們 release 的最小值呼叫 allClocks.forgetBelow。最後對 allClocks
// 呼叫 releaseExpired(now, wait)，把 settled 推到 allClocks.release。
func (r *receiver) settle(now time.Time, trip time.Duration) {
	recent := 0
	var common uint64
	for _, c := range r.clocks {
		if c == nil {
			continue
		}
		c.releaseExpired(now, c.wait())
		if now.Sub(c.maxAt) >= trip {
			continue
		}
		if recent == 0 || c.release < common {
			common = c.release
		}
		recent++
	}
	wait := r.allClocks.wait()
	if recent > 1 {
		if trip > wait {
			wait = trip
		}
		r.allClocks.forgetBelow(common)
	}
	r.allClocks.releaseExpired(now, wait)
	r.settleTo(r.allClocks.release)
}

// settleTick 供計時器週期呼叫：記下 before=r.settled，跑一次 settle，再掃
// [before, r.settled) 看有沒有 r.got 為假、即不在 seen 也不低於 next 的號碼；
// 有就回傳 true 讓呼叫端補送回執，只有已達號碼時回傳 false。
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

func (r *receiver) settleTo(w uint64) {
	if r.settled == 0 {
		r.settled = 1
	}
	if w <= r.settled {
		return
	}
	r.settled = w
}

// got 回報 pn 是否小於 r.next，或在 r.seen 中（重建成功的封包也會寫入 seen）。
func (r *receiver) got(pn uint64) bool { return pn < r.next || r.seen[pn] }

// advance 把 floor 提到 w，移除 first<w 的條帶與 seen 中 <w 的號碼，並在
// next<w 時把 next 設為 w，最後呼叫 advanceNext。
func (r *receiver) advance(w uint64) {
	if w <= r.floor {
		return
	}
	r.floor = w
	for len(r.stripes) != 0 && r.stripes[0].first < w {
		r.buffered -= r.stripes[0].bytes
		r.held -= r.stripes[0].held
		r.repairHeld -= r.stripes[0].repairBytes()
		r.stripes[0] = nil
		r.stripes = r.stripes[1:]
	}
	if r.oldest != nil && r.oldest.first < w {
		r.findOldest()
	}
	if r.next < w {
		// 只刪 seen 中 <w 的項目，並讓 next 至少等於 w。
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
	prev := r.next
	for r.seen[r.next] {
		delete(r.seen, r.next)
		r.next++
	}
	if r.next != prev {
		r.pruneWhole()
	}
}

// pruneWhole 移除已完整、且末號低於 next 的條帶：next 本身已向對端表示
// 這些條帶齊全，不必再佔回執的欄位。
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

// locateStripe 在 r.stripes 上以 slices.BinarySearchFunc 找 first；第二個
// 回傳值表示是否命中，未命中時第一個值是插入點。
func (r *receiver) locateStripe(first uint64) (int, bool) {
	return slices.BinarySearchFunc(r.stripes, first, func(s *receiveStripe, target uint64) int {
		if s.first < target {
			return -1
		}
		if s.first > target {
			return 1
		}
		return 0
	})
}

// insertStripe 在 at 插入一個起始於 first 的新條帶並回傳它。新條帶比 oldest
// 更舊時由它接手：原本的 oldest 不再有額度豁免，合計超過預算就捨棄它的修復
// 符號。其他條帶本來就在預算內，所以只需要處理這一條。
//
// 條帶數超過 receiveStripes 時淘汰最新的一條：已收的成員仍在 seen 中，只失去
// 重建能力。stripeAllowed 保證此時新條帶必定不是最新的那條。
func (r *receiver) insertStripe(at int, first uint64) *receiveStripe {
	s := &receiveStripe{stripeSummary: stripeSummary{first: first}}
	r.stripes = slices.Insert(r.stripes, at, s)
	if prev := r.oldest; prev == nil || first < prev.first {
		r.oldest = s
		if prev != nil && r.repairHeld > repairBudget {
			r.dropRepairs(prev)
		}
	}
	if n := len(r.stripes) - 1; n >= receiveStripes {
		// accept 可能還持有這條條帶，markWhole 歸還位元組並讓它不再被重建。
		r.markWhole(r.stripes[n])
		r.stripes[n] = nil
		r.stripes = r.stripes[:n]
	}
	return s
}

// findOldest 重新找出最舊的未完成條帶，只在原本那條完成或移除時需要。
func (r *receiver) findOldest() {
	r.oldest = nil
	for _, s := range r.stripes {
		if !s.whole {
			r.oldest = s
			return
		}
	}
}

// repairBytes 是本條帶保留的修復符號位元組。
func (s *receiveStripe) repairBytes() int { return s.bytes - s.held }

// dropRepairs 捨棄條帶的修復符號，保留成員與已確定的形狀。
func (r *receiver) dropRepairs(s *receiveStripe) {
	n := s.repairBytes()
	s.bytes -= n
	r.buffered -= n
	r.repairHeld -= n
	s.repairs, s.parity = nil, 0
}

// repairNeed 回傳收下 f 要增加的位元組數，會被忽略的修復幀為 0；oldest 表示
// f 屬於最舊的未完成條帶，或會建立比它更舊的條帶。
func (r *receiver) repairNeed(f streamFrame) (need int, oldest bool) {
	shape, ok := repairShapeOf(f)
	if !ok || shape.first < r.floor || !r.stripeAllowed(shape.first, shape.last) {
		return 0, false
	}
	at, found := r.locateStripe(shape.first)
	if !found {
		if shape.first < r.next {
			return 0, false
		}
		return len(f.data), r.oldest == nil || shape.first < r.oldest.first
	}
	s := r.stripes[at]
	if s.whole || len(s.repairs) >= 2*shape.sources+8 {
		return 0, false
	}
	if s.sources != 0 && (s.sources != shape.sources || s.last != shape.last || s.symWidth != shape.width) {
		return 0, false
	}
	if _, dup := s.repairs[f.seed]; dup {
		return 0, false
	}
	return len(f.data), s == r.oldest
}

// repairsFit 判斷封包 pn 的修復幀能否收下。預算內只需加總長度；超過時，
// 帶有最舊未完成條帶修復符號的封包仍放行，其餘只計入真的會保留的位元組。
func (r *receiver) repairsFit(pn uint64, frames []streamFrame) bool {
	size := 0
	for i := range frames {
		if frames[i].kind == frameRepair && frames[i].id <= pn {
			size += len(frames[i].data)
		}
	}
	if size == 0 || r.repairHeld+size <= repairBudget {
		return true
	}
	size = 0
	for i := range frames {
		if frames[i].kind != frameRepair || frames[i].id > pn {
			continue
		}
		need, oldest := r.repairNeed(frames[i])
		if oldest {
			return true
		}
		size += need
	}
	return size == 0 || r.repairHeld+size <= repairBudget
}

func (r *receiver) setOf(first uint64) *receiveStripe {
	at, found := r.locateStripe(first)
	if !found {
		return r.insertStripe(at, first)
	}
	return r.stripes[at]
}

// stripeAllowed 依序檢查：first>last 或跨度 >=receiveStripeSpan 拒絕；
// last>=floor+receiveSpan 拒絕；已有同 first 條帶則接受；未滿
// receiveStripes 時接受；滿了只接受比最新條帶更舊的，由 insertStripe 淘汰
// 最新的一條，否則補缺口的重傳進不來，next 無法前進，表也永遠清不空。
func (r *receiver) stripeAllowed(first, last uint64) bool {
	if first > last || last-first >= receiveStripeSpan {
		return false
	}
	if last >= r.floor+receiveSpan {
		return false
	}
	at, found := r.locateStripe(first)
	return found || len(r.stripes) < receiveStripes || at < len(r.stripes)
}

// memberFrame 掃描幀列表中的成員幀，回傳其條帶起點與成員下標。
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

// repairFrameOf 取封包裡最靠後的一個修復幀；同時出現多個時只認最後一個。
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
		if beyond || r.held > receiveBytes || !r.stripeAllowed(first, pn) {
			return
		}
	} else if f, ok := repairFrameOf(frames); ok {
		// 修復幀分支只檢查 stripeAllowed(f.id, f.id+f.offset)，不看 pn。
		if !r.stripeAllowed(f.id, f.id+f.offset) {
			return
		}
	} else if beyond {
		return // 範圍外的封包不保留也不確認，交給發送端處理
	}
	if !r.repairsFit(pn, frames) {
		return // 必須在寫入 seen 之前判斷，才等同沒收到、不會被確認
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
		// 條帶起點比載體包號還大的修復幀是壞幀：若收下，條帶會排在
		// largest 前面，之後每份回執都會被對端拒收。
		if f.kind == frameRepair && f.id <= pn {
			r.takeRepair(f, deliver)
		}
	}
	deliverFrames(frames, deliver)
	if s != nil && !s.whole {
		r.tryRebuild(s, deliver)
	}
}

func deliverFrames(frames []streamFrame, deliver func(streamFrame)) {
	for _, f := range frames {
		if f.kind != frameMember && f.kind != frameRepair {
			deliver(f)
		}
	}
}

// addMember 留成員封包的位元組供重建；重複下標或形狀不符者忽略。
func (r *receiver) addMember(s *receiveStripe, pn uint64, index int, own []byte) {
	if _, dup := s.kept[index]; dup {
		return
	}
	if s.sources != 0 && !s.memberFits(index, pn, len(own)) {
		return
	}
	if s.kept == nil {
		s.kept = make(map[int]receiveMember)
	}
	s.kept[index] = receiveMember{pn: pn, data: own}
	s.received++
	s.bytes += len(own)
	s.held += len(own)
	r.buffered += len(own)
	r.held += len(own)
}

// memberFits 判斷下標 index、包號 pn、長度 size 的成員封包是否符合條帶
// 已知的形狀：下標不超過來源數、包號不超過條帶末號、長度不超過單一符號
// 能容納的範圍。
func (s *receiveStripe) memberFits(index int, pn uint64, size int) bool {
	if index >= s.sources || pn > s.last {
		return false
	}
	return (size+1)/2+2 <= s.symWidth
}

// repairShape 是修復符號描述的條帶形狀。
type repairShape struct {
	first          uint64
	last           uint64
	sources, width int
}

// repairShapeOf 解析修復幀頭並檢查數值範圍。修復幀的 id、offset、value
// 分別給出條帶起點、跨度與來源封包數。
func repairShapeOf(f streamFrame) (repairShape, bool) {
	first, span := f.id, f.offset
	sources := int(f.value)
	if first == 0 || span >= receiveStripeSpan || first+span < first {
		return repairShape{}, false
	}
	if sources < 1 || sources > receiveStripePackets || uint64(sources) > span+1 {
		return repairShape{}, false
	}
	if len(f.data) < 2 || len(f.data) > 0xffff+2 {
		return repairShape{}, false
	}
	return repairShape{first: first, last: first + span, sources: sources, width: len(f.data)}, true
}

// stripeForRepair 取出 first 起始的條帶，沒有就在排序位置建立；first 低於
// next 表示該條帶先前已完整並移除，回傳 false。
func (r *receiver) stripeForRepair(first uint64) (*receiveStripe, bool) {
	at, found := r.locateStripe(first)
	if found {
		return r.stripes[at], true
	}
	if first < r.next {
		return nil, false
	}
	return r.insertStripe(at, first), true
}

// storeParity 收下一個修復符號：同一 seed 只留第一份，單一條帶的修復
// 數量以 2*sources+8 為上限，並同步累加緩衝位元組。f.data 借用整個封包的
// 緩衝區，複製後才保留，否則很短的符號也會留住整個封包，計數就不準。
func (r *receiver) storeParity(s *receiveStripe, f streamFrame) bool {
	if _, dup := s.repairs[f.seed]; dup {
		return false
	}
	if len(s.repairs) >= 2*s.sources+8 {
		return false
	}
	if s.repairs == nil {
		s.repairs = make(map[uint32][]byte)
	}
	s.repairs[f.seed] = slices.Clone(f.data)
	s.parity = len(s.repairs)
	s.bytes += len(f.data)
	r.buffered += len(f.data)
	r.repairHeld += len(f.data)
	return true
}

// takeRepair 處理一個修復符號：檢查形狀與可收範圍，找到或建立條帶；
// 若這是該條帶的第一個修復符號就定下形狀，形狀相符才收下並嘗試重建。
func (r *receiver) takeRepair(f streamFrame, deliver func(streamFrame)) {
	shape, ok := repairShapeOf(f)
	if !ok || shape.first < r.floor || !r.stripeAllowed(shape.first, shape.last) {
		return
	}
	// 同一封包可能帶多個修復幀：封包因最舊條帶放行時，其他條帶仍受預算限制。
	if r.repairHeld+len(f.data) > repairBudget {
		if _, oldest := r.repairNeed(f); !oldest {
			return
		}
	}
	s, ok := r.stripeForRepair(shape.first)
	if !ok || s.whole {
		return
	}
	if s.sources == 0 {
		r.shapeStripe(s, shape)
	} else if s.sources != shape.sources || s.last != shape.last || s.symWidth != shape.width {
		return
	}
	if !r.storeParity(s, f) {
		return
	}
	r.tryRebuild(s, deliver)
}

// shapeStripe 用第一個抵達的修復符號確定條帶形狀，剔掉形狀對不上的既有
// 成員（它們其實不屬於這條條帶），以免擋住重建。
func (r *receiver) shapeStripe(s *receiveStripe, shape repairShape) {
	s.sources, s.last, s.symWidth = shape.sources, shape.last, shape.width
	for idx, m := range s.kept {
		if s.memberFits(idx, m.pn, len(m.data)) {
			continue
		}
		delete(s.kept, idx)
		s.received--
		s.bytes -= len(m.data)
		s.held -= len(m.data)
		r.buffered -= len(m.data)
		r.held -= len(m.data)
	}
	if s.kept == nil {
		s.kept = make(map[int]receiveMember)
	}
}

// tryRebuild 在 s.whole 或 s.sources==0 時直接回傳；missing 為
// sources-received，缺額 <=0 就標記完整，修復符號數 >=2*missing 且
// fails < maxRecoverFails 時呼叫 rebuildMembers。
func (r *receiver) tryRebuild(s *receiveStripe, deliver func(streamFrame)) {
	if s.whole || s.sources == 0 {
		return
	}
	missing := s.sources - s.received
	switch {
	case missing <= 0:
		r.markWhole(s)
	case len(s.repairs) >= 2*missing && s.fails < maxRecoverFails:
		if r.rebuildMembers(s, missing, deliver) {
			r.markWhole(s)
		} else {
			// rebuildMembers 回傳 false：累計 fails，留待下次收到修復
			// 符號或缺少的成員再嘗試。
			s.fails++
		}
	}
}

func (r *receiver) markWhole(s *receiveStripe) {
	if s.whole {
		return
	}
	s.whole, s.received = true, s.sources
	r.buffered -= s.bytes
	r.held -= s.held
	r.repairHeld -= s.repairBytes()
	s.bytes, s.held = 0, 0
	s.kept, s.repairs = nil, nil
	if s == r.oldest {
		r.findOldest()
	}
}

// rebuildMembers 收集 kept 中缺的 idx 與對應半段來源後呼叫
// streamFEC.recoverSources，再解析 want 內的封包並交付其中的幀。方程組無解
// 或有封包無法使用時回傳 false：後者捨棄修復符號，可用的封包留作成員，條帶
// 維持未完整，讓對端重傳其餘封包，不會把沒交付的資料報成已收到。
func (r *receiver) rebuildMembers(s *receiveStripe, missing int, deliver func(streamFrame)) bool {
	var want []int
	sources := make([][]byte, 2*s.sources)
	for idx, m := range s.kept {
		if idx >= s.sources {
			continue
		}
		half := (len(m.data) + 1) / 2
		sources[2*idx], sources[2*idx+1] = m.data[:half], m.data[half:]
	}
	for idx := 0; idx < s.sources; idx++ {
		if _, ok := s.kept[idx]; !ok {
			want = append(want, idx)
		}
	}
	if len(want) != missing || !streamFEC.recoverSources(sources, s.repairs) {
		return false
	}
	type rebuilt struct {
		index  int
		pn     uint64
		own    []byte
		frames []streamFrame
	}
	usable := make([]rebuilt, 0, len(want))
	for _, idx := range want {
		left, right := sources[2*idx], sources[2*idx+1]
		if len(left) < len(right) || len(left) > len(right)+1 {
			continue
		}
		raw := make([]byte, len(left)+len(right))
		copy(raw, left)
		copy(raw[len(left):], right)
		pn, _, frames, own, err := parseStreamPacket(raw)
		if err != nil || len(own) != len(raw) || pn < s.first || pn > s.last {
			continue
		}
		usable = append(usable, rebuilt{idx, pn, own, frames})
	}
	complete := len(usable) == len(want)
	if complete {
		r.markWhole(s)
	} else {
		r.dropRepairs(s)
		for _, p := range usable {
			r.addMember(s, p.pn, p.index, p.own)
		}
	}
	for _, p := range usable {
		// 還原出的封包沒有報告前綴，這裡只寫 seen、推 next 並交付幀。
		if r.got(p.pn) {
			continue
		}
		r.seen[p.pn] = true
		r.advanceNext()
		deliverFrames(p.frames, deliver)
	}
	return complete
}
