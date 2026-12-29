package gun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"

	"github.com/metacubex/http"
	jlsTLS "github.com/metacubex/jls-tls"
	"github.com/metacubex/tls"
)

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

func TestConnReadZeroLengthFramesDoNotRecurse(t *testing.T) {
	prev := debug.SetMaxStack(8 << 20)
	defer debug.SetMaxStack(prev)

	const frames = 500_000
	empty := []byte{0x00, 0x00, 0x00, 0x00, 0x02, 0x0A, 0x00}
	wire := make([]byte, 0, frames*len(empty)+16)
	for i := 0; i < frames; i++ {
		wire = append(wire, empty...)
	}
	wire = appendGunFrame(wire, []byte("done"))

	conn := newTestConn(bytes.NewReader(wire))
	buf := make([]byte, 8)
	n, err := conn.read(buf)
	if err != nil {
		t.Fatalf("read error: %v", err)
	}
	if got := string(buf[:n]); got != "done" {
		t.Fatalf("read = %q, want %q", got, "done")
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
