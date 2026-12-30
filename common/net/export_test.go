package net

import (
	"testing"
	"time"
)

// ClientHelloTimeoutForTest changes how long listeners created by
// NewHandleContextListener wait for a ClientHello until the test has finished.
// Listeners that already exist keep their timeout.
func ClientHelloTimeoutForTest(t testing.TB, timeout time.Duration) {
	t.Helper()
	previous := clientHelloTimeout
	clientHelloTimeout = timeout
	t.Cleanup(func() { clientHelloTimeout = previous })
}
