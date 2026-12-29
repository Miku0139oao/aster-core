package congestion

import (
	"testing"
	"time"

	"github.com/metacubex/quic-go/congestion"
	"github.com/metacubex/quic-go/monotime"
)

func TestBandwidthSamplerResetsOnNewPacketNumberSpace(t *testing.T) {
	s := newBandwidthSampler(roundTripCount(bandwidthWindowSize))
	sentTime := monotime.Time(time.Second)

	s.OnPacketSent(sentTime, 0, 1200, 0, true)    // Initial space, packet number 0
	s.OnPacketSent(sentTime, 0, 1000, 1200, true) // Handshake space restarts at packet number 0

	entry := s.connectionStateMap.GetEntry(0)
	if entry == nil {
		t.Fatal("expected the packet of the new packet number space to be recorded")
	}
	if entry.size != 1000 {
		t.Fatalf("expected entry size 1000 for the handshake packet, got %d", entry.size)
	}

	s.OnCongestionEvent(sentTime.Add(10*time.Millisecond), []congestion.AckedPacketInfo{
		{PacketNumber: 0, BytesAcked: 1000},
	}, nil, 0, infBandwidth, 1)
	if got := s.TotalBytesAcked(); got != 1000 {
		t.Fatalf("expected only the handshake packet to be counted (1000 bytes), got %d", got)
	}
}

func TestMaxAckHeightTrackerSetsRound(t *testing.T) {
	tracker := newMaxAckHeightTracker(10)
	tracker.SetReduceExtraAckedOnBandwidthIncrease(true)
	tracker.maxAckHeightFilter.Update(extraAckedEvent{extraAcked: 4000, bytesAcked: 5000, timeDelta: time.Second, round: 1}, 1)
	tracker.maxAckHeightFilter.Update(extraAckedEvent{extraAcked: 3000, bytesAcked: 4000, timeDelta: time.Second, round: 4}, 4)
	tracker.maxAckHeightFilter.Update(extraAckedEvent{extraAcked: 2000, bytesAcked: 3000, timeDelta: time.Second, round: 10}, 10)

	// A new max bandwidth of 16 kbit/s (2000 bytes/s) recalculates and
	// reinserts the three saved events at their original rounds.
	tracker.Update(16_000, true, 11, 100, 99, monotime.Time(time.Minute), 1000)

	if got, want := tracker.Get(), congestion.ByteCount(3000); got != want {
		t.Fatalf("best ack height = %d, want %d", got, want)
	}
	if got, want := tracker.maxAckHeightFilter.GetSecondBest(), (extraAckedEvent{
		extraAcked: 2000, bytesAcked: 4000, timeDelta: time.Second, round: 4,
	}); got != want {
		t.Fatalf("second best event = %+v, want %+v", got, want)
	}
	if got, want := tracker.maxAckHeightFilter.GetThirdBest(), (extraAckedEvent{
		extraAcked: 1000, bytesAcked: 3000, timeDelta: time.Second, round: 10,
	}); got != want {
		t.Fatalf("third best event = %+v, want %+v", got, want)
	}
}

func TestMaxAckHeightTrackerResetsEpochOnLargeDelta(t *testing.T) {
	tracker := newMaxAckHeightTracker(10)
	start := monotime.Time(time.Second)
	if got := tracker.Update(1_000_000_000, false, 1, 10, 10, start, 1000); got != 0 {
		t.Fatalf("expected 0 on the first update, got %d", got)
	}
	// A 10 s epoch at 1 Gbit/s expects 1.25 GB, so the epoch restarts instead
	// of overflowing and reporting a huge extra ack height.
	if got := tracker.Update(1_000_000_000, false, 2, 20, 20, start.Add(10*time.Second), 1000); got != 0 {
		t.Fatalf("expected epoch reset (0 extra acked), got %d", got)
	}
}
