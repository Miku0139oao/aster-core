package congestion

import (
	"math"
	"testing"
	"time"

	"github.com/metacubex/quic-go/congestion"
	"github.com/metacubex/quic-go/monotime"
)

func TestNewBrutalSenderClampsBandwidth(t *testing.T) {
	b := NewBrutalSender(math.MaxUint64)
	if b.bps != congestion.ByteCount(brutalMaxBps) {
		t.Fatalf("expected bps clamped to %d, got %d", brutalMaxBps, b.bps)
	}
	b.SetRTTStatsProvider(testRTTStats{smoothedRTT: 50 * time.Millisecond})
	if cwnd := b.GetCongestionWindow(); cwnd <= 0 || cwnd > brutalMaxCongestionWindow {
		t.Fatalf("expected cwnd in (0, %d], got %d", brutalMaxCongestionWindow, cwnd)
	}
	b.SetRTTStatsProvider(testRTTStats{smoothedRTT: time.Duration(math.MaxInt64)})
	if cwnd := b.GetCongestionWindow(); cwnd != brutalMaxCongestionWindow {
		t.Fatalf("expected cwnd clamped to %d, got %d", brutalMaxCongestionWindow, cwnd)
	}

	zero := NewBrutalSender(0)
	if zero.bps != congestion.ByteCount(brutalMinBps) {
		t.Fatalf("expected zero bps clamped to %d, got %d", brutalMinBps, zero.bps)
	}
	// The pacer must not divide by zero for a zero-bandwidth sender.
	_ = zero.TimeUntilSend(0)
	_ = zero.HasPacingBudget(monotime.Time(time.Second))
}
