package vmess

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/metacubex/http"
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

// startH2Conn connects an h2Conn to a server that reports every body byte it
// reads. It has to run inside a synctest bubble.
func startH2Conn(t *testing.T) (net.Conn, *gatedConn, <-chan byte) {
	t.Helper()
	clientSide, serverSide := net.Pipe()
	gate := newGatedConn(clientSide)

	received := make(chan byte, 16)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Protocols: protocols,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			b := make([]byte, 1)
			for {
				if _, err := io.ReadFull(r.Body, b); err != nil {
					return
				}
				received <- b[0]
			}
		}),
	}
	go func() { _ = server.Serve(newSingleConnListener(serverSide)) }()
	t.Cleanup(func() {
		_ = gate.Close()
		_ = server.Close()
	})

	conn, err := StreamH2Conn(context.Background(), gate, &H2Config{Hosts: []string{"example.com"}, Path: "/"})
	if err != nil {
		t.Fatal(err)
	}
	return conn, gate, received
}

func writeH2Byte(t *testing.T, conn net.Conn, value byte) {
	t.Helper()
	n, err := conn.Write([]byte{value})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("wrote %d bytes, want 1", n)
	}
}

func expectH2Byte(t *testing.T, received <-chan byte, want byte) {
	t.Helper()
	synctest.Wait()
	select {
	case got := <-received:
		if got != want {
			t.Fatalf("server received %d, want %d", got, want)
		}
	default:
		t.Fatalf("server did not receive %d", want)
	}
}

func TestH2ConnWriteWaitsForSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, gate, received := startH2Conn(t)

		// The first write also opens the stream.
		writeH2Byte(t, conn, 1)
		expectH2Byte(t, received, 1)

		release := gate.hold()
		written := make(chan error, 1)
		go func() {
			_, err := conn.Write([]byte{2})
			written <- err
		}()
		synctest.Wait()
		select {
		case err := <-written:
			t.Fatalf("write returned with error %v before its data was sent", err)
		default:
		}

		release()
		synctest.Wait()
		select {
		case err := <-written:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("write did not return after its data was sent")
		}
		expectH2Byte(t, received, 2)
	})
}

func TestH2ConnCloseKeepsLastWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, _, received := startH2Conn(t)
		writeH2Byte(t, conn, 1)
		_ = conn.Close()
		expectH2Byte(t, received, 1)
	})
}

func TestH2ConnWriteReturnsWhenConnFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, gate, received := startH2Conn(t)
		writeH2Byte(t, conn, 1)
		expectH2Byte(t, received, 1)

		gate.hold()
		written := make(chan struct{})
		go func() {
			defer close(written)
			_, _ = conn.Write([]byte{2})
		}()
		synctest.Wait()

		_ = gate.Close()
		synctest.Wait()
		select {
		case <-written:
		default:
			t.Fatal("write is still blocked after the connection failed")
		}
		if _, err := conn.Write([]byte{3}); err == nil {
			t.Fatal("write succeeded on a failed connection")
		}
	})
}

func TestH2ConnWriteFailsWhenStreamCannotOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, gate, _ := startH2Conn(t)
		_ = gate.Close()
		synctest.Wait()
		if _, err := conn.Write([]byte{1}); err == nil {
			t.Fatal("write succeeded on a closed connection")
		}
	})
}
