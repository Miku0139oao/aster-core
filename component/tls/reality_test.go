package tls

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	utls "github.com/metacubex/utls"
)

func TestRealityClientFallbackBoundedAndClosesConn(t *testing.T) {
	previous := realityFallbackTimeout
	realityFallbackTimeout = 200 * time.Millisecond
	t.Cleanup(func() { realityFallbackTimeout = previous })

	client, server := net.Pipe()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		defer server.Close()
		// Accept the HTTP/2 preface but never respond, simulating a stalled decoy server.
		_, _ = io.Copy(io.Discard, server)
	}()

	start := time.Now()
	realityClientFallback(context.Background(), client, "example.com", utls.HelloChrome_Auto)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("fallback took %s, want bounded by %s", elapsed, realityFallbackTimeout)
	}
	if _, err := client.Write([]byte("x")); err == nil {
		t.Fatal("fallback must close the connection")
	}
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("peer read did not finish after fallback closed the connection")
	}
}
