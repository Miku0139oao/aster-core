package smux

import (
	"bytes"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// gatedConn blocks every Write until the gate opens and records what it got.
type gatedConn struct {
	net.Conn
	entered chan struct{}
	gate    chan struct{}

	mu      sync.Mutex
	written bytes.Buffer
}

func (c *gatedConn) Write(b []byte) (int, error) {
	select {
	case c.entered <- struct{}{}:
	default:
	}
	<-c.gate
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written.Write(b)
}

func (c *gatedConn) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.written.Bytes()...)
}

// TestWriteTimeoutReleasesBuffer reuses the buffers of two writes that timed
// out, one while its frame was being written and one while it was queued. The
// frames must still carry the original bytes.
func TestWriteTimeoutReleasesBuffer(t *testing.T) {
	local, remote := net.Pipe()
	defer remote.Close()
	go io.Copy(io.Discard, remote)

	conn := &gatedConn{Conn: local, entered: make(chan struct{}, 1), gate: make(chan struct{})}
	config := DefaultConfig()
	config.KeepAliveDisabled = true
	session, err := Client(conn, config)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	stream := newStream(3, config.MaxFrameSize, session)
	var want []byte
	for i := 0; i < 2; i++ {
		buf := bytes.Repeat([]byte{byte('a' + i)}, 1024)
		want = append(want, buf...)
		_ = stream.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := stream.Write(buf); err != ErrTimeout {
			t.Fatalf("write %d: got %v, want a timeout", i, err)
		}
		for j := range buf {
			buf[j] = 'X'
		}
	}
	<-conn.entered
	close(conn.gate)

	total := 2*headerSize + len(want)
	for deadline := time.Now().Add(5 * time.Second); len(conn.bytes()) < total; {
		if time.Now().After(deadline) {
			t.Fatalf("got %d bytes, want %d", len(conn.bytes()), total)
		}
		time.Sleep(time.Millisecond)
	}
	raw := conn.bytes()
	got := append(append([]byte(nil), raw[headerSize:headerSize+1024]...), raw[2*headerSize+1024:]...)
	if !bytes.Equal(got, want) {
		t.Fatal("a frame carries bytes written to the buffer after Write returned")
	}
}
