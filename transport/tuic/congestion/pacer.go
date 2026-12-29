package congestion

import (
	"math"
	"time"

	"github.com/metacubex/quic-go/congestion"
	"github.com/metacubex/quic-go/monotime"
)

const (
	initialMaxDatagramSize = congestion.ByteCount(1252)
	MinPacingDelay         = time.Millisecond
	TimerGranularity       = time.Millisecond
	maxBurstSizePackets    = 10
)

// The pacer implements a token bucket pacing algorithm.
type pacer struct {
	budgetAtLastSent     congestion.ByteCount
	maxDatagramSize      congestion.ByteCount
	lastSentTime         monotime.Time
	getAdjustedBandwidth func() uint64 // in bytes/s
}

func newPacer(getBandwidth func() Bandwidth) *pacer {
	return newPacerWithAdjuster(getBandwidth, func(bw uint64) uint64 {
		// Use a slightly higher value than the actual measured bandwidth.
		// RTT variations then won't result in under-utilization of the congestion window.
		// Ultimately, this will  result in sending packets as acknowledgments are received rather than when timers fire,
		// provided the congestion window is fully utilized and acknowledgments arrive at regular intervals.
		return bw * 5 / 4
	})
}

// newExactPacer creates a pacer that uses the given bandwidth estimate as-is.
// It is used by congestion controllers that already apply their own
// mode-dependent pacing gain, such as BBR.
func newExactPacer(getBandwidth func() Bandwidth) *pacer {
	return newPacerWithAdjuster(getBandwidth, func(bw uint64) uint64 { return bw })
}

func newPacerWithAdjuster(getBandwidth func() Bandwidth, adjust func(uint64) uint64) *pacer {
	p := &pacer{
		maxDatagramSize: initialMaxDatagramSize,
		getAdjustedBandwidth: func() uint64 {
			// Bandwidth is in bits/s. We need the value in bytes/s.
			bw := uint64(getBandwidth() / BytesPerSecond)
			return adjust(bw)
		},
	}
	p.budgetAtLastSent = p.maxBurstSize()
	return p
}

func (p *pacer) SentPacket(sendTime monotime.Time, size congestion.ByteCount) {
	budget := p.Budget(sendTime)
	if size > budget {
		p.budgetAtLastSent = 0
	} else {
		p.budgetAtLastSent = budget - size
	}
	p.lastSentTime = sendTime
}

func (p *pacer) Budget(now monotime.Time) congestion.ByteCount {
	if p.lastSentTime.IsZero() {
		return p.maxBurstSize()
	}
	delta := now.Sub(p.lastSentTime)
	var added congestion.ByteCount
	if delta > 0 {
		added = p.timeScaledBandwidth(uint64(delta.Nanoseconds()))
	}
	budget := p.budgetAtLastSent + added
	if added > 0 && budget < p.budgetAtLastSent {
		// Protect against overflows.
		budget = MaxByteCount
	}
	return Min(p.maxBurstSize(), budget)
}

func (p *pacer) maxBurstSize() congestion.ByteCount {
	return Max(
		p.timeScaledBandwidth(uint64((MinPacingDelay + TimerGranularity).Nanoseconds())),
		maxBurstSizePackets*p.maxDatagramSize,
	)
}

// timeScaledBandwidth calculates the number of bytes that may be sent within
// a given time interval (ns nanoseconds), based on the current bandwidth estimate.
// It caps the scaled value to avoid overflows.
func (p *pacer) timeScaledBandwidth(ns uint64) congestion.ByteCount {
	const nsPerSecond = 1e9
	maxBurst := maxBurstSizePackets * p.maxDatagramSize
	bw := p.getAdjustedBandwidth()
	if bw == 0 {
		// Without a bandwidth estimate there is nothing to pace against;
		// don't stall or spin waiting for budget that will never arrive.
		return maxBurst
	}
	if ns > math.MaxUint64/bw {
		return maxBurst
	}
	scaled := bw * ns / nsPerSecond
	if scaled > uint64(MaxByteCount) {
		return MaxByteCount
	}
	return congestion.ByteCount(scaled)
}

// TimeUntilSend returns when the next packet should be sent.
// It returns the zero value of monotime.Time if a packet can be sent immediately.
func (p *pacer) TimeUntilSend() monotime.Time {
	if p.budgetAtLastSent >= p.maxDatagramSize {
		return monotime.Time(0)
	}
	bw := p.getAdjustedBandwidth()
	if bw == 0 {
		return p.lastSentTime.Add(MinPacingDelay)
	}
	diff := 1e9 * uint64(p.maxDatagramSize-p.budgetAtLastSent)
	// We might need to round up this value.
	// Otherwise, we might have a budget (slightly) smaller than the datagram size when the timer expires.
	d := diff / bw
	// this is effectively a math.Ceil, but using only integer math
	if diff%bw > 0 {
		d++
	}
	return p.lastSentTime.Add(Max(MinPacingDelay, time.Duration(d)*time.Nanosecond))
}

func (p *pacer) SetMaxDatagramSize(s congestion.ByteCount) {
	p.maxDatagramSize = s
}
