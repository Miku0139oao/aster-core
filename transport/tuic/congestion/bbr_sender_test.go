package congestion

import (
	"testing"
	"time"

	"github.com/metacubex/quic-go/congestion"
	"github.com/metacubex/quic-go/monotime"
)

type testRTTStats struct {
	minRTT    time.Duration
	latestRTT time.Duration
	smoothed  time.Duration
	meanDev   time.Duration
	maxAck    time.Duration
}

func (s *testRTTStats) MinRTT() time.Duration                  { return s.minRTT }
func (s *testRTTStats) LatestRTT() time.Duration               { return s.latestRTT }
func (s *testRTTStats) SmoothedRTT() time.Duration             { return s.smoothed }
func (s *testRTTStats) MeanDeviation() time.Duration           { return s.meanDev }
func (s *testRTTStats) MaxAckDelay() time.Duration             { return s.maxAck }
func (s *testRTTStats) PTO(bool) time.Duration                 { return 0 }
func (s *testRTTStats) UpdateRTT(time.Duration, time.Duration) {}
func (s *testRTTStats) SetMaxAckDelay(d time.Duration)         { s.maxAck = d }
func (s *testRTTStats) SetInitialRTT(time.Duration)            {}

func newTestBBRSender(rtt time.Duration) *bbrSender {
	b := NewBBRSender(
		InitialMaxDatagramSize,
		InitialCongestionWindow*InitialMaxDatagramSize,
		DefaultBBRMaxCongestionWindow*InitialMaxDatagramSize,
	)
	b.SetRTTStatsProvider(&testRTTStats{minRTT: rtt, latestRTT: rtt, smoothed: rtt})
	return b
}

// TestBBRMinCongestionWindow verifies that the minimum window is a small
// byte-valued floor rather than initialCongestionWindow multiplied by the
// datagram size again.
func TestBBRMinCongestionWindow(t *testing.T) {
	b := NewBBRSender(
		InitialMaxDatagramSize,
		InitialCongestionWindow*InitialMaxDatagramSize,
		DefaultBBRMaxCongestionWindow*InitialMaxDatagramSize,
	)
	want := congestion.ByteCount(minBBRCongestionWindowPackets * InitialMaxDatagramSize)
	if got := b.minCongestionWindow(); got != want {
		t.Fatalf("minCongestionWindow() = %d, want %d", got, want)
	}
	if b.minCongestionWindow() > b.maxCongestionWindow() {
		t.Fatalf("minCongestionWindow() = %d > maxCongestionWindow() = %d", b.minCongestionWindow(), b.maxCongestionWindow())
	}
	if got := b.ProbeRttCongestionWindow(); got >= b.initialCongestionWindow {
		t.Fatalf("ProbeRttCongestionWindow() = %d, want < initialCongestionWindow %d", got, b.initialCongestionWindow)
	}
}

// TestBBRGetTargetCongestionWindowUnits verifies that the BDP is computed in
// bytes from a nanosecond RTT and a bits/s bandwidth estimate.
func TestBBRGetTargetCongestionWindowUnits(t *testing.T) {
	const rtt = 100 * time.Millisecond
	b := newTestBBRSender(rtt)
	// BandwidthEstimate = cwnd * 8 / srtt, so the BDP is exactly one cwnd.
	initialCwnd := congestion.ByteCount(InitialCongestionWindow * InitialMaxDatagramSize)
	if got := b.GetTargetCongestionWindow(1.0); got != initialCwnd {
		t.Fatalf("GetTargetCongestionWindow(1.0) = %d, want %d", got, initialCwnd)
	}
	if got, want := b.GetTargetCongestionWindow(2.0), 2*initialCwnd; got != want {
		t.Fatalf("GetTargetCongestionWindow(2.0) = %d, want %d", got, want)
	}
}

// TestBBRGetTargetCongestionWindowUnknownBandwidth verifies that no RTT
// samples fall back to the initial window instead of a bogus BDP.
func TestBBRGetTargetCongestionWindowUnknownBandwidth(t *testing.T) {
	b := NewBBRSender(
		InitialMaxDatagramSize,
		InitialCongestionWindow*InitialMaxDatagramSize,
		DefaultBBRMaxCongestionWindow*InitialMaxDatagramSize,
	)
	want := congestion.ByteCount(InitialCongestionWindow * InitialMaxDatagramSize)
	if got := b.GetTargetCongestionWindow(1.0); got != want {
		t.Fatalf("GetTargetCongestionWindow(1.0) = %d, want %d", got, want)
	}
}

// TestBBRPacerFollowsPacingRate verifies that the pacer is driven by the
// mode-dependent pacing rate instead of a fixed 5/4 multiple of the bandwidth
// estimate.
func TestBBRPacerFollowsPacingRate(t *testing.T) {
	const rtt = 100 * time.Millisecond
	b := newTestBBRSender(rtt)
	estimateBytesPerSec := uint64(b.BandwidthEstimate() / BytesPerSecond)

	// STARTUP applies the high gain to the pacing rate, and the pacer uses it
	// directly.
	b.CalculatePacingRate()
	if b.pacingGain != b.highGain {
		t.Fatalf("pacingGain in STARTUP = %v, want highGain %v", b.pacingGain, b.highGain)
	}
	startupBytesPerSec := b.pacer.getAdjustedBandwidth()
	if startupBytesPerSec <= estimateBytesPerSec {
		t.Fatalf("STARTUP pacer bandwidth = %d B/s, want > %d B/s", startupBytesPerSec, estimateBytesPerSec)
	}
	if want := uint64(b.pacingRate / BytesPerSecond); startupBytesPerSec != want {
		t.Fatalf("STARTUP pacer bandwidth = %d B/s, want pacingRate %d B/s", startupBytesPerSec, want)
	}

	// DRAIN lowers the pacing rate below the bandwidth estimate.
	b.mode = DRAIN
	b.isAtFullBandwidth = true
	b.pacingGain = b.drainGain
	b.CalculatePacingRate()
	drainBytesPerSec := b.pacer.getAdjustedBandwidth()
	if drainBytesPerSec >= estimateBytesPerSec {
		t.Fatalf("DRAIN pacer bandwidth = %d B/s, want < %d B/s", drainBytesPerSec, estimateBytesPerSec)
	}
	if want := uint64(b.pacingRate / BytesPerSecond); drainBytesPerSec != want {
		t.Fatalf("DRAIN pacer bandwidth = %d B/s, want pacingRate %d B/s", drainBytesPerSec, want)
	}
}

// TestBBRUpdateAckAggregationBytesUnits verifies that the expected acknowledgement
// bytes convert a bits/s bandwidth and a nanosecond delta into bytes.
func TestBBRUpdateAckAggregationBytesUnits(t *testing.T) {
	b := NewBBRSender(
		InitialMaxDatagramSize,
		InitialCongestionWindow*InitialMaxDatagramSize,
		DefaultBBRMaxCongestionWindow*InitialMaxDatagramSize,
	)
	const bandwidthBitsPerSecond = 800_000 // 100,000 bytes/s
	b.maxBandwidth.Update(bandwidthBitsPerSecond, 1)
	start := monotime.Time(time.Second)
	b.aggregationEpochStartTime = start
	b.aggregationEpochBytes = 100_000
	// Over 10 ms, 100,000 B/s delivers 1,000 bytes; the epoch has seen 100,000.
	excess := b.UpdateAckAggregationBytes(start.Add(10*time.Millisecond), 2_000)
	if want := congestion.ByteCount(100_000 + 2_000 - 1_000); excess != want {
		t.Fatalf("UpdateAckAggregationBytes() = %d, want %d", excess, want)
	}
	if got := b.maxAckHeight.GetBest(); got != int64(excess) {
		t.Fatalf("maxAckHeight = %d, want %d", got, excess)
	}
}
