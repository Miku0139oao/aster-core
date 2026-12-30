package masque

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/metacubex/http"
	"github.com/metacubex/quic-go/quicvarint"
)

// gatedConn blocks writes while it is held, like a connection whose send buffer
// is full. Closing it releases blocked writes with an error.
type gatedConn struct {
	net.Conn
	mu        sync.Mutex
	gate      chan struct{} // nil while writes pass through
	closed    chan struct{}
	closeOnce sync.Once
}

func newGatedConn(conn net.Conn) *gatedConn {
	return &gatedConn{Conn: conn, closed: make(chan struct{})}
}

func (c *gatedConn) hold() (release func()) {
	gate := make(chan struct{})
	c.mu.Lock()
	c.gate = gate
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		c.gate = nil
		c.mu.Unlock()
		close(gate)
	}
}

func (c *gatedConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	gate := c.gate
	c.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(b)
}

func (c *gatedConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// singleConnListener hands out one connection and then waits for Close.
type singleConnListener struct {
	conns     chan net.Conn
	addr      net.Addr
	closed    chan struct{}
	closeOnce sync.Once
}

func newSingleConnListener(conn net.Conn) *singleConnListener {
	conns := make(chan net.Conn, 1)
	conns <- conn
	return &singleConnListener{conns: conns, addr: conn.LocalAddr(), closed: make(chan struct{})}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *singleConnListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *singleConnListener) Addr() net.Addr { return l.addr }

// startH2DatagramStream opens a tunnel to a server that reports the payload of
// every DATAGRAM capsule. It has to run inside a synctest bubble.
func startH2DatagramStream(t *testing.T) (*h2DatagramStream, *gatedConn, <-chan []byte) {
	t.Helper()
	clientSide, serverSide := net.Pipe()
	gate := newGatedConn(clientSide)

	received := make(chan []byte, 16)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Protocols: protocols,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			reader := quicvarint.NewReader(r.Body)
			for {
				capsuleType, err := quicvarint.Read(reader)
				if err != nil {
					return
				}
				payloadLen, err := quicvarint.Read(reader)
				if err != nil || payloadLen > maxDatagramCapsulePayload {
					return
				}
				payload := make([]byte, int(payloadLen))
				if _, err = io.ReadFull(reader, payload); err != nil {
					return
				}
				if capsuleType == h2DatagramCapsuleType {
					received <- payload
				}
			}
		}),
	}
	go func() { _ = server.Serve(newSingleConnListener(serverSide)) }()
	t.Cleanup(func() {
		_ = gate.Close()
		_ = server.Close()
	})

	transport := &http.Transport{
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return gate, nil
		},
		Protocols: protocols,
	}
	clientConn, ipConn, err := ConnectTunnelH2(context.Background(), transport, "https://example.com/.well-known/masque/ip")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Closing the stream waits for its writer, which may still be held.
		_ = gate.Close()
		_ = ipConn.Close()
		_ = clientConn.Close()
	})
	return ipConn.(*h2IpConn).str, gate, received
}

func expectDatagram(t *testing.T, received <-chan []byte, want []byte) {
	t.Helper()
	synctest.Wait()
	select {
	case got := <-received:
		if !bytes.Equal(got, want) {
			t.Fatalf("server received %x, want %x", got, want)
		}
	default:
		t.Fatalf("server did not receive %x", want)
	}
}

func TestH2SendDatagramWaitsForSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, gate, received := startH2DatagramStream(t)
		if err := stream.SendDatagram([]byte{1}); err != nil {
			t.Fatal(err)
		}
		expectDatagram(t, received, []byte{1})

		release := gate.hold()
		sent := make(chan error, 1)
		go func() { sent <- stream.SendDatagram([]byte{2}) }()
		synctest.Wait()
		select {
		case err := <-sent:
			t.Fatalf("send returned with error %v before the capsule was sent", err)
		default:
		}

		release()
		synctest.Wait()
		select {
		case err := <-sent:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("send did not return after the capsule was sent")
		}
		expectDatagram(t, received, []byte{2})
	})
}

func TestH2CloseKeepsLastDatagram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, _, received := startH2DatagramStream(t)
		if err := stream.SendDatagram([]byte{1}); err != nil {
			t.Fatal(err)
		}
		_ = stream.Close()
		expectDatagram(t, received, []byte{1})
	})
}

func TestH2SendDatagramReturnsWhenConnFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, gate, received := startH2DatagramStream(t)
		if err := stream.SendDatagram([]byte{1}); err != nil {
			t.Fatal(err)
		}
		expectDatagram(t, received, []byte{1})

		gate.hold()
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			_ = stream.SendDatagram([]byte{2})
		}()
		synctest.Wait()

		_ = gate.Close()
		synctest.Wait()
		select {
		case <-sent:
		default:
			t.Fatal("send is still blocked after the connection failed")
		}
		if err := stream.SendDatagram([]byte{3}); err == nil {
			t.Fatal("send succeeded on a failed connection")
		}
	})
}
