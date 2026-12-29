package v5

import (
	"context"
	"errors"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/transport/tuic/types"

	"github.com/metacubex/quic-go"
)

func TestClientMaxOpenStreamsAllowsConfiguredLimit(t *testing.T) {
	c := &clientImpl{ClientOption: &ClientOption{MaxOpenStreams: 1}}
	if !c.tryOpenStream() {
		t.Fatal("first stream must be allowed with MaxOpenStreams=1")
	}
	if c.tryOpenStream() {
		t.Fatal("second stream must be rejected with MaxOpenStreams=1")
	}
	if got := c.releaseOpenStream(); got != 0 {
		t.Fatalf("openStreams after release = %d, want 0", got)
	}
	if !c.tryOpenStream() {
		t.Fatal("slot must be reusable after release")
	}
}

func TestClientDialContextChecksStreamLimitBeforeDial(t *testing.T) {
	dialed := 0
	c := &clientImpl{
		ClientOption: &ClientOption{MaxOpenStreams: 1},
		dialFn: func(context.Context) (*quic.Conn, error) {
			dialed++
			return nil, errors.New("dial must not be called when the limit is reached")
		},
	}
	c.openStreams.Store(1)
	if _, err := c.DialContext(context.Background(), &C.Metadata{}); !errors.Is(err, types.TooManyOpenStreams) {
		t.Fatalf("DialContext error = %v, want TooManyOpenStreams", err)
	}
	if dialed != 0 {
		t.Fatalf("dialFn called %d times for an over-limit client", dialed)
	}
}

func TestClientDialContextReleasesSlotOnDialFailure(t *testing.T) {
	sentinel := errors.New("dial failed")
	dialed := 0
	c := &clientImpl{
		ClientOption: &ClientOption{MaxOpenStreams: 1},
		dialFn: func(context.Context) (*quic.Conn, error) {
			dialed++
			return nil, sentinel
		},
	}
	if _, err := c.DialContext(context.Background(), &C.Metadata{}); !errors.Is(err, sentinel) {
		t.Fatalf("DialContext error = %v, want %v", err, sentinel)
	}
	if dialed != 1 {
		t.Fatalf("dialFn called %d times, want 1", dialed)
	}
	if got := c.openStreams.Load(); got != 0 {
		t.Fatalf("openStreams = %d after dial failure, want 0", got)
	}
}
