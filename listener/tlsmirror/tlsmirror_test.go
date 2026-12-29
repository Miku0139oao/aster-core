package tlsmirror

import (
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/transport/tlsmirror"
)

type stubTunnel struct{}

func (stubTunnel) HandleTCPConn(net.Conn, *C.Metadata)      {}
func (stubTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (stubTunnel) NatTable() C.NatTable                     { return nil }

func countEnrollmentWatcherGoroutines() int {
	buf := make([]byte, 4<<20)
	n := runtime.Stack(buf, true)
	count := 0
	for _, block := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(block, "ServeEnrollmentControlConnection.func1") {
			count++
		}
	}
	return count
}

// TestEnrollmentControlConnectionDoesNotLeakWatcher guards against leaking the
// watcher goroutine started by ServeEnrollmentControlConnection: it only exits
// when the passed context is cancelled, so HandleTCPConn must pass a
// cancellable context instead of context.Background().
func TestEnrollmentControlConnectionDoesNotLeakWatcher(t *testing.T) {
	primaryKey := tlsmirror.GeneratePrimaryKey()
	key, err := tlsmirror.DecodePrimaryKey(primaryKey)
	if err != nil {
		t.Fatalf("DecodePrimaryKey: %v", err)
	}
	controlHost, err := tlsmirror.ServerIdentifierHost(key)
	if err != nil {
		t.Fatalf("ServerIdentifierHost: %v", err)
	}
	tunnel := &enrollmentTunnel{
		Tunnel:      stubTunnel{},
		primaryKey:  primaryKey,
		controlHost: controlHost,
	}
	metadata := &C.Metadata{
		NetWork: C.TCP,
		DstPort: 80,
		Host:    controlHost,
	}

	const iterations = 5
	for i := 0; i < iterations; i++ {
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() {
			tunnel.HandleTCPConn(server, metadata)
			close(done)
		}()
		_ = client.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("HandleTCPConn did not return after the control connection closed")
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		if leaked := countEnrollmentWatcherGoroutines(); leaked == 0 {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("%d enrollment control watcher goroutines leaked after HandleTCPConn returned", leaked)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
