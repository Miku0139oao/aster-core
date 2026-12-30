package mkcp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	ln, err := Listen(ctx, pc, Config{})
	require.NoError(t, err)
	defer ln.Close()

	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		_, err = io.Copy(conn, conn)
		serverErr <- err
	}()

	raw, err := net.Dial("udp", ln.Addr().String())
	require.NoError(t, err)
	conn, err := Dial(ctx, raw, Config{})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	payload := bytes.Repeat([]byte("x"), 64*1024)
	_, err = conn.Write(payload)
	require.NoError(t, err)
	got := make([]byte, len(payload))
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	require.Equal(t, payload, got)
}

func TestFullDuplex(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	ln, err := Listen(ctx, pc, Config{})
	require.NoError(t, err)
	defer ln.Close()

	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		payload := bytes.Repeat([]byte("s"), 128*1024)
		readErr := make(chan error, 1)
		go func() {
			got := make([]byte, 128*1024)
			_, err := io.ReadFull(conn, got)
			if err == nil {
				err = requirePayload(got, 'c')
			}
			readErr <- err
		}()
		_, err = conn.Write(payload)
		if err != nil {
			serverErr <- err
			return
		}
		serverErr <- <-readErr
	}()

	raw, err := net.Dial("udp", ln.Addr().String())
	require.NoError(t, err)
	conn, err := Dial(ctx, raw, Config{})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	readErr := make(chan error, 1)
	go func() {
		got := make([]byte, 128*1024)
		_, err := io.ReadFull(conn, got)
		if err == nil {
			err = requirePayload(got, 's')
		}
		readErr <- err
	}()
	_, err = conn.Write(bytes.Repeat([]byte("c"), 128*1024))
	require.NoError(t, err)
	require.NoError(t, <-readErr)
	require.NoError(t, <-serverErr)
}

func TestRoundTripHeaders(t *testing.T) {
	for _, header := range []string{"srtp", "utp", "wechat-video", "dtls", "wireguard"} {
		t.Run(header, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			require.NoError(t, err)
			ln, err := Listen(ctx, pc, Config{Header: header})
			require.NoError(t, err)
			defer ln.Close()

			serverErr := make(chan error, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					serverErr <- err
					return
				}
				defer conn.Close()
				require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
				_, err = io.Copy(conn, conn)
				serverErr <- err
			}()

			raw, err := net.Dial("udp", ln.Addr().String())
			require.NoError(t, err)
			conn, err := Dial(ctx, raw, Config{Header: header})
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

			payload := bytes.Repeat([]byte("h"), 32*1024)
			_, err = conn.Write(payload)
			require.NoError(t, err)
			got := make([]byte, len(payload))
			_, err = io.ReadFull(conn, got)
			require.NoError(t, err)
			require.Equal(t, payload, got)
		})
	}
}

func TestConfigClampsTTI(t *testing.T) {
	for _, test := range []struct{ tti, want uint32 }{
		{0, defaultTTI},
		{1, minTTI},
		{minTTI - 1, minTTI},
		{minTTI, minTTI},
		{50, 50},
		{maxTTI, maxTTI},
		{maxTTI + 1, maxTTI},
		{math.MaxUint32, maxTTI},
	} {
		cfg := Config{TTI: test.tti}
		require.Equal(t, test.want, cfg.tti(), "tti %d", test.tti)
		require.GreaterOrEqual(t, cfg.sendingInFlightSize(), uint32(8))
		require.GreaterOrEqual(t, cfg.receivingInFlightSize(), uint32(8))

		// An out-of-range value must not keep a listener or proxy from starting.
		ln, err := Listen(context.Background(), newTestPacketConn(&net.TCPAddr{}), cfg)
		require.NoError(t, err, "listen with %d", test.tti)
		require.NoError(t, ln.Close())
	}
}

func lastAck(t *testing.T, segments []segment) *ackSegment {
	t.Helper()
	var last *ackSegment
	for _, seg := range segments {
		if ack, ok := seg.(*ackSegment); ok {
			last = ack
		}
	}
	require.NotNil(t, last)
	return last
}

func TestReceiverStopsAtWindow(t *testing.T) {
	const (
		segmentSize = 1024
		buffered    = 4
	)
	cfg := Config{TTI: 10, DownlinkCapacity: 1, ReadBuffer: buffered * segmentSize}
	window := cfg.receivingInFlightSize()

	// chunk returns the segments from up to but not including to, and their data.
	chunk := func(from, to uint32) (segments []segment, payload []byte) {
		for number := from; number < to; number++ {
			data := bytes.Repeat([]byte{byte(number)}, segmentSize)
			segments = append(segments, &dataSegment{conv: 1, number: number, payload: data})
			payload = append(payload, data...)
		}
		return segments, payload
	}
	// fill returns a Conn that cannot take more, and the data it has accepted.
	fill := func(t *testing.T) (*Conn, *segmentRecorder, []byte) {
		conn, recorder := newIdleConn(t, cfg)
		conn.verified.Store(true)
		segments, _ := chunk(0, buffered+window+4)
		conn.Input(segments)
		require.Len(t, conn.readBuf, buffered*segmentSize)
		require.Len(t, conn.recvCache, int(window))
		require.Equal(t, uint32(buffered), conn.recvNext)
		_, accepted := chunk(0, buffered+window)
		return conn, recorder, accepted
	}

	t.Run("continues after reading", func(t *testing.T) {
		conn, recorder, accepted := fill(t)
		conn.flush()
		require.Equal(t, buffered+window, lastAck(t, recorder.take()).receivingWindow)

		// The peer confirms the acknowledgements, so that none is pending.
		conn.Input([]segment{&cmdOnlySegment{conv: 1, cmd: commandPing, sendingNext: buffered + window}})
		conn.flush()
		recorder.take()
		require.Empty(t, conn.ackList)

		got := make([]byte, len(accepted))
		_, err := io.ReadFull(conn, got)
		require.NoError(t, err)
		require.Equal(t, accepted, got)
		require.Nil(t, conn.readBuf)

		// Reading alone tells the peer about the new window, but only once.
		conn.flush()
		ack := lastAck(t, recorder.take())
		require.Empty(t, ack.numberList)
		require.Equal(t, buffered+window, ack.receivingNext)
		require.Equal(t, buffered+2*window, ack.receivingWindow)
		conn.flush()
		require.Empty(t, recorder.take())

		segments, next := chunk(buffered+window, buffered+2*window)
		conn.Input(segments)
		got = make([]byte, len(next))
		_, err = io.ReadFull(conn, got)
		require.NoError(t, err)
		require.Equal(t, next, got)
	})

	t.Run("peer closes while full", func(t *testing.T) {
		conn, _, accepted := fill(t)
		conn.Input([]segment{&cmdOnlySegment{conv: 1, cmd: commandTerminate}})
		age(conn, 5*time.Second)
		conn.flush()
		age(conn, 9*time.Second)
		conn.flush()
		require.True(t, isTerminated(conn))

		got, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, accepted, got)
	})
}

// pipePacketConn turns one end of a net.Pipe into a net.PacketConn with a
// single peer. The pipe keeps the boundaries of the packets.
type pipePacketConn struct {
	net.Conn
}

func (c pipePacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := c.Conn.Read(b)
	return n, testAddr(1), err
}

func (c pipePacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	return c.Conn.Write(b)
}

// newTestPair connects a client to a server inside a synctest bubble. Both
// sides have exchanged data, so the server regards the client as verified.
func newTestPair(t *testing.T, cfg Config) (client, server *Conn, closePair func()) {
	t.Helper()
	near, far := net.Pipe()
	ln, err := Listen(context.Background(), pipePacketConn{Conn: far}, cfg)
	require.NoError(t, err)
	client, err = Dial(context.Background(), near, cfg)
	require.NoError(t, err)

	greeting := []byte("hello")
	_, err = client.Write(greeting)
	require.NoError(t, err)
	accepted, err := ln.Accept()
	require.NoError(t, err)
	server = accepted.(*Conn)
	got := make([]byte, len(greeting))
	_, err = io.ReadFull(server, got)
	require.NoError(t, err)
	_, err = server.Write(got)
	require.NoError(t, err)
	_, err = io.ReadFull(client, got)
	require.NoError(t, err)
	return client, server, func() {
		client.terminate()
		_ = ln.Close()
	}
}

func randomPayload(size int) []byte {
	payload := make([]byte, size)
	_, _ = rand.New(rand.NewSource(1)).Read(payload)
	return payload
}

func requireBoundedReadBuffer(t *testing.T, c *Conn) {
	t.Helper()
	c.mu.Lock()
	buffered := len(c.readBuf)
	c.mu.Unlock()
	require.LessOrEqual(t, buffered, int(c.cfg.readBuffer())+c.mss)
}

func TestLargeTransferCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server, closePair := newTestPair(t, Config{ReadBuffer: 64 * 1024})
		defer closePair()

		payload := randomPayload(4 * 1024 * 1024)
		writeErr := make(chan error, 1)
		go func() {
			_, err := client.Write(payload)
			if err == nil {
				err = client.Close()
			}
			writeErr <- err
		}()

		got := make([]byte, 0, len(payload))
		buf := make([]byte, 32*1024)
		for {
			// Read only after the sender got as far as it can without a reader.
			synctest.Wait()
			requireBoundedReadBuffer(t, server)
			n, err := server.Read(buf)
			got = append(got, buf[:n]...)
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
		}
		require.NoError(t, <-writeErr)
		require.Len(t, got, len(payload))
		require.True(t, bytes.Equal(payload, got), "the received data differs")
	})
}

func TestStalledReaderKeepsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := Config{DownlinkCapacity: 1, ReadBuffer: 64 * 1024, WriteBuffer: 256 * 1024}
		client, server, closePair := newTestPair(t, cfg)
		defer closePair()

		payload := randomPayload(1024 * 1024)
		writeErr := make(chan error, 1)
		go func() {
			_, err := client.Write(payload)
			writeErr <- err
		}()

		// The clock of the bubble moves on; nothing really waits for a minute.
		time.Sleep(time.Minute)
		requireBoundedReadBuffer(t, server)
		select {
		case err := <-writeErr:
			t.Fatalf("the writer was not held back: %v", err)
		default:
		}

		got := make([]byte, len(payload))
		_, err := io.ReadFull(server, got)
		require.NoError(t, err)
		require.True(t, bytes.Equal(payload, got), "the received data differs")
		require.NoError(t, <-writeErr)
	})
}

func TestCloseWaitsForSlowReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := Config{DownlinkCapacity: 1, ReadBuffer: 64 * 1024}
		client, server, closePair := newTestPair(t, cfg)
		defer closePair()

		payload := randomPayload(1024 * 1024)
		_, err := client.Write(payload)
		require.NoError(t, err)
		require.NoError(t, client.Close())

		// 32 KiB per second of the bubble's clock takes about half a minute.
		got := make([]byte, 0, len(payload))
		buf := make([]byte, 32*1024)
		for {
			time.Sleep(time.Second)
			n, err := server.Read(buf)
			got = append(got, buf[:n]...)
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
		}
		require.Len(t, got, len(payload))
		require.True(t, bytes.Equal(payload, got), "the received data differs")
	})
}

func requirePayload(payload []byte, want byte) error {
	for i, got := range payload {
		if got != want {
			return fmt.Errorf("unexpected byte at %d: got %q, want %q", i, got, want)
		}
	}
	return nil
}

func newTestConn() *Conn {
	return &Conn{
		created:       time.Now(),
		state:         stateActive,
		recvCache:     make(map[uint32]*dataSegment),
		ackSet:        make(map[uint32]struct{}),
		remoteRecvWin: 32,
		readNotify:    make(chan struct{}),
		writeNotify:   make(chan struct{}),
		flushNotify:   make(chan struct{}, 1),
		done:          make(chan struct{}),
	}
}

func TestAckListDeduplicatesAndIsBounded(t *testing.T) {
	c := newTestConn()
	for i := 0; i < 10000; i++ {
		c.Input([]segment{&dataSegment{conv: c.conv, number: 1, payload: []byte("x")}})
	}
	c.mu.Lock()
	require.Len(t, c.ackList, 1)
	require.Len(t, c.recvCache, 1)
	c.mu.Unlock()

	cfg := Config{DownlinkCapacity: 100}
	c2 := newTestConn()
	c2.cfg = cfg
	window := cfg.receivingInFlightSize()
	for number := uint32(1); number < window; number++ {
		c2.Input([]segment{&dataSegment{conv: c2.conv, number: number, payload: []byte("x")}})
	}
	c2.mu.Lock()
	require.Len(t, c2.ackList, int(window-1))
	require.True(t, uint32(len(c2.ackList)) < window+1)
	c2.mu.Unlock()
}

func TestAckListRetransmitBudgetAndFlushCap(t *testing.T) {
	cfg := Config{DownlinkCapacity: 100}
	c := newTestConn()
	c.cfg = cfg
	window := cfg.receivingInFlightSize()
	require.Greater(t, window, uint32(128*maxAckSegmentsPerFlush))
	for number := uint32(1); number < window; number++ {
		c.Input([]segment{&dataSegment{conv: c.conv, number: number, payload: []byte("x")}})
	}

	c.mu.Lock()
	require.Equal(t, int(window-1), len(c.ackList))
	flushedNumbers := 0
	segments := c.flushAcksLocked(100)
	require.LessOrEqual(t, len(segments), maxAckSegmentsPerFlush)
	for _, seg := range segments {
		flushedNumbers += len(seg.(*ackSegment).numberList)
	}
	require.LessOrEqual(t, flushedNumbers, 128*maxAckSegmentsPerFlush)
	c.mu.Unlock()

	// The peer never advances sendingNext; the retransmit budget must still
	// drain the ack list.
	current := uint32(100)
	for i := 0; i < 32 && len(c.ackList) > 0; i++ {
		current += 1000
		c.mu.Lock()
		segments = c.flushAcksLocked(current)
		c.mu.Unlock()
		require.LessOrEqual(t, len(segments), maxAckSegmentsPerFlush)
	}
	require.Empty(t, c.ackList)
}

func TestCumulativeAckProcessedAfterSelectiveAcks(t *testing.T) {
	c := newTestConn()
	c.sendNext = 3
	c.firstUnacked = 0
	for n := uint32(0); n < 3; n++ {
		c.sendWindow = append(c.sendWindow, &dataSegment{number: n, transmit: 1})
	}
	c.totalInFlightSize = 3
	c.created = time.Now().Add(-time.Second)
	current := c.elapsed()
	c.Input([]segment{&ackSegment{conv: c.conv, receivingNext: 3, timestamp: current - 20, numberList: []uint32{0, 1, 2}}})
	require.Empty(t, c.sendWindow)
	require.Zero(t, c.totalInFlightSize)
	require.NotZero(t, c.srtt)

	c2 := newTestConn()
	c2.sendNext = 2
	c2.sendWindow = []*dataSegment{{number: 0, transmit: 1}, {number: 1, transmit: 1}}
	c2.totalInFlightSize = 2
	c2.Input([]segment{&ackSegment{conv: c2.conv, receivingNext: 2}})
	require.Empty(t, c2.sendWindow)
	require.Zero(t, c2.totalInFlightSize)
}

func TestInFlightSizeWithLargeTTI(t *testing.T) {
	cfg := Config{TTI: 1500}
	require.NotPanics(t, func() {
		_ = cfg.sendingInFlightSize()
		_ = cfg.receivingInFlightSize()
	})
	require.Equal(t, uint32(maxTTI), cfg.tti())
	require.Equal(t, uint32(1), cfg.ticksPerSecond())
	require.GreaterOrEqual(t, cfg.sendingInFlightSize(), uint32(8))
}

func TestFreshSegmentDueAfterLongUptime(t *testing.T) {
	c := newTestConn()
	c.created = time.Now().Add(-time.Duration(uint64(0x80000000)) * time.Millisecond)
	c.sendNext = 1
	c.sendWindow = []*dataSegment{{number: 0, payload: []byte("x")}}
	current := c.elapsed()
	require.GreaterOrEqual(t, current, uint32(0x80000000))
	segments := c.flushSendLocked(current)
	require.Len(t, segments, 1)
	require.Equal(t, uint32(1), segments[0].(*dataSegment).transmit)
	require.Equal(t, uint32(1), c.totalInFlightSize)
}

type closerTestAddr struct {
	closed atomic.Bool
}

func (a *closerTestAddr) Network() string { return "test" }
func (a *closerTestAddr) String() string  { return "closer-test:1" }
func (a *closerTestAddr) Close() error {
	a.closed.Store(true)
	return nil
}

type closerTestPacketConn struct {
	closed chan struct{}
	once   sync.Once
}

func newCloserTestPacketConn() *closerTestPacketConn {
	return &closerTestPacketConn{closed: make(chan struct{})}
}

func (c *closerTestPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closed
	return 0, nil, net.ErrClosed
}

func (c *closerTestPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return len(p), nil
}

func (c *closerTestPacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *closerTestPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}

func (c *closerTestPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *closerTestPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *closerTestPacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestListenerClosesAddrSessionOnTerminate(t *testing.T) {
	pc := newCloserTestPacketConn()
	ln, err := Listen(context.Background(), pc, Config{})
	require.NoError(t, err)
	defer ln.Close()

	var buf bytes.Buffer
	w := packetWriter{security: newSimpleAuthenticator(), writer: &buf}
	require.NoError(t, w.writeSegment(&dataSegment{conv: 7, payload: []byte("x")}))

	addr := &closerTestAddr{}
	ln.onReceive(buf.Bytes(), addr)
	var conn *Conn
	select {
	case accepted := <-ln.accept:
		conn = accepted.(*Conn)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for accepted connection")
	}
	require.False(t, addr.closed.Load())
	conn.terminate()
	require.True(t, addr.closed.Load())
	require.Empty(t, ln.sessions)
}
