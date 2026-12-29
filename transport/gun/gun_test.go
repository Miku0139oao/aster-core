package gun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/httputils"
	"github.com/Miku0139oao/aster-core/component/ca"

	"github.com/metacubex/http"
	jlsTLS "github.com/metacubex/jls-tls"
	"github.com/metacubex/tls"
	"github.com/stretchr/testify/require"
)

const (
	testServiceName = "TestService"
	testTimeout     = 5 * time.Second
	// testHoldTime is how long a write is watched to make sure it stays blocked.
	testHoldTime = 200 * time.Millisecond
)

var emptyFrame = []byte{0x00, 0x00, 0x00, 0x00, 0x02, 0x0A, 0x00}

func newReadConn(source io.Reader) *Conn {
	return &Conn{
		initFn: func(*httputils.NetAddr) (io.ReadCloser, error) {
			return io.NopCloser(source), nil
		},
		writer: io.Discard,
	}
}

// frameWithLength returns a frame that announces payloadLen bytes and carries
// payload. The reader ignores the outer length.
func frameWithLength(payloadLen uint64, payload []byte) []byte {
	frame := []byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x0A}
	frame = binary.AppendUvarint(frame, payloadLen)
	return append(frame, payload...)
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func TestConnReadSkipsEmptyFrames(t *testing.T) {
	first := []byte("first payload")
	second := bytes.Repeat([]byte("second"), 100) // needs a two byte length

	var stream bytes.Buffer
	writer := &Conn{writer: &stream}
	for _, payload := range [][]byte{first, second} {
		// The limit applies to each run of empty frames, not to the stream.
		for range maxConsecutiveEmptyFrames - 1 {
			stream.Write(emptyFrame)
		}
		_, err := writer.Write(payload)
		require.NoError(t, err)
	}

	conn := newReadConn(&stream)
	buffer := make([]byte, 4)
	var got []byte
	for {
		n, err := conn.Read(buffer)
		got = append(got, buffer[:n]...)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.Positive(t, n)
	}
	require.Equal(t, append(bytes.Clone(first), second...), got)
}

// repeatReader supplies pattern forever and counts what was taken.
type repeatReader struct {
	pattern  []byte
	consumed int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.pattern[r.consumed%len(r.pattern)]
		r.consumed++
	}
	return len(p), nil
}

func TestConnReadRejectsTooManyEmptyFrames(t *testing.T) {
	source := &repeatReader{pattern: emptyFrame}
	n, err := newReadConn(source).Read(make([]byte, 16))
	require.ErrorIs(t, err, ErrInvalidLength)
	require.Zero(t, n)
	require.LessOrEqual(t, source.consumed, maxConsecutiveEmptyFrames*len(emptyFrame))
}

func TestConnReadRejectsOversizedFrame(t *testing.T) {
	payload := []byte("payload")
	for _, test := range []struct {
		name       string
		payloadLen uint64
	}{
		{"MaxInt32+1", math.MaxInt32 + 1},
		{"2^63", 1 << 63},
		{"2^64-1", math.MaxUint64},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := bytes.NewReader(frameWithLength(test.payloadLen, payload))
			n, err := newReadConn(source).Read(make([]byte, 16))
			require.ErrorIs(t, err, ErrInvalidLength)
			require.Zero(t, n)
			require.Equal(t, len(payload), source.Len(), "the payload must stay unread")
		})
	}

	t.Run("MaxInt32 is accepted", func(t *testing.T) {
		buffer := make([]byte, 16)
		n, err := newReadConn(bytes.NewReader(frameWithLength(math.MaxInt32, payload))).Read(buffer)
		require.NoError(t, err)
		require.Equal(t, payload, buffer[:n])
	})
}

func TestConnReadReportsTruncatedHeader(t *testing.T) {
	for _, test := range []struct {
		name   string
		stream []byte
		want   error
	}{
		{"no frame", nil, io.EOF},
		{"partial header", emptyFrame[:3], io.EOF},
		{"missing length", emptyFrame[:6], ErrInvalidLength},
	} {
		t.Run(test.name, func(t *testing.T) {
			n, err := newReadConn(bytes.NewReader(test.stream)).Read(make([]byte, 16))
			require.Equal(t, test.want, err)
			require.Zero(t, n)
		})
	}
}

// writeGate holds writes that contain marker until it is opened.
type writeGate struct {
	marker   []byte
	held     chan struct{} // closed when the first write is held
	heldOnce sync.Once
	opened   chan struct{}
	openOnce sync.Once
}

func newWriteGate(marker []byte) *writeGate {
	return &writeGate{marker: marker, held: make(chan struct{}), opened: make(chan struct{})}
}

func (g *writeGate) open() {
	g.openOnce.Do(func() { close(g.opened) })
}

type gatedConn struct {
	net.Conn
	gate *writeGate
}

func (c *gatedConn) Write(p []byte) (int, error) {
	if bytes.Contains(p, c.gate.marker) {
		c.gate.heldOnce.Do(func() { close(c.gate.held) })
		<-c.gate.opened
	}
	return c.Conn.Write(p)
}

func startTestServer(t *testing.T, connHandler func(net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Handler:   NewServerHandler(ServerOption{ServiceName: testServiceName, ConnHandler: connHandler}),
		Protocols: protocols,
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		require.ErrorIs(t, receive(t, served, "the server to stop"), http.ErrServerClosed)
	})
	return listener.Addr().String()
}

func newTestTransport(t *testing.T, dialFn DialFn) *Transport {
	t.Helper()
	transport := NewTransport(dialFn, nil, &Config{ServiceName: testServiceName, Host: "localhost"})
	t.Cleanup(func() { _ = transport.Close() })
	return transport
}

func TestConnWriteWaitsForTransport(t *testing.T) {
	greeting := []byte("server is ready")
	payload := []byte("last chunk before close")

	type upload struct {
		data []byte
		err  error
	}
	received := make(chan upload, 1)
	addr := startTestServer(t, func(conn net.Conn) {
		defer conn.Close()
		if _, err := conn.Write(greeting); err != nil {
			received <- upload{err: err}
			return
		}
		data := make([]byte, len(payload))
		n, err := io.ReadFull(conn, data)
		received <- upload{data: data[:n], err: err}
	})

	gate := newWriteGate(payload)
	transport := newTestTransport(t, func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		return &gatedConn{Conn: conn, gate: gate}, nil
	})
	conn, err := transport.Dial()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	t.Cleanup(gate.open) // runs first, so that no write is held during the other cleanups

	// With the response open, closing the conn resets the stream instead of
	// finishing the upload.
	read := make(chan error, 1)
	gotGreeting := make([]byte, len(greeting))
	go func() {
		_, err := io.ReadFull(conn, gotGreeting)
		read <- err
	}()
	require.NoError(t, receive(t, read, "the greeting"))
	require.Equal(t, greeting, gotGreeting)

	written := make(chan error, 1)
	go func() {
		_, err := conn.Write(payload)
		written <- err
	}()
	receive(t, gate.held, "the payload to reach the connection")
	select {
	case err := <-written:
		t.Fatalf("write returned while the payload was still being sent: %v", err)
	case <-time.After(testHoldTime):
	}

	gate.open()
	require.NoError(t, receive(t, written, "the write to return"))
	_ = conn.Close()

	got := receive(t, received, "the server to read the payload")
	require.NoError(t, got.err)
	require.Equal(t, payload, got.data)
}

func TestConnWriteReturnsDialError(t *testing.T) {
	dialErr := errors.New("dial failed")
	failDial := make(chan struct{})
	transport := newTestTransport(t, func(ctx context.Context, _, _ string) (net.Conn, error) {
		select {
		case <-failDial:
			return nil, dialErr
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	conn, err := transport.Dial()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	written := make(chan error, 1)
	write := func() {
		_, err := conn.Write([]byte("payload"))
		written <- err
	}

	go write() // starts while the dial is pending
	select {
	case err := <-written:
		t.Fatalf("write returned before the dial finished: %v", err)
	case <-time.After(testHoldTime):
	}
	close(failDial)
	require.ErrorIs(t, receive(t, written, "the pending write to return"), dialErr)

	go write() // starts after the dial failed
	require.ErrorIs(t, receive(t, written, "the later write to return"), dialErr)
}

func appendGunFrame(dst []byte, payload []byte) []byte {
	varLen := UVarintLen(uint64(len(payload)))
	header := make([]byte, 6+varLen)
	header[0] = 0x00
	binary.BigEndian.PutUint32(header[1:5], uint32(1+varLen+len(payload)))
	header[5] = 0x0A
	binary.PutUvarint(header[6:], uint64(len(payload)))
	dst = append(dst, header...)
	return append(dst, payload...)
}

func newTestConn(reader io.Reader) *Conn {
	return &Conn{
		reader: io.NopCloser(reader),
	}
}

func TestConnReadSkipsZeroLengthFrames(t *testing.T) {
	var wire []byte
	wire = appendGunFrame(wire, nil)
	wire = appendGunFrame(wire, nil)
	wire = appendGunFrame(wire, []byte("hello"))
	wire = appendGunFrame(wire, nil)
	wire = appendGunFrame(wire, []byte("world"))

	conn := newTestConn(bytes.NewReader(wire))
	buf := make([]byte, 16)

	n, err := conn.read(buf)
	if err != nil {
		t.Fatalf("first read error: %v", err)
	}
	if got := string(buf[:n]); got != "hello" {
		t.Fatalf("first read = %q, want %q", got, "hello")
	}

	n, err = conn.read(buf)
	if err != nil {
		t.Fatalf("second read error: %v", err)
	}
	if got := string(buf[:n]); got != "world" {
		t.Fatalf("second read = %q, want %q", got, "world")
	}

	if _, err = conn.read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("final read error = %v, want EOF", err)
	}
}

func TestConnReadRejectsOversizedPayloadLength(t *testing.T) {
	var wire []byte
	wire = append(wire, 0x00, 0x00, 0x00, 0x00, 0x02, 0x0A)
	wire = binary.AppendUvarint(wire, math.MaxUint64)
	// A well-formed frame follows; the old int conversion overflowed to a
	// negative remain and desynchronized into parsing this frame instead.
	wire = appendGunFrame(wire, []byte("abcd"))

	conn := newTestConn(bytes.NewReader(wire))
	buf := make([]byte, 16)
	if _, err := conn.read(buf); !errors.Is(err, ErrInvalidLength) {
		t.Fatalf("read error = %v, want %v", err, ErrInvalidLength)
	}
}

type jlsConnStub struct {
	net.Conn
	state jlsTLS.ConnectionState
}

func (c jlsConnStub) ConnectionState() jlsTLS.ConnectionState {
	return c.state
}

func TestNegotiatedALPNJLSConn(t *testing.T) {
	conn := jlsConnStub{state: jlsTLS.ConnectionState{NegotiatedProtocol: Http2NextProtoTLS}}
	if got := negotiatedALPN(conn); got != Http2NextProtoTLS {
		t.Fatalf("negotiatedALPN = %q, want %q", got, Http2NextProtoTLS)
	}

	conn.state.NegotiatedProtocol = "http/1.1"
	if got := negotiatedALPN(conn); got != "http/1.1" {
		t.Fatalf("negotiatedALPN = %q, want %q", got, "http/1.1")
	}
}

func startTestHTTPServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	certPEM, keyPEM, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("generate certificate: %v", err)
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		_ = ln.Close()
		t.Fatalf("parse certificate: %v", err)
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Handler:   handler,
		Protocols: protocols,
	}
	tlsListener := tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{Http2NextProtoTLS},
	})
	done := make(chan error, 1)
	go func() {
		done <- server.Serve(tlsListener)
	}()
	t.Cleanup(func() {
		_ = server.Close()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				t.Errorf("test HTTP server error: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("timed out waiting for test HTTP server")
		}
	})
	return ln.Addr().String()
}

func TestTransportDialRejectsNonGRPCResponse(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		want        string
	}{
		{
			name:        "not_found",
			status:      http.StatusNotFound,
			contentType: "text/html",
			want:        "404",
		},
		{
			name:        "ok_html",
			status:      http.StatusOK,
			contentType: "text/html",
			want:        "text/html",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addr := startTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("<html>not a gun endpoint</html>"))
			}))
			dialFn := func(ctx context.Context, network, addr string) (net.Conn, error) {
				rawConn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				conn := tls.Client(rawConn, &tls.Config{
					InsecureSkipVerify: true,
					NextProtos:         []string{Http2NextProtoTLS},
				})
				if err := conn.HandshakeContext(ctx); err != nil {
					_ = rawConn.Close()
					return nil, err
				}
				return conn, nil
			}
			transport := NewTransport(dialFn, nil, &Config{Host: addr})
			defer transport.Close()

			conn, err := transport.Dial()
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err = conn.Read(make([]byte, 16)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("read error = %v, want containing %q", err, tc.want)
			}
		})
	}
}
