package mkcp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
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
