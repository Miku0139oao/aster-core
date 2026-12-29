package mkcp

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/require"
)

// testPacketConn is a net.PacketConn that never receives anything and discards
// what is written to it. Tests hand packets to the Listener themselves.
type testPacketConn struct {
	local  net.Addr
	closed chan struct{}
	once   sync.Once
}

func newTestPacketConn(local net.Addr) *testPacketConn {
	return &testPacketConn{local: local, closed: make(chan struct{})}
}

func (c *testPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closed
	return 0, nil, net.ErrClosed
}

func (c *testPacketConn) WriteTo(b []byte, _ net.Addr) (int, error) { return len(b), nil }

func (c *testPacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *testPacketConn) LocalAddr() net.Addr              { return c.local }
func (c *testPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *testPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *testPacketConn) SetWriteDeadline(time.Time) error { return nil }

// segmentRecorder decodes the packets a Conn sends.
type segmentRecorder struct {
	reader   packetReader
	segments []segment
}

func (r *segmentRecorder) Write(b []byte) (int, error) {
	r.segments = append(r.segments, r.reader.read(append([]byte(nil), b...))...)
	return len(b), nil
}

func (r *segmentRecorder) take() []segment {
	segments := r.segments
	r.segments = nil
	return segments
}

// newIdleConn returns an unverified Conn whose flushLoop is not running, so it
// only sends packets when the test calls flush.
func newIdleConn(t *testing.T, cfg Config) (*Conn, *segmentRecorder) {
	t.Helper()
	security, err := cfg.security()
	require.NoError(t, err)
	recorder := &segmentRecorder{reader: packetReader{security: security, header: cfg.packetHeader()}}
	writer := packetWriter{security: security, header: cfg.packetHeader(), writer: recorder}
	return newConn(testAddr(0), testAddr(1), 1, writer, nil, cfg), recorder
}

// age makes c look d older than it is.
func age(c *Conn, d time.Duration) {
	c.mu.Lock()
	c.created = c.created.Add(-d)
	c.mu.Unlock()
}

func isTerminated(c *Conn) bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func testAddr(host byte) *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4(192, 0, 2, host), Port: 10000}
}

func testData(number uint32) *dataSegment {
	return &dataSegment{conv: 1, number: number, payload: []byte{byte(number)}}
}

func newTestListener(t *testing.T, configure func(ln *Listener)) *Listener {
	t.Helper()
	ln, err := Listen(context.Background(), newTestPacketConn(&net.TCPAddr{}), Config{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	ln.mu.Lock()
	configure(ln)
	ln.mu.Unlock()
	return ln
}

func encodeSegment(t *testing.T, cfg Config, seg segment) []byte {
	t.Helper()
	security, err := cfg.security()
	require.NoError(t, err)
	var packet bytes.Buffer
	writer := packetWriter{security: security, header: cfg.packetHeader(), writer: &packet}
	require.NoError(t, writer.writeSegment(seg))
	return packet.Bytes()
}

// openSession delivers a first packet and returns the Conn of its session, or
// nil if the Listener did not keep one.
func openSession(t *testing.T, ln *Listener, addr net.Addr, conv uint16) *Conn {
	t.Helper()
	ln.onReceive(encodeSegment(t, ln.cfg, &dataSegment{conv: conv, payload: []byte("hello")}), addr)
	return findSession(ln, addr, conv)
}

func findSession(ln *Listener, addr net.Addr, conv uint16) *Conn {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	s := ln.sessions[sessionID{addr: addr.String(), conv: conv}]
	if s == nil {
		return nil
	}
	return s.conn
}

func sessionCount(ln *Listener) int {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	return len(ln.sessions)
}

func verify(t *testing.T, conns ...*Conn) {
	t.Helper()
	for _, conn := range conns {
		_, err := conn.Write([]byte("reply"))
		require.NoError(t, err)
	}
}

func TestListenerLimitsSessions(t *testing.T) {
	const limit = 4
	ln := newTestListener(t, func(ln *Listener) { ln.maxSessions = limit })

	conns := make([]*Conn, limit)
	for i := range conns {
		conns[i] = openSession(t, ln, testAddr(byte(i)), 1)
		require.NotNil(t, conns[i])
	}
	verify(t, conns[0])

	// The oldest unverified session makes room.
	added := openSession(t, ln, testAddr(limit), 1)
	require.NotNil(t, added)
	require.Equal(t, limit, sessionCount(ln))
	require.Same(t, conns[0], findSession(ln, testAddr(0), 1))
	require.Nil(t, findSession(ln, testAddr(1), 1))
	require.True(t, isTerminated(conns[1]))

	// Closing an evicted Conn must not remove a newer session with the same ID.
	replacement := openSession(t, ln, testAddr(1), 1)
	require.NotNil(t, replacement)
	require.NotSame(t, conns[1], replacement)
	require.True(t, isTerminated(conns[2]))
	require.NoError(t, conns[1].closer.Close())
	require.Same(t, replacement, findSession(ln, testAddr(1), 1))

	// A new session is refused once every existing one is verified.
	verify(t, conns[3], added, replacement)
	require.Nil(t, openSession(t, ln, testAddr(limit+1), 1))
	require.Equal(t, limit, sessionCount(ln))
	for _, conn := range []*Conn{conns[0], conns[3], added, replacement} {
		require.False(t, isTerminated(conn))
	}

	// A session that ends makes room again.
	conns[0].terminate()
	require.Equal(t, limit-1, sessionCount(ln))
	require.NotNil(t, openSession(t, ln, testAddr(limit+1), 1))
}

func TestListenerLimitsSessionsPerSource(t *testing.T) {
	const limit = 3
	ln := newTestListener(t, func(ln *Listener) { ln.maxUnverifiedSessionsPerSource = limit })
	source := testAddr(0)

	// Verified sessions are not counted, so there can be more of them.
	var kept []*Conn
	for conv := uint16(1); conv <= limit+1; conv++ {
		conn := openSession(t, ln, source, conv)
		require.NotNil(t, conn)
		verify(t, conn)
		kept = append(kept, conn)
	}
	var unverified []*Conn
	for conv := uint16(11); conv <= 10+limit; conv++ {
		conn := openSession(t, ln, source, conv)
		require.NotNil(t, conn)
		unverified = append(unverified, conn)
	}
	require.Equal(t, 2*limit+1, sessionCount(ln))

	added := openSession(t, ln, source, 21)
	require.NotNil(t, added)
	require.Equal(t, 2*limit+1, sessionCount(ln))
	require.True(t, isTerminated(unverified[0]))
	kept = append(kept, unverified[1:]...)
	kept = append(kept, added)

	// Other sources, and addresses that are not UDP, are not affected.
	other := openSession(t, ln, testAddr(1), 1)
	require.NotNil(t, other)
	kept = append(kept, other)
	for conv := uint16(1); conv <= 2*limit; conv++ {
		conn := openSession(t, ln, &net.TCPAddr{IP: source.IP, Port: source.Port + 1}, conv)
		require.NotNil(t, conn)
		kept = append(kept, conn)
	}
	require.Equal(t, len(kept), sessionCount(ln))
	for _, conn := range kept {
		require.False(t, isTerminated(conn))
	}
}

func TestFullAcceptQueueDoesNotBlock(t *testing.T) {
	ln := newTestListener(t, func(ln *Listener) { ln.accept = make(chan net.Conn, 1) })
	first := openSession(t, ln, testAddr(0), 1)
	require.NotNil(t, first)

	packet := encodeSegment(t, ln.cfg, testData(0))
	done := make(chan struct{})
	go func() {
		defer close(done)
		ln.onReceive(packet, testAddr(1))
		first.terminate()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a full accept queue blocked the listener")
	}
	require.Equal(t, 0, sessionCount(ln))

	accepted, err := ln.Accept()
	require.NoError(t, err)
	require.Same(t, first, accepted)
	require.NotNil(t, openSession(t, ln, testAddr(1), 1))
}

func TestUnauthenticatedSessionExpires(t *testing.T) {
	setDeadline := func(t *testing.T, conn *Conn) {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Hour)))
	}
	for _, test := range []struct {
		name    string
		prepare func(t *testing.T, conn *Conn)
		expires bool
	}{
		{
			name:    "idle",
			prepare: func(*testing.T, *Conn) {},
			expires: true,
		},
		{
			name:    "read deadline still set",
			prepare: setDeadline,
			expires: true,
		},
		{
			name: "read deadline cleared without having been set",
			prepare: func(t *testing.T, conn *Conn) {
				require.NoError(t, conn.SetReadDeadline(time.Time{}))
			},
			expires: true,
		},
		{
			name: "read deadline cleared",
			prepare: func(t *testing.T, conn *Conn) {
				setDeadline(t, conn)
				require.NoError(t, conn.SetReadDeadline(time.Time{}))
			},
		},
		{
			name: "read deadline cleared after the peer closed",
			prepare: func(t *testing.T, conn *Conn) {
				setDeadline(t, conn)
				conn.Input([]segment{&cmdOnlySegment{conv: 1, cmd: commandPing, option: segmentOptionClose}})
				require.ErrorIs(t, conn.SetReadDeadline(time.Time{}), net.ErrClosed)
			},
		},
		{
			name:    "written to",
			prepare: func(t *testing.T, conn *Conn) { verify(t, conn) },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn, recorder := newIdleConn(t, Config{})
			conn.Input([]segment{testData(0)})
			test.prepare(t, conn)

			age(conn, unverifiedSessionTimeout-time.Second)
			conn.flush()
			require.False(t, isTerminated(conn))
			require.NotEmpty(t, recorder.take())

			age(conn, time.Second)
			conn.Input([]segment{testData(1)})
			conn.flush()
			require.Equal(t, test.expires, isTerminated(conn))
			if !test.expires {
				require.NotEmpty(t, recorder.take())
				return
			}
			require.Empty(t, recorder.take())
			got, err := io.ReadAll(conn)
			require.NoError(t, err)
			require.Equal(t, []byte{0, 1}, got)
		})
	}

	t.Run("dialed", func(t *testing.T) {
		near, far := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, far) }()
		conn, err := Dial(context.Background(), near, Config{})
		require.NoError(t, err)
		defer conn.terminate()

		age(conn, 2*unverifiedSessionTimeout)
		conn.flush()
		require.False(t, isTerminated(conn))
	})

	t.Run("removed from the listener", func(t *testing.T) {
		ln := newTestListener(t, func(ln *Listener) { ln.unverifiedTimeout = 200 * time.Millisecond })
		conn := openSession(t, ln, testAddr(0), 1)
		require.NotNil(t, conn)
		select {
		case <-conn.done:
		case <-time.After(10 * time.Second):
			t.Fatal("the session did not expire")
		}
		require.Eventually(t, func() bool { return sessionCount(ln) == 0 }, 10*time.Second, 5*time.Millisecond)
	})
}

// flushRounds calls flush every 50 milliseconds of the time c sees and counts
// the packets that were sent.
func flushRounds(c *Conn, recorder *segmentRecorder, rounds int) map[command]int {
	for i := 0; i < rounds; i++ {
		c.flush()
		age(c, 50*time.Millisecond)
	}
	sent := make(map[command]int)
	for _, seg := range recorder.take() {
		sent[seg.command()]++
	}
	return sent
}

func TestUnverifiedPeerGetsLimitedReplies(t *testing.T) {
	conn, recorder := newIdleConn(t, Config{})
	conn.unverifiedTimeout = time.Hour

	// Segment 0 is delivered, segment 2 waits for the missing one.
	conn.Input([]segment{testData(0), testData(2)})
	sent := flushRounds(conn, recorder, 400)
	require.Equal(t, maxUnverifiedSends, sent[commandACK])
	require.Equal(t, maxUnverifiedSends, sent[commandPing])

	// Each retransmission is answered once more.
	for _, number := range []uint32{0, 2, 2} {
		conn.Input([]segment{testData(number)})
		sent = flushRounds(conn, recorder, 10)
		require.Equal(t, 1, sent[commandACK], "segment %d", number)
	}

	// A verified peer gets the full number of acknowledgements for one
	// retransmission.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Hour)))
	require.NoError(t, conn.SetReadDeadline(time.Time{}))
	conn.Input([]segment{testData(2)})
	sent = flushRounds(conn, recorder, 20)
	require.Equal(t, maxAckSends, sent[commandACK])
}

func TestUnverifiedPeerGetsLimitedTerminates(t *testing.T) {
	conn, recorder := newIdleConn(t, Config{})
	conn.unverifiedTimeout = time.Hour
	require.NoError(t, conn.Close())
	sent := flushRounds(conn, recorder, 100)
	require.Equal(t, maxUnverifiedSends, sent[commandTerminate])
	require.False(t, isTerminated(conn))

	// The Conn still ends when the peer does not answer.
	sent = flushRounds(conn, recorder, 100)
	require.Empty(t, sent)
	require.True(t, isTerminated(conn))
}

func TestDuplicateSegmentKeepsOneAck(t *testing.T) {
	conn, recorder := newIdleConn(t, Config{})
	for i := uint32(0); i < 10_000; i++ {
		seg := testData(1)
		seg.timestamp = i
		conn.Input([]segment{seg})
	}
	require.Len(t, conn.ackList, 1)
	require.Len(t, conn.recvCache, 1)

	conn.flush()
	ack := lastAck(t, recorder.take())
	require.Equal(t, []uint32{1}, ack.numberList)
	require.Equal(t, uint32(9_999), ack.timestamp)
}

func TestAckListIsBounded(t *testing.T) {
	cfg := Config{TTI: 10, DownlinkCapacity: 1}
	window := cfg.receivingInFlightSize()
	conn, _ := newIdleConn(t, cfg)
	for number := uint32(0); number < 2*window; number++ {
		if number == window {
			continue // the segments after this one cannot be delivered
		}
		conn.Input([]segment{testData(number)})
		require.LessOrEqual(t, len(conn.ackList), int(window))
	}
	require.Equal(t, window, conn.recvNext)

	pending := make(map[uint32]bool)
	for _, item := range conn.ackList {
		pending[item.number] = true
	}
	for number := window + 1; number < 2*window; number++ {
		require.True(t, pending[number], "segment %d has no acknowledgement", number)
	}
}

func TestListenWarnsWithoutSeed(t *testing.T) {
	udp := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10000}
	for _, test := range []struct {
		name     string
		local    net.Addr
		seed     string
		warnings int
	}{
		{name: "udp without seed", local: udp, warnings: 1},
		{name: "udp with seed", local: udp, seed: "secret"},
		{name: "inside another transport", local: &net.TCPAddr{IP: udp.IP, Port: udp.Port}},
	} {
		t.Run(test.name, func(t *testing.T) {
			count := func() (n int) {
				for _, entry := range log.Recent() {
					if strings.Contains(entry.Message, "[mKCP] "+test.local.String()+" has no seed") {
						n++
					}
				}
				return n
			}
			before := count()
			ln, err := Listen(context.Background(), newTestPacketConn(test.local), Config{Seed: test.seed})
			require.NoError(t, err)
			require.NoError(t, ln.Close())
			require.Equal(t, before+test.warnings, count())
		})
	}
}
