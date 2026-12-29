package congestion

import (
	"math"
	"testing"
	"time"

	"github.com/metacubex/quic-go/congestion"
	"github.com/metacubex/quic-go/monotime"
)

type testRTTStats struct {
	minRTT      time.Duration
	latestRTT   time.Duration
	smoothedRTT time.Duration
}

func (s testRTTStats) MinRTT() time.Duration                       { return s.minRTT }
func (s testRTTStats) LatestRTT() time.Duration                    { return s.latestRTT }
func (s testRTTStats) SmoothedRTT() time.Duration                  { return s.smoothedRTT }
func (s testRTTStats) MeanDeviation() time.Duration                { return 0 }
func (s testRTTStats) MaxAckDelay() time.Duration                  { return 0 }
func (s testRTTStats) PTO(includeMaxAckDelay bool) time.Duration   { return 0 }
func (s testRTTStats) UpdateRTT(sendDelta, ackDelay time.Duration) {}
func (s testRTTStats) SetMaxAckDelay(mad time.Duration)            {}
func (s testRTTStats) SetInitialRTT(t time.Duration)               {}

func TestBbrSenderOnPacketSentUsesPriorInFlight(t *testing.T) {
	const packetSize = congestion.ByteCount(congestion.InitialPacketSize)

	b := NewBbrSender(packetSize, 32, ProfileStandard)
	b.SetRTTStatsProvider(testRTTStats{minRTT: 50 * time.Millisecond, smoothedRTT: 50 * time.Millisecond})
	sentTime := monotime.Time(time.Second)
	// quic-go reports the bytes in flight after adding an ack-eliciting packet.
	b.OnPacketSent(sentTime, packetSize, 0, packetSize, true)

	if !b.exitingQuiescence {
		t.Fatal("expected exitingQuiescence to be set when an ack-eliciting packet is sent with nothing in flight")
	}
	if got := b.sampler.lastAckedPacketAckTime; got != sentTime {
		t.Fatalf("expected sampler A0 point reset to %v, got %v", sentTime, got)
	}
	entry := b.sampler.connectionStateMap.GetEntry(0)
	if entry == nil {
		t.Fatal("expected the sent packet to be recorded in the sampler")
	}
	if got := entry.sendTimeState.bytesInFlight; got != packetSize {
		t.Fatalf("expected post-send bytes in flight %d, got %d", packetSize, got)
	}

	other := NewBbrSender(packetSize, 32, ProfileStandard)
	other.SetRTTStatsProvider(testRTTStats{minRTT: 50 * time.Millisecond, smoothedRTT: 50 * time.Millisecond})
	other.OnPacketSent(sentTime, 2*packetSize, 0, packetSize, true)
	if other.exitingQuiescence {
		t.Fatal("did not expect exitingQuiescence when packets were already in flight")
	}
}

func TestBbrSenderNewPacketNumberSpaceResetsRound(t *testing.T) {
	const packetSize = congestion.ByteCount(congestion.InitialPacketSize)

	b := NewBbrSender(packetSize, 32, ProfileStandard)
	b.SetRTTStatsProvider(testRTTStats{minRTT: 50 * time.Millisecond, smoothedRTT: 50 * time.Millisecond})
	sentTime := monotime.Time(time.Second)
	b.OnPacketSent(sentTime, packetSize, 5, packetSize, true)
	if !b.updateRoundTripCounter(5) {
		t.Fatal("expected the first acknowledgment to start a round")
	}
	if b.currentRoundTripEnd != 5 {
		t.Fatalf("expected round trip end 5, got %d", b.currentRoundTripEnd)
	}

	// A new packet number space restarts packet numbers at 0.
	b.OnPacketSent(sentTime, packetSize, 0, packetSize, true)
	if !b.updateRoundTripCounter(0) {
		t.Fatal("expected an acknowledgment from the new packet number space to start a round")
	}
}

func TestBdpFromRttAndBandwidthDoesNotOverflow(t *testing.T) {
	// A 20 Gbit/s link with a 500 ms RTT has a BDP of 1.25 GB.
	const bandwidth Bandwidth = 20_000_000_000
	rtt := 500 * time.Millisecond
	if got, want := bdpFromRttAndBandwidth(rtt, bandwidth), congestion.ByteCount(1_250_000_000); got != want {
		t.Fatalf("bdpFromRttAndBandwidth(%v, %d) = %d, want %d", rtt, bandwidth, got, want)
	}

	b := NewBbrSender(congestion.InitialPacketSize, 32, ProfileStandard)
	b.minRtt = rtt
	b.maxBandwidth.Update(bandwidth, 0)
	if got, want := b.getTargetCongestionWindow(2.0), congestion.ByteCount(2_500_000_000); got != want {
		t.Fatalf("getTargetCongestionWindow(2.0) = %d, want %d", got, want)
	}

	// Values beyond the supported range saturate instead of wrapping negative.
	if got := bdpFromRttAndBandwidth(time.Hour, Bandwidth(math.MaxUint64)); got != maxBdpByteCount {
		t.Fatalf("expected BDP saturation at %d, got %d", maxBdpByteCount, got)
	}
	b.maxBandwidth.Update(Bandwidth(math.MaxUint64), 0)
	if got := b.getTargetCongestionWindow(configForProfile(ProfileAggressive).highGain); got != maxBdpByteCount {
		t.Fatalf("expected target congestion window saturation at %d, got %d", maxBdpByteCount, got)
	}
}

func TestBytesFromBandwidthAndTimeDeltaDoesNotOverflow(t *testing.T) {
	// Both products previously overflowed int64 and turned negative.
	if got, want := bytesFromBandwidthAndTimeDelta(1_000_000_000, 10*time.Second), congestion.ByteCount(1_250_000_000); got != want {
		t.Fatalf("1 Gbit/s over 10s = %d bytes, want %d", got, want)
	}
	if got, want := bytesFromBandwidthAndTimeDelta(20_000_000_000, 500*time.Millisecond), congestion.ByteCount(1_250_000_000); got != want {
		t.Fatalf("20 Gbit/s over 500ms = %d bytes, want %d", got, want)
	}
	if got := bytesFromBandwidthAndTimeDelta(infBandwidth, 100*time.Second); got != math.MaxInt64 {
		t.Fatalf("expected saturation at %d, got %d", math.MaxInt64, got)
	}
	if got := bytesFromBandwidthAndTimeDelta(1_000_000_000, 0); got != 0 {
		t.Fatalf("expected 0 bytes for a zero time delta, got %d", got)
	}
	if got := bytesFromBandwidthAndTimeDelta(1_000_000_000, -time.Second); got != 0 {
		t.Fatalf("expected 0 bytes for a negative time delta, got %d", got)
	}
}
