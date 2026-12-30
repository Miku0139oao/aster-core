package openvpn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// noDeadlineConn is a connection that refuses every deadline, like some
// connections through another proxy.
type noDeadlineConn struct {
	net.Conn
}

var errNoDeadline = errors.New("deadlines are not supported")

func (noDeadlineConn) SetDeadline(time.Time) error      { return errNoDeadline }
func (noDeadlineConn) SetReadDeadline(time.Time) error  { return errNoDeadline }
func (noDeadlineConn) SetWriteDeadline(time.Time) error { return errNoDeadline }

// fakeSocket is a UDP socket without a network. Every write returns writeErr.
type fakeSocket struct {
	net.Conn // nil, for the methods that are not used

	incoming chan []byte
	closed   chan struct{}
	once     sync.Once
	writeErr error
	written  int
}

func newFakeSocket() *fakeSocket {
	return &fakeSocket{incoming: make(chan []byte, 1), closed: make(chan struct{})}
}

func (s *fakeSocket) Read(b []byte) (int, error) {
	select {
	case packet := <-s.incoming:
		return copy(b, packet), nil
	case <-s.closed:
		return 0, net.ErrClosed
	}
}

func (s *fakeSocket) Write(b []byte) (int, error) {
	if s.writeErr != nil {
		return 0, &net.OpError{Op: "write", Net: "udp", Err: s.writeErr}
	}
	s.written++
	return len(b), nil
}

func (s *fakeSocket) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func (s *fakeSocket) SyscallConn() (syscall.RawConn, error) {
	return nil, errors.New("not a real socket")
}

// gatedPacketIO lets a test decide when a write ends and what a read returns.
type gatedPacketIO struct {
	// started receives every packet when its write begins. The write then waits
	// for its result from finish.
	started chan string
	finish  chan error
	reads   chan gatedRead
	closed  chan struct{}
	once    sync.Once
}

type gatedRead struct {
	packet []byte
	err    error
}

func newGatedPacketIO() *gatedPacketIO {
	return &gatedPacketIO{
		started: make(chan string),
		finish:  make(chan error),
		reads:   make(chan gatedRead, 8),
		closed:  make(chan struct{}),
	}
}

func (g *gatedPacketIO) ReadPacket() ([]byte, error) {
	select {
	case read := <-g.reads:
		return read.packet, read.err
	case <-g.closed:
		return nil, net.ErrClosed
	}
}

func (g *gatedPacketIO) WritePacket(packet []byte) error {
	select {
	case g.started <- string(packet):
	case <-g.closed:
		return net.ErrClosed
	}
	select {
	case err := <-g.finish:
		return err
	case <-g.closed:
		return net.ErrClosed
	}
}

func (g *gatedPacketIO) Close() error {
	g.once.Do(func() { close(g.closed) })
	return nil
}

func (g *gatedPacketIO) LocalAddr() net.Addr  { return dummyAddr("local") }
func (g *gatedPacketIO) RemoteAddr() net.Addr { return dummyAddr("remote") }

// background runs operation in a goroutine and waits until it is blocked or done.
func background(operation func() error) <-chan error {
	result := make(chan error, 1)
	go func() { result <- operation() }()
	synctest.Wait()
	return result
}

func TestPacketIOWithoutDeadlineSupport(t *testing.T) {
	tests := []struct {
		name  string
		newIO func(net.Conn) PacketIO
	}{
		{"UDP", NewDatagramPacketIO},
		{"TCP", NewTCPPacketIO},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				local, remote := net.Pipe()
				peer := test.newIO(remote)
				defer peer.Close()
				mux := NewPacketMux(test.newIO(noDeadlineConn{local}))
				defer mux.Close()
				go mux.Run(t.Context())

				first := string([]byte{opcodeKeyID(PControlV1, 0), 1, 2, 3})
				second := string([]byte{opcodeKeyID(PControlV1, 0), 4})
				requireTimeout := func(operation func(ctx context.Context) error) {
					t.Helper()
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					begin := time.Now()
					if err := operation(ctx); err != context.DeadlineExceeded {
						t.Fatalf("operation = %v, want exactly context.DeadlineExceeded", err)
					}
					if waited := time.Since(begin); waited != time.Second {
						t.Fatalf("operation ended after %v, want 1s", waited)
					}
				}
				requirePeerReads := func(want string) {
					t.Helper()
					got, err := peer.ReadPacket()
					if err != nil {
						t.Fatal(err)
					}
					if string(got) != want {
						t.Fatalf("peer read %x, want %x", got, want)
					}
				}

				// A read that timed out leaves the transport usable.
				requireTimeout(func(ctx context.Context) error {
					_, err := mux.ReadPacket(ctx)
					return err
				})
				if err := peer.WritePacket([]byte(first)); err != nil {
					t.Fatal(err)
				}
				got, err := mux.ReadPacket(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != first {
					t.Fatalf("read %x, want %x", got, first)
				}

				// So does a write, while the peer does not read.
				requireTimeout(func(ctx context.Context) error { return mux.WritePacket(ctx, []byte(first)) })
				requirePeerReads(first)
				written := background(func() error { return mux.WritePacket(t.Context(), []byte(second)) })
				requirePeerReads(second)
				if err := <-written; err != nil {
					t.Fatal(err)
				}

				// Close interrupts what is still waiting.
				reading := background(func() error {
					_, err := mux.ReadDataPacket(t.Context())
					return err
				})
				writing := background(func() error { return mux.WriteDataPacket(t.Context(), []byte(first)) })
				if err := mux.Close(); err != nil {
					t.Fatal(err)
				}
				for _, result := range []<-chan error{reading, writing} {
					if err := <-result; !errors.Is(err, net.ErrClosed) {
						t.Fatalf("interrupted operation = %v, want net.ErrClosed", err)
					}
				}
			})
		})
	}
}

func TestDatagramPacketIOOverSocket(t *testing.T) {
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := server.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("udp", server.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	packetIO := NewDatagramPacketIO(conn)
	defer packetIO.Close()
	if !packetIO.(*datagramPacketIO).isSocket {
		t.Fatal("a UDP socket was not recognized")
	}

	if err := packetIO.WritePacket([]byte("question")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, from, err := server.ReadFrom(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "question" {
		t.Fatalf("server read %q", buf[:n])
	}
	if _, err := server.WriteTo([]byte("answer"), from); err != nil {
		t.Fatal(err)
	}
	packet, err := packetIO.ReadPacket()
	if err != nil {
		t.Fatal(err)
	}
	if string(packet) != "answer" {
		t.Fatalf("client read %q", packet)
	}

	if err := packetIO.Close(); err != nil {
		t.Fatal(err)
	}
	if err := packetIO.WritePacket([]byte("late")); !errors.Is(err, net.ErrClosed) || errors.Is(err, errPacketDropped) {
		t.Fatalf("write after Close = %v, want net.ErrClosed", err)
	}
}

func TestDatagramWriteErrors(t *testing.T) {
	socket := func(s *fakeSocket) net.Conn { return s }
	proxied := func(s *fakeSocket) net.Conn { return struct{ net.Conn }{s} }
	tests := []struct {
		name     string
		conn     func(*fakeSocket) net.Conn
		received bool
		err      error
		dropped  bool
	}{
		{"full send buffer", socket, false, syscall.ENOBUFS, true},
		{"no network from the start", socket, false, syscall.ENETUNREACH, false},
		{"no network from the start, on Windows", socket, false, syscall.Errno(10051), false},
		{"no network after the server answered", socket, true, syscall.ENETUNREACH, true},
		{"closed", socket, true, net.ErrClosed, false},
		{"expired deadline", socket, true, os.ErrDeadlineExceeded, false},
		{"through another proxy", proxied, true, syscall.ENOBUFS, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conn := newFakeSocket()
			conn.writeErr = test.err
			packetIO := NewDatagramPacketIO(test.conn(conn))
			if test.received {
				conn.incoming <- []byte("answer")
				if _, err := packetIO.ReadPacket(); err != nil {
					t.Fatal(err)
				}
			}
			err := packetIO.WritePacket([]byte("packet"))
			if !errors.Is(err, test.err) {
				t.Fatalf("WritePacket = %v, want it to match %v", err, test.err)
			}
			if dropped := errors.Is(err, errPacketDropped); dropped != test.dropped {
				t.Fatalf("WritePacket = %v, dropped = %t, want %t", err, dropped, test.dropped)
			}
		})
	}
}

func TestDatagramWriteFailsForGoodAfterAWhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newFakeSocket()
		packetIO := NewDatagramPacketIO(conn)
		write := func() error { return packetIO.WritePacket([]byte("packet")) }

		conn.writeErr = syscall.ENOBUFS
		for range 2 {
			for range 5 {
				if err := write(); !errors.Is(err, errPacketDropped) {
					t.Fatalf("WritePacket = %v, want a dropped packet", err)
				}
				synctest.Sleep(maxDatagramFailureTime / 6)
			}
			// One packet that gets through starts the count again.
			conn.writeErr = nil
			if err := write(); err != nil {
				t.Fatal(err)
			}
			conn.writeErr = syscall.ENOBUFS
		}
		if err := write(); !errors.Is(err, errPacketDropped) {
			t.Fatalf("WritePacket = %v, want a dropped packet", err)
		}
		synctest.Sleep(maxDatagramFailureTime)
		if err := write(); !errors.Is(err, syscall.ENOBUFS) || errors.Is(err, errPacketDropped) {
			t.Fatalf("WritePacket = %v, want a transport failure", err)
		}
	})
}

func TestHandshakeFailsWithoutNetwork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newFakeSocket()
		conn.writeErr = syscall.ENETUNREACH
		client, err := NewClient(&ClientConfig{Proto: ProtoUDP}, NewDatagramPacketIO(conn))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		begin := time.Now()
		if _, err := client.Handshake(ctx); !errors.Is(err, syscall.ENETUNREACH) {
			t.Fatalf("Handshake = %v, want the network error", err)
		}
		if waited := time.Since(begin); waited != 0 {
			t.Fatalf("Handshake failed after %v, want to fail at once", waited)
		}
	})
}

func TestDroppedControlPacketIsSentAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newFakeSocket()
		mux := NewPacketMux(NewDatagramPacketIO(conn))
		defer mux.Close()
		go mux.Run(t.Context())
		channel := NewControlChannel(mux, nil, SessionID{1})

		conn.writeErr = syscall.ENOBUFS
		if err := channel.SendReset(t.Context()); err != nil {
			t.Fatalf("SendReset = %v, want the lost packet to be ignored", err)
		}
		if pending := channel.PendingMessages(); pending != 1 {
			t.Fatalf("pending messages = %d, want 1", pending)
		}
		conn.writeErr = nil
		if err := channel.RetransmitPending(t.Context()); err != nil {
			t.Fatal(err)
		}
		if conn.written != 1 {
			t.Fatalf("%d packets were sent, want 1", conn.written)
		}
	})
}

func TestPacketMuxSendsControlPacketsFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newGatedPacketIO()
		mux := NewPacketMux(transport)
		defer mux.Close()

		var results []<-chan error
		data := func(packet string) {
			results = append(results, background(func() error { return mux.WriteDataPacket(t.Context(), []byte(packet)) }))
		}
		control := func(packet string) {
			results = append(results, background(func() error { return mux.WritePacket(t.Context(), []byte(packet)) }))
		}
		data("data 1")
		if packet := <-transport.started; packet != "data 1" {
			t.Fatalf("first packet = %q", packet)
		}
		data("data 2")
		data("data 3")
		control("control 1")
		control("control 2")
		for _, want := range []string{"control 1", "control 2", "data 2", "data 3"} {
			transport.finish <- nil
			if packet := <-transport.started; packet != want {
				t.Fatalf("next packet = %q, want %q", packet, want)
			}
		}
		transport.finish <- nil
		for _, result := range results {
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestPacketMuxWriteEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newGatedPacketIO()
		mux := NewPacketMux(transport)
		defer mux.Close()

		stuck := background(func() error { return mux.WriteDataPacket(t.Context(), []byte("stuck")) })
		<-transport.started
		ctx, cancel := context.WithCancel(t.Context())
		waitingData := background(func() error { return mux.WriteDataPacket(ctx, []byte("canceled data")) })
		waitingControl := background(func() error { return mux.WritePacket(ctx, []byte("canceled control")) })
		cancel()
		for _, waiting := range []<-chan error{waitingData, waitingControl} {
			if err := <-waiting; !errors.Is(err, context.Canceled) {
				t.Fatalf("waiting write = %v, want context.Canceled", err)
			}
		}
		transport.finish <- nil
		if err := <-stuck; err != nil {
			t.Fatal(err)
		}

		// A control packet that is being written ends in the background. The next
		// write has to wait for it.
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := mux.WritePacket(ctx, []byte("control")); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WritePacket = %v while the transport is stuck, want context.DeadlineExceeded", err)
		}
		next := background(func() error { return mux.WriteDataPacket(t.Context(), []byte("next")) })
		for _, want := range []string{"control", "next"} {
			if packet := <-transport.started; packet != want {
				t.Fatalf("packet = %q, want %q", packet, want)
			}
			transport.finish <- nil
		}
		if err := <-next; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPacketMuxWriteErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newGatedPacketIO()
		mux := NewPacketMux(transport)
		defer mux.Close()
		write := func(result error) error {
			written := background(func() error { return mux.WriteDataPacket(t.Context(), []byte("data")) })
			<-transport.started
			transport.finish <- result
			return <-written
		}

		if err := write(fmt.Errorf("%w: no buffer", errPacketDropped)); !errors.Is(err, errPacketDropped) {
			t.Fatalf("lost packet = %v, want errPacketDropped", err)
		}
		if err := write(nil); err != nil {
			t.Fatalf("write after a lost packet = %v", err)
		}
		cause := errors.New("broken pipe")
		if err := write(cause); !errors.Is(err, cause) {
			t.Fatalf("failed write = %v, want its cause", err)
		}
		// The transport may have sent a part of the packet, so it is closed.
		_, err := mux.ReadDataPacket(t.Context())
		if !errors.Is(err, net.ErrClosed) || !errors.Is(err, cause) {
			t.Fatalf("read after a failed write = %v, want net.ErrClosed and the cause", err)
		}
		if err := mux.WritePacket(t.Context(), []byte("control")); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("write after a failed write = %v, want net.ErrClosed", err)
		}
	})
}

// TestPacketMuxDeliversPacketsBeforeReadError verifies that the last packets of
// the server, such as the reason why it hangs up, are not lost with the
// connection.
func TestPacketMuxDeliversPacketsBeforeReadError(t *testing.T) {
	transport := newGatedPacketIO()
	control := string([]byte{opcodeKeyID(PControlV1, 0), 1})
	data := string([]byte{opcodeKeyID(PDataV2, 0), 2})
	for _, packet := range []string{control, "", data} {
		transport.reads <- gatedRead{packet: []byte(packet)}
	}
	transport.reads <- gatedRead{err: io.ErrUnexpectedEOF}
	mux := NewPacketMux(transport)
	mux.Run(t.Context())

	for _, test := range []struct {
		name string
		read func(context.Context) ([]byte, error)
		want string
	}{
		{"control", mux.ReadPacket, control},
		{"data", mux.ReadDataPacket, data},
	} {
		packet, err := test.read(t.Context())
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if string(packet) != test.want {
			t.Fatalf("%s packet = %x, want %x", test.name, packet, test.want)
		}
		if _, err := test.read(t.Context()); !errors.Is(err, net.ErrClosed) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("%s read at the end = %v, want net.ErrClosed and the cause", test.name, err)
		}
	}
}

func TestPacketMuxRunEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newGatedPacketIO()
		mux := NewPacketMux(transport)
		ctx, cancel := context.WithCancel(t.Context())
		running := background(func() error {
			mux.Run(ctx)
			return nil
		})
		reading := background(func() error {
			_, err := mux.ReadPacket(t.Context())
			return err
		})
		cancel()
		<-running
		if err := <-reading; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("read = %v, want net.ErrClosed", err)
		}
		select {
		case <-transport.closed:
		default:
			t.Fatal("the transport was not closed")
		}
	})
}

// discardPacketIO drops every packet.
type discardPacketIO struct {
	*gatedPacketIO
}

func (discardPacketIO) WritePacket([]byte) error { return nil }

func TestPacketMuxDataWriteDoesNotAllocate(t *testing.T) {
	mux := NewPacketMux(discardPacketIO{newGatedPacketIO()})
	ctx := t.Context()
	packet := make([]byte, 1400)
	allocs := testing.AllocsPerRun(100, func() {
		if err := mux.WriteDataPacket(ctx, packet); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("WriteDataPacket allocates %v times per packet, want 0", allocs)
	}
}
