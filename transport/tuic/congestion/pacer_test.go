package congestion

import (
	"testing"
	"time"

	"github.com/metacubex/quic-go/monotime"
)

// TestPacerBudgetNoOverflow verifies that a long idle period at a high
// bandwidth does not wrap the int64 budget computation.
func TestPacerBudgetNoOverflow(t *testing.T) {
	const adjustedBytesPerSecond = uint64(1.6e9) // 12.8 Gbit/s
	p := newPacer(func() Bandwidth {
		return Bandwidth(adjustedBytesPerSecond) * BytesPerSecond * 4 / 5
	})
	now := monotime.Time(time.Second)
	for p.Budget(now) > 0 {
		p.SentPacket(now, initialMaxDatagramSize)
	}
	// 6 s of idle time: 1.6e9 B/s * 6e9 ns overflows int64.
	later := now.Add(6 * time.Second)
	budget := p.Budget(later)
	if budget <= 0 {
		t.Fatalf("Budget wrapped negative after idle: %d", budget)
	}
	if want := p.maxBurstSize(); budget != want {
		t.Fatalf("Budget after long idle = %d, want max burst %d", budget, want)
	}
	if budget < initialMaxDatagramSize {
		t.Fatalf("Budget = %d, want at least one datagram", budget)
	}
}

// TestPacerZeroBandwidthDoesNotStall verifies that a zero bandwidth estimate
// neither blocks pacing forever nor panics in TimeUntilSend.
func TestPacerZeroBandwidthDoesNotStall(t *testing.T) {
	p := newPacer(func() Bandwidth { return 0 })
	now := monotime.Time(time.Second)
	for p.Budget(now) > 0 {
		p.SentPacket(now, initialMaxDatagramSize)
	}
	if got := p.Budget(now.Add(time.Hour)); got < initialMaxDatagramSize {
		t.Fatalf("Budget with zero bandwidth = %d, want at least %d", got, initialMaxDatagramSize)
	}
	if got := p.TimeUntilSend(); got.IsZero() {
		t.Fatalf("TimeUntilSend() = zero, want a deadline")
	}
}

// TestPacerTimeUntilSendRoundsUp pins the ceiling division used to compute the
// pacing deadline.
func TestPacerTimeUntilSendRoundsUp(t *testing.T) {
	// 50 full-size packets per second: a packet needs 20 ms.
	const bandwidth = 50 * initialMaxDatagramSize
	p := newPacer(func() Bandwidth { return Bandwidth(bandwidth) * BytesPerSecond * 4 / 5 })
	now := monotime.Time(time.Second)
	for p.Budget(now) > 0 {
		p.SentPacket(now, initialMaxDatagramSize)
	}
	if got, want := p.TimeUntilSend().Sub(now), time.Second/50; got != want {
		t.Fatalf("TimeUntilSend() = %v after last send, want %v", got, want)
	}
}
