package congestion

import (
	"testing"
	"time"

	"github.com/metacubex/quic-go/congestion"
	"github.com/metacubex/quic-go/monotime"
)

// TestCubicDeltaCongestionWindowNoOverflow verifies that the CUBIC window
// increase stays accurate past the offset where the int64 product
// cubeCongestionWindowScale*offset^3*maxDatagramSize used to overflow.
func TestCubicDeltaCongestionWindowNoOverflow(t *testing.T) {
	const offset = int64(26248)
	got := cubicDeltaCongestionWindow(offset)
	f := float64(offset)
	want := congestion.ByteCount(float64(cubeCongestionWindowScale) * f * f * f * float64(maxDatagramSize) / float64(uint64(1)<<cubeScale))
	if got != want {
		t.Fatalf("cubicDeltaCongestionWindow(%d) = %d, want %d", offset, got, want)
	}
	if got <= 0 {
		t.Fatalf("cubicDeltaCongestionWindow(%d) = %d, want positive", offset, got)
	}
	smaller := cubicDeltaCongestionWindow(offset - 1024)
	larger := cubicDeltaCongestionWindow(offset + 1024)
	if !(smaller < got && got < larger) {
		t.Fatalf("cubicDeltaCongestionWindow not monotonic: %d, %d, %d", smaller, got, larger)
	}
}

// TestCubicCongestionWindowAfterAckNoOverflow verifies that an ACK arriving far
// enough past the origin point to overflow the old arithmetic still yields the
// growing CUBIC window instead of the wrapped TCP-friendly estimate.
func TestCubicCongestionWindowAfterAckNoOverflow(t *testing.T) {
	c := NewCubic()
	const (
		currentCwnd = congestion.ByteCount(40 * InitialPacketSize)
		lossCwnd    = congestion.ByteCount(200 * InitialPacketSize)
		epoch       = monotime.Time(100 * time.Second)
	)
	c.CongestionWindowAfterPacketLoss(lossCwnd)
	// First ACK starts the epoch. The origin point (~7.4 s) is ahead of the
	// current window.
	first := c.CongestionWindowAfterAck(10*InitialPacketSize, currentCwnd, 0, epoch)
	if first < currentCwnd {
		t.Fatalf("first cwnd after ack = %d, want >= %d", first, currentCwnd)
	}
	// ~33 s after the epoch the offset from the origin point is ~26,248
	// (2^10 fractions/s), past the former int64 overflow threshold.
	acked := congestion.ByteCount(20_000_000)
	got := c.CongestionWindowAfterAck(acked, currentCwnd, 0, epoch.Add(33*time.Second))
	if got < 5*lossCwnd {
		t.Fatalf("cwnd after ack = %d, want >= %d", got, 5*lossCwnd)
	}
}
