package snell

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/transport/shadowsocks/shadowaead"
	"github.com/Miku0139oao/aster-core/transport/snell"

	"github.com/stretchr/testify/require"
)

const (
	testPSK  = "snell-listener-test-psk"
	testHost = "example.com"
	testPort = 443
)

// testTunnel passes every TCP connection to the wrapped function and echoes
// every UDP packet.
type testTunnel func(conn net.Conn, metadata *C.Metadata)

func (f testTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) { f(conn, metadata) }

func (testTunnel) HandleUDPPacket(packet C.UDPPacket, metadata *C.Metadata) {
	defer packet.Drop()
	_, _ = packet.WriteBack(packet.Data(), metadata.UDPAddr())
}

func (testTunnel) NatTable() C.NatTable { return nil }

// echo sends everything a relayed connection receives back to it.
func echo(conn net.Conn, _ *C.Metadata) {
	defer conn.Close()
	buffer := make([]byte, 64)
	for {
		n, err := conn.Read(buffer)
		if err != nil {
			return
		}
		if _, err = conn.Write(buffer[:n]); err != nil {
			return
		}
	}
}

// recordConn keeps what a client writes instead of sending it.
type recordConn struct {
	net.Conn
	written []byte
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.written = append(c.written, p...)
	return len(p), nil
}

// take returns what was written since the last call.
func (c *recordConn) take() []byte {
	written := c.written
	c.written = nil
	return written
}

func newClientStream(conn net.Conn, version int) *snell.Snell {
	return snell.StreamConn(conn, []byte(testPSK), version)
}

// serveSnell handles one end of an in-memory connection. It returns the other
// end and a channel that is closed when the handler returns.
func serveSnell(t *testing.T, version int, tunnel C.Tunnel) (net.Conn, <-chan struct{}) {
	t.Helper()
	listener := &Listener{config: LC.SnellServer{Psk: testPSK, Version: version, UDP: true}}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		listener.HandleConn(server, tunnel)
	}()
	t.Cleanup(func() {
		_ = client.Close()
		<-done
	})
	return client, done
}

// serveHandoff is serveSnell for tests that drive the relayed connection
// themselves. The connection is usable until the test ends.
func serveHandoff(t *testing.T, version int) (net.Conn, <-chan net.Conn) {
	t.Helper()
	conns := make(chan net.Conn, 1)
	release := make(chan struct{})
	client, _ := serveSnell(t, version, testTunnel(func(conn net.Conn, _ *C.Metadata) {
		conns <- conn
		<-release
	}))
	t.Cleanup(func() { close(release) })
	return client, conns
}

func receiveConn(t *testing.T, conns <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case conn := <-conns:
		return conn
	case <-time.After(handshakeTimeout):
		t.Fatal("request did not reach the tunnel")
		return nil
	}
}

func requireClosed(t *testing.T, client net.Conn, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * handshakeTimeout):
		t.Fatal("connection is still open")
	}
	_, err := client.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func requireStillOpen(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
		t.Fatal("connection was closed")
	default:
	}
}

func requireEcho(t *testing.T, stream *snell.Snell, message string) {
	t.Helper()
	require.NoError(t, stream.SetDeadline(time.Now().Add(time.Second)))
	_, err := stream.Write([]byte(message))
	require.NoError(t, err)
	reply := make([]byte, len(message))
	_, err = io.ReadFull(stream, reply)
	require.NoError(t, err)
	require.Equal(t, message, string(reply))
	require.NoError(t, stream.SetDeadline(time.Time{}))
}

// forEachVersion runs test in a bubble with its own clock for every version.
func forEachVersion(t *testing.T, versions []int, test func(t *testing.T, version int)) {
	t.Helper()
	for _, version := range versions {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, version) })
		})
	}
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	forEachVersion(t, []int{1, 2, 3, 4, 5, 6}, func(t *testing.T, version int) {
		start := time.Now()
		client, done := serveSnell(t, version, testTunnel(echo))
		requireClosed(t, client, done)
		require.Equal(t, handshakeTimeout, time.Since(start))
	})
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	forEachVersion(t, []int{1, 2, 3, 4, 5, 6}, func(t *testing.T, version int) {
		record := &recordConn{}
		require.NoError(t, snell.WriteHeader(newClientStream(record, version), testHost, testPort, version, false, nil))
		request := record.take()

		start := time.Now()
		client, done := serveSnell(t, version, testTunnel(echo))
		_, err := client.Write(request[:3])
		require.NoError(t, err)
		// Progress must not extend the deadline.
		time.Sleep(handshakeTimeout / 2)
		_, err = client.Write(request[3 : len(request)-1])
		require.NoError(t, err)
		requireClosed(t, client, done)
		require.Equal(t, handshakeTimeout, time.Since(start))
	})
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	t.Run("tcp", func(t *testing.T) {
		forEachVersion(t, []int{1, 2, 3, 4, 5, 6}, func(t *testing.T, version int) {
			client, done := serveSnell(t, version, testTunnel(echo))
			stream := newClientStream(client, version)
			require.NoError(t, snell.WriteHeader(stream, testHost, testPort, version, false, nil))
			for _, message := range []string{"first", "second"} {
				time.Sleep(10 * handshakeTimeout)
				requireStillOpen(t, done)
				requireEcho(t, stream, message)
			}
		})
	})
	t.Run("udp", func(t *testing.T) {
		forEachVersion(t, []int{3, 4, 5, 6}, func(t *testing.T, version int) {
			client, done := serveSnell(t, version, testTunnel(echo))
			stream := newClientStream(client, version)
			require.NoError(t, snell.WriteUDPHeader(stream, version, nil))
			require.NoError(t, stream.ReadReply())

			packetConn := snell.PacketConn(stream)
			target := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
			for _, message := range []string{"first", "second"} {
				time.Sleep(10 * handshakeTimeout)
				requireStillOpen(t, done)
				require.NoError(t, client.SetDeadline(time.Now().Add(time.Second)))
				_, err := packetConn.WriteTo([]byte(message), target)
				require.NoError(t, err)
				reply := make([]byte, 64)
				n, from, err := packetConn.ReadFrom(reply)
				require.NoError(t, err)
				require.Equal(t, message, string(reply[:n]))
				require.Equal(t, target.String(), from.String())
				require.NoError(t, client.SetDeadline(time.Time{}))
			}
		})
	})
}

func TestFragmentedRecordSurvivesDeadline(t *testing.T) {
	forEachVersion(t, []int{3, 4, 5, 6}, func(t *testing.T, version int) {
		client, conns := serveHandoff(t, version)
		record := &recordConn{}
		stream := newClientStream(record, version)
		require.NoError(t, snell.WriteHeader(stream, testHost, testPort, version, false, nil))
		_, err := client.Write(record.take())
		require.NoError(t, err)
		conn := receiveConn(t, conns)

		payload := bytes.Repeat([]byte("payload "), 8)
		_, err = stream.Write(payload)
		require.NoError(t, err)
		// The header arrives together with a part of the body, so the nonce has
		// already advanced when the deadline expires.
		sealed := record.take()
		cut := len(sealed) - 8
		go func() { _, _ = client.Write(sealed[:cut]) }()

		received := make([]byte, len(payload))
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
		n, err := io.ReadFull(conn, received)
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		require.NoError(t, conn.SetReadDeadline(time.Time{}))

		go func() { _, _ = client.Write(sealed[cut:]) }()
		// Bounded, so that a desynchronized stream fails instead of hanging.
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
		_, err = io.ReadFull(conn, received[n:])
		require.NoError(t, err)
		require.Equal(t, string(payload), string(received))
	})
}

func TestStreamIsReusedAfterCompleteRequests(t *testing.T) {
	forEachVersion(t, []int{2, 4, 5, 6}, func(t *testing.T, version int) {
		var requests atomic.Int32
		client, done := serveSnell(t, version, testTunnel(func(conn net.Conn, metadata *C.Metadata) {
			requests.Add(1)
			echo(conn, metadata)
		}))
		stream := newClientStream(client, version)
		for i := 1; i <= 3; i++ {
			require.NoError(t, snell.WriteHeader(stream, testHost, testPort, version, true, nil))
			requireEcho(t, stream, fmt.Sprintf("request %d", i))

			require.NoError(t, snell.HalfClose(stream))
			_, err := stream.Read(make([]byte, 1))
			require.ErrorIs(t, err, shadowaead.ErrZeroChunk)

			// Waiting for the next request is not part of the handshake.
			time.Sleep(10 * handshakeTimeout)
			requireStillOpen(t, done)
			require.EqualValues(t, i, requests.Load())
		}
	})
}

func TestStreamIsNotReusedAfterFailedDial(t *testing.T) {
	forEachVersion(t, []int{2, 4, 5, 6}, func(t *testing.T, version int) {
		client, done := serveSnell(t, version, testTunnel(func(conn net.Conn, _ *C.Metadata) {
			defer conn.Close()
			// Peek like the tunnel does while it dials, then give up without
			// having read the end of the request.
			_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			_, _ = conn.Read(make([]byte, 1))
			_ = conn.SetReadDeadline(time.Time{})
		}))
		stream := newClientStream(client, version)
		require.NoError(t, snell.WriteHeader(stream, testHost, testPort, version, true, nil))
		_, err := stream.Read(make([]byte, 1))
		require.ErrorContains(t, err, "Remote EOF")
		requireClosed(t, client, done)
	})
}

func TestRequestIsNotReadPastItsEnd(t *testing.T) {
	forEachVersion(t, []int{2, 4, 5, 6}, func(t *testing.T, version int) {
		client, conns := serveHandoff(t, version)
		stream := newClientStream(client, version)
		require.NoError(t, snell.WriteHeader(stream, testHost, testPort, version, true, nil))
		conn := receiveConn(t, conns)

		go func() { _ = snell.HalfClose(stream) }()
		for range 2 {
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
			_, err := conn.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
		}
	})
}
