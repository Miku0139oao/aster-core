package common

import (
	"testing"

	"github.com/Miku0139oao/aster-core/constant/features"
)

// TestDefaultReceiveWindowConstants pins the QUIC receive-window defaults for
// both build flavors. Standard builds keep the historical 15 MiB stream /
// 64 MiB connection windows; with_low_memory builds cap them at 2 MiB / 8 MiB.
// Callers derive Initial = Max/10, so that ratio is checked too.
func TestDefaultReceiveWindowConstants(t *testing.T) {
	const (
		standardStream      = 15728640
		standardConnection  = 67108864
		lowMemoryStream     = 2097152
		lowMemoryConnection = 8388608
	)

	wantStream, wantConnection := standardStream, standardConnection
	if features.WithLowMemory {
		wantStream, wantConnection = lowMemoryStream, lowMemoryConnection
	}

	if DefaultStreamReceiveWindow != wantStream {
		t.Fatalf("DefaultStreamReceiveWindow = %d, want %d (low_memory=%v)", DefaultStreamReceiveWindow, wantStream, features.WithLowMemory)
	}
	if DefaultConnectionReceiveWindow != wantConnection {
		t.Fatalf("DefaultConnectionReceiveWindow = %d, want %d (low_memory=%v)", DefaultConnectionReceiveWindow, wantConnection, features.WithLowMemory)
	}
	if DefaultStreamReceiveWindow/10 != wantStream/10 {
		t.Fatalf("InitialStreamReceiveWindow = %d, want %d", DefaultStreamReceiveWindow/10, wantStream/10)
	}
	if DefaultConnectionReceiveWindow/10 != wantConnection/10 {
		t.Fatalf("InitialConnectionReceiveWindow = %d, want %d", DefaultConnectionReceiveWindow/10, wantConnection/10)
	}
}
