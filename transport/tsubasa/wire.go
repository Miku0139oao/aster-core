//go:build !no_tsubasa

package tsubasa

import (
	"encoding/binary"
	"errors"
	"math"
)

const (
	frameData         = 1
	frameLimit        = 3
	frameReset        = 4
	frameOpen         = 5
	framePing         = 6
	frameRepair       = 7
	frameAckFrequency = 9
	frameDatagram     = 10
	frameMember       = 11
	frameTally        = 13
	frameWindows      = 14
	frameGone         = 15
)

type streamFrame struct {
	kind              byte
	id, offset, value uint64
	data              []byte
	fin               bool
	seed              uint32
	tally             *ackReport
}

type ackReport struct {
	stripes []stripeSummary
	largest uint64
	settled uint64
	next    uint64
	more    bool
}

// stripeSummary 記錄單一條帶的欄位：first 為起點；whole 為 true 時不看
// 其餘兩個數字，否則 received 是留存的成員封包數、parity 是修復符號數。
type stripeSummary struct {
	first    uint64
	whole    bool
	received int
	parity   int
}

var errStreamPacket = errors.New("tsubasa: invalid stream packet")

// 读取失败后游标置 nil，后续读取保持失败。正常读到末尾时为非 nil 的空切片。
type frameCursor []byte

func (r *frameCursor) take(n uint64) []byte {
	if n > uint64(len(*r)) {
		*r = nil
		return nil
	}
	b := (*r)[:n:n]
	*r = (*r)[n:]
	return b
}

func (r *frameCursor) octet() byte {
	b := r.take(1)
	if b == nil {
		return 0
	}
	return b[0]
}

func (r *frameCursor) uv() uint64 {
	v, n := binary.Uvarint(*r)
	if n <= 0 {
		*r = nil
		return 0
	}
	*r = (*r)[n:]
	return v
}

// own 从包号开始，不含可选的报告前缀。own 和各帧的 data 都借用 p 的存储。
func parseStreamPacket(p []byte) (pn, back uint64, frames []streamFrame, own []byte, err error) {
	if len(p) == 0 {
		return 0, 0, nil, nil, errStreamPacket
	}
	r := frameCursor(p)
	if p[0] == 0 {
		r = r[1:]
		report := frameCursor(r.take(r.uv()))
		if len(report) == 0 {
			return 0, 0, nil, nil, errStreamPacket
		}
		frames, err = report.frames(nil, true)
		if err != nil || len(r) == 0 {
			return
		}
	}
	own = r
	pn, back = r.uv(), r.uv()
	if r == nil || pn == 0 || back > pn {
		return 0, 0, nil, nil, errStreamPacket
	}
	frames, err = r.frames(frames, false)
	return
}

// maxStreamFrames 限制单个封包解析出的帧数，报告前缀里的帧另计。上限必须高于
// 常见 MTU（含 9000 字节巨帧）能装下的最短帧数，否则合法封包永远无法被确认。
const maxStreamFrames = 4096

func (r frameCursor) frames(dst []streamFrame, report bool) ([]streamFrame, error) {
	for n := 0; len(r) != 0; n++ {
		if n >= maxStreamFrames {
			return nil, errStreamPacket
		}
		f := streamFrame{kind: r.octet()}
		if report != (f.kind == frameTally || f.kind == frameGone) {
			return nil, errStreamPacket
		}
		switch f.kind {
		case frameData:
			flags := r.octet()
			if flags > 1 {
				return nil, errStreamPacket
			}
			f.fin = flags == 1
			f.id, f.offset = r.uv(), r.uv()
			f.data = r.take(r.uv())
			if uint64(len(f.data)) > math.MaxUint64-f.offset {
				return nil, errStreamPacket
			}
		case frameLimit, frameWindows:
			f.id, f.value = r.uv(), r.uv()
		case frameReset:
			f.id, f.value = r.uv(), uint64(r.octet())
		case frameOpen:
			f.id = r.uv()
			f.data = r.take(uint64(r.octet()))
		case framePing, frameGone:
		case frameRepair:
			f.id, f.offset, f.value = r.uv(), r.uv(), r.uv()
			seed := r.take(4)
			if seed == nil {
				return nil, errStreamPacket
			}
			f.seed = binary.BigEndian.Uint32(seed)
			f.data = r.take(r.uv())
		case frameAckFrequency:
			f.id, f.value, f.offset = r.uv(), r.uv(), r.uv()
		case frameDatagram:
			f.id = r.uv()
			f.data = r.take(r.uv())
		case frameMember:
			f.id, f.offset = r.uv(), r.uv()
		case frameTally:
			f.tally = r.tally()
			if f.tally == nil {
				return nil, errStreamPacket
			}
		default:
			return nil, errStreamPacket
		}
		if r == nil {
			return nil, errStreamPacket
		}
		dst = append(dst, f)
	}
	return dst, nil
}

func (r *frameCursor) tally() *ackReport {
	top, behindFloor, behindNext, stripeBits := r.uv(), r.uv(), r.uv(), r.uv()
	stripes := stripeBits >> 1
	if top == math.MaxUint64 || behindFloor > top+1 || behindNext > top+1 ||
		stripes > reportStripes || stripes*2 > uint64(len(*r)) {
		return nil
	}
	a := &ackReport{
		largest: top,
		settled: top + 1 - behindFloor,
		next:    top + 1 - behindNext,
		more:    stripeBits&1 != 0,
	}
	if stripes != 0 {
		a.stripes = make([]stripeSummary, stripes)
	}
	anchor := top // 首條帶由 largest 往前，之後由前一條帶往後
	anchorIsMax := true
	for i := range a.stripes {
		gap := r.uv()
		start, ok := stripeGap(top, anchor, anchorIsMax, gap)
		if !ok {
			return nil
		}
		anchorIsMax = false
		anchor = start
		state, ok := r.stripeSummary(start)
		if !ok {
			return nil
		}
		a.stripes[i] = state
	}
	return a
}

// stripeGap 由基準點與報告中的 gap 還原條帶起點：首條的基準點是 largest，
// 其餘是前一條帶的起點。anchorIsMax 標明是前者。
func stripeGap(top, anchor uint64, anchorIsMax bool, gap uint64) (uint64, bool) {
	if anchorIsMax {
		if gap >= anchor {
			return 0, false
		}
		return anchor - gap, true
	}
	if gap == 0 || gap > top-anchor {
		return 0, false
	}
	return anchor + gap, true
}

// stripeSummary 讀出條帶起點之後的狀態：0 表示整條完整；其他值先減一才是
// 成員封包數，後面再跟一個修復符號數。
func (r *frameCursor) stripeSummary(first uint64) (stripeSummary, bool) {
	state := r.uv()
	if state == 0 {
		return stripeSummary{first: first, whole: true}, true
	}
	parity := r.uv()
	if state > receiveStripePackets+1 || parity > 1<<10 {
		return stripeSummary{}, false
	}
	return stripeSummary{first: first, received: int(state - 1), parity: int(parity)}, true
}

func appendFrameInts(dst []byte, values ...uint64) []byte {
	for _, v := range values {
		dst = binary.AppendUvarint(dst, v)
	}
	return dst
}

func appendStreamFrame(dst []byte, f streamFrame) []byte {
	dst = append(dst, f.kind)
	switch f.kind {
	case frameData:
		var flags byte
		if f.fin {
			flags = 1
		}
		dst = append(dst, flags)
		dst = appendFrameInts(dst, f.id, f.offset, uint64(len(f.data)))
		dst = append(dst, f.data...)
	case frameLimit, frameWindows:
		dst = appendFrameInts(dst, f.id, f.value)
	case frameReset:
		dst = binary.AppendUvarint(dst, f.id)
		dst = append(dst, byte(f.value))
	case frameOpen:
		dst = binary.AppendUvarint(dst, f.id)
		dst = append(dst, byte(len(f.data)))
		dst = append(dst, f.data...)
	case framePing, frameGone:
	case frameRepair:
		dst = appendFrameInts(dst, f.id, f.offset, f.value)
		dst = binary.BigEndian.AppendUint32(dst, f.seed)
		dst = binary.AppendUvarint(dst, uint64(len(f.data)))
		dst = append(dst, f.data...)
	case frameAckFrequency:
		dst = appendFrameInts(dst, f.id, f.value, f.offset)
	case frameDatagram:
		dst = appendFrameInts(dst, f.id, uint64(len(f.data)))
		dst = append(dst, f.data...)
	case frameMember:
		dst = appendFrameInts(dst, f.id, f.offset)
	case frameTally:
		dst = appendTallyBody(dst, f.tally)
	}
	return dst
}

// appendTallyBody 写出 ACK 报告：条带数占 flags 的高位，bit 0 是 more。
// 条带的 gap 是它与基准点的绝对距离，首条以 largest 为基准，之后以前一条
// 为基准。
func appendTallyBody(dst []byte, a *ackReport) []byte {
	flags := uint64(len(a.stripes)) << 1
	if a.more {
		flags |= 1
	}
	dst = appendFrameInts(dst, a.largest, a.largest+1-a.settled, a.largest+1-a.next, flags)
	anchor := a.largest
	for i := range a.stripes {
		s := &a.stripes[i]
		dst = binary.AppendUvarint(dst, max(anchor, s.first)-min(anchor, s.first))
		anchor = s.first
		if s.whole {
			dst = append(dst, 0)
			continue
		}
		dst = appendFrameInts(dst, uint64(s.received+1), uint64(s.parity))
	}
	return dst
}
