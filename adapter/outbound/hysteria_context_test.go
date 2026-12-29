package outbound

import (
	"context"
	"testing"
)

func TestHysteriaDialerUsesCallerContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dialer := (&Hysteria{}).genHdc(ctx)
	if got := dialer.Context(); got != ctx {
		t.Fatalf("dialer context = %v, want caller context %v", got, ctx)
	}
}

// TestHysteriaHopDialerUsesLifetimeContext covers port hopping: the initial
// ListenPacket uses the caller context, while later hops invoked by the
// long-lived hop routine must not use the canceled per-dial context.
func TestHysteriaHopDialerUsesLifetimeContext(t *testing.T) {
	lifetimeCtx, lifetimeCancel := context.WithCancel(context.Background())
	defer lifetimeCancel()
	h := &Hysteria{ctx: lifetimeCtx, cancel: lifetimeCancel}

	callerCtx, callerCancel := context.WithCancel(context.Background())
	dialer := h.genHdc(callerCtx).(*hyDialerWithContext)

	if got := dialer.listenCtx(); got != callerCtx {
		t.Fatalf("initial listen context = %v, want caller context %v", got, callerCtx)
	}
	callerCancel()
	if got := dialer.listenCtx(); got != lifetimeCtx {
		t.Fatalf("hop listen context = %v, want adapter lifetime context %v", got, lifetimeCtx)
	}
	if got := dialer.Context(); got != callerCtx {
		t.Fatalf("dialer context = %v, want caller context %v", got, callerCtx)
	}
}

func TestHysteriaCloseCancelsLifetimeContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h := &Hysteria{ctx: ctx, cancel: cancel}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("Close did not cancel the adapter lifetime context")
	}
}
