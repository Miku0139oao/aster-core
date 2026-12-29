package net

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	stdnet "net"
	"os"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// clientHelloTestRecord returns a TLS record.
func clientHelloTestRecord(recordType byte, payload ...byte) []byte {
	record := make([]byte, tlsRecordHeaderLen, tlsRecordHeaderLen+len(payload))
	record[0] = recordType
	record[1] = tlsRecordMajorVersion
	record[2] = 0x01
	binary.BigEndian.PutUint16(record[3:], uint16(len(payload)))
	return append(record, payload...)
}

// clientHelloRecord returns a TLS handshake record with size bytes of payload.
func clientHelloRecord(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i)
	}
	return clientHelloTestRecord(TLSRecordHandshake, payload...)
}

// clientHelloMessage returns a handshake message with size bytes behind its header.
func clientHelloMessage(size int) []byte {
	message := make([]byte, 4+size)
	message[0] = 1
	message[1], message[2], message[3] = byte(size>>16), byte(size>>8), byte(size)
	return message
}

// clientHelloReadRecord reads one TLS record of any type, as the zero
// ClientHelloRule says.
func clientHelloReadRecord(conn stdnet.Conn) error {
	var header [tlsRecordHeaderLen]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return err
	}
	_, err := io.ReadFull(conn, make([]byte, binary.BigEndian.Uint16(header[3:])))
	return err
}

// clientHelloServe passes one end of a pipe through a listener that uses handle
// and returns both ends. A connection returned by handle arrives on accepted,
// which is closed without a value when there is none.
func clientHelloServe(t *testing.T, handle func(context.Context, stdnet.Conn) (stdnet.Conn, error)) (client, server stdnet.Conn, accepted <-chan stdnet.Conn) {
	t.Helper()
	base := newFakeListener()
	listener := NewHandleContextListener(context.Background(), base, handle, nil)
	server, client = stdnet.Pipe()
	base.connections <- server
	results := make(chan stdnet.Conn, 1)
	go func() {
		defer close(results)
		if conn, err := listener.Accept(); err == nil {
			results <- conn
		}
	}()
	t.Cleanup(func() {
		_ = client.Close()
		_ = listener.Close()
	})
	return client, server, results
}

func clientHelloExpectTimeout(t *testing.T, sent []byte) {
	t.Helper()
	handlerErr := make(chan error, 1)
	client, _, _ := clientHelloServe(t, func(_ context.Context, conn stdnet.Conn) (stdnet.Conn, error) {
		err := clientHelloReadRecord(conn)
		handlerErr <- err
		return conn, err
	})
	start := time.Now()
	if len(sent) > 0 {
		_, err := client.Write(sent)
		require.NoError(t, err)
	}
	_, err := client.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, HandshakeTimeout, time.Since(start))
	require.ErrorIs(t, <-handlerErr, os.ErrDeadlineExceeded)
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clientHelloExpectTimeout(t, nil)
	})
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	hello := clientHelloRecord(300)
	for _, sent := range []int{1, tlsRecordHeaderLen - 1, tlsRecordHeaderLen, len(hello) / 2, len(hello) - 1} {
		t.Run(fmt.Sprintf("%d of %d bytes", sent, len(hello)), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clientHelloExpectTimeout(t, hello[:sent])
			})
		})
	}

	// The handler waits for the payload whatever the header says, and so must the
	// deadline.
	for _, test := range []struct {
		name string
		sent []byte
	}{
		{name: "not TLS", sent: []byte("GET / HTTP/1.1\r\n\r\n")},
		{name: "other record type", sent: []byte{TLSRecordApplicationData, 0x03, 0x03, 0x40, 0x00}},
		{name: "other version", sent: []byte{TLSRecordHandshake, 0x02, 0x00, 0x01, 0x2c}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clientHelloExpectTimeout(t, test.sent)
			})
		})
	}
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	for _, test := range []struct {
		name         string
		sent         []byte
		authenticate func(stdnet.Conn) error
	}{
		{name: "after the client hello", sent: clientHelloRecord(300), authenticate: clientHelloReadRecord},
		{name: "before the client hello", authenticate: func(stdnet.Conn) error { return nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server, accepted := clientHelloServe(t, func(ctx context.Context, conn stdnet.Conn) (stdnet.Conn, error) {
					if _, limited := ctx.Deadline(); limited {
						return nil, errors.New("handler context has a deadline")
					}
					if err := test.authenticate(conn); err != nil {
						return nil, err
					}
					return conn, nil
				})
				if len(test.sent) > 0 {
					_, err := client.Write(test.sent)
					require.NoError(t, err)
				}
				conn := <-accepted
				require.NotNil(t, conn)

				time.Sleep(4 * HandshakeTimeout)

				go func() { _, _ = client.Write([]byte("ping")) }()
				request := make([]byte, 4)
				_, err := io.ReadFull(conn, request)
				require.NoError(t, err)
				require.Equal(t, "ping", string(request))

				go func() { _, _ = conn.Write([]byte("pong")) }()
				response := make([]byte, 4)
				_, err = io.ReadFull(client, response)
				require.NoError(t, err)
				require.Equal(t, "pong", string(response))

				require.Same(t, server, UnwrapReader(conn))
				require.Same(t, server, UnwrapWriter(conn))
			})
		})
	}
}

// clientHelloStubConn serves reads from reader and records its read deadline. It
// has no lock of its own: clientHelloConn must not change the deadline
// concurrently.
type clientHelloStubConn struct {
	stdnet.Conn
	reader   io.Reader
	deadline time.Time
	changes  int
}

func (c *clientHelloStubConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (c *clientHelloStubConn) SetReadDeadline(deadline time.Time) error {
	c.deadline = deadline
	c.changes++
	return nil
}

func TestClientHelloConnClearsDeadlineAfterFirstRecord(t *testing.T) {
	const (
		payloadLen = 300 // needs both bytes of the length field
		never      = math.MaxInt
	)
	var (
		// The handler reads one complete record.
		record = ClientHelloRule{}
		// The handler relays while it reads.
		relay = ClientHelloRule{HeaderEndsWait: NotTLSHandshake}
		// The handler is a TLS server.
		server = ClientHelloRule{
			HeaderEndsWait: func(header TLSRecordHeader) bool {
				return header.Type() != TLSRecordHandshake && header.Type() != TLSRecordAlert
			},
			WholeMessage: true,
		}

		request      = []byte("GET / HTTP/1.1\r\n\r\n")
		otherVersion = []byte{TLSRecordHandshake, 0x02, 0x00, 0x01, 0x2c, 1, 2, 3, 4}
		next         = clientHelloRecord(20)

		message    = clientHelloMessage(payloadLen)
		hello      = clientHelloTestRecord(TLSRecordHandshake, message...)
		fragmented = slices.Concat(
			clientHelloTestRecord(TLSRecordHandshake, message[:1]...),
			clientHelloTestRecord(TLSRecordHandshake, message[1:3]...),
			clientHelloTestRecord(TLSRecordHandshake, message[3:100]...),
			clientHelloTestRecord(TLSRecordHandshake, message[100:]...),
		)
		warning     = clientHelloTestRecord(TLSRecordAlert, 1, 90)
		fatal       = clientHelloTestRecord(TLSRecordAlert, 2, 40)
		closeNotify = clientHelloTestRecord(TLSRecordAlert, 1, 0)
		shortAlert  = clientHelloTestRecord(TLSRecordAlert, 1)
	)
	for _, test := range []struct {
		name      string
		rule      ClientHelloRule
		stream    []byte
		clearedAt int
	}{
		{name: "record/client hello", rule: record, stream: slices.Concat(hello, next), clearedAt: len(hello)},
		{name: "record/fragment", rule: record, stream: fragmented, clearedAt: tlsRecordHeaderLen + 1},
		{name: "record/empty record", rule: record, stream: slices.Concat(clientHelloRecord(0), next), clearedAt: tlsRecordHeaderLen},
		{name: "record/other record type", rule: record, stream: slices.Concat(warning, next), clearedAt: len(warning)},
		{name: "record/not TLS", rule: record, stream: request, clearedAt: never},
		{name: "record/other version", rule: record, stream: otherVersion, clearedAt: never},

		{name: "relay/client hello", rule: relay, stream: slices.Concat(hello, next), clearedAt: len(hello)},
		{name: "relay/empty record", rule: relay, stream: slices.Concat(clientHelloRecord(0), next), clearedAt: tlsRecordHeaderLen},
		{name: "relay/incomplete record", rule: relay, stream: hello[:len(hello)-1], clearedAt: never},
		{name: "relay/not TLS", rule: relay, stream: request, clearedAt: tlsRecordHeaderLen},
		{name: "relay/other version", rule: relay, stream: otherVersion, clearedAt: tlsRecordHeaderLen},

		{name: "server/client hello", rule: server, stream: slices.Concat(hello, next), clearedAt: len(hello)},
		{name: "server/fragments", rule: server, stream: slices.Concat(fragmented, next), clearedAt: len(fragmented)},
		{name: "server/incomplete fragment", rule: server, stream: fragmented[:len(fragmented)-1], clearedAt: never},
		{
			name: "server/incomplete message",
			rule: server,
			stream: slices.Concat(
				clientHelloTestRecord(TLSRecordHandshake, message[:2]...),
				clientHelloTestRecord(TLSRecordHandshake, message[2:len(message)-1]...),
			),
			clearedAt: never,
		},
		{
			name: "server/more than the message in one record",
			rule: server,
			stream: slices.Concat(
				clientHelloTestRecord(TLSRecordHandshake, slices.Concat(message, make([]byte, 20))...),
				next,
			),
			clearedAt: len(hello) + 20,
		},
		{name: "server/message of the maximum length", rule: server, stream: clientHelloTestRecord(TLSRecordHandshake, 1, 1, 0, 0), clearedAt: never},
		{
			name:      "server/message over the maximum length",
			rule:      server,
			stream:    slices.Concat(clientHelloTestRecord(TLSRecordHandshake, 1, 1, 0, 1), next),
			clearedAt: tlsRecordHeaderLen + 4,
		},
		{name: "server/empty record", rule: server, stream: slices.Concat(clientHelloRecord(0), next), clearedAt: tlsRecordHeaderLen},
		{name: "server/warning", rule: server, stream: warning, clearedAt: never},
		{
			name:      "server/warnings around a fragment",
			rule:      server,
			stream:    slices.Concat(warning, fragmented[:tlsRecordHeaderLen+1], warning, fragmented[tlsRecordHeaderLen+1:], next),
			clearedAt: 2*len(warning) + len(fragmented),
		},
		{
			name:      "server/too many warnings",
			rule:      server,
			stream:    bytes.Repeat(warning, tlsMaxIgnoredAlerts+2),
			clearedAt: (tlsMaxIgnoredAlerts + 1) * len(warning),
		},
		{name: "server/fatal alert", rule: server, stream: slices.Concat(fatal, next), clearedAt: len(fatal)},
		{name: "server/close notify", rule: server, stream: slices.Concat(closeNotify, next), clearedAt: len(closeNotify)},
		{name: "server/malformed alert", rule: server, stream: slices.Concat(shortAlert, next), clearedAt: len(shortAlert)},
		{name: "server/incomplete alert", rule: server, stream: fatal[:tlsRecordHeaderLen], clearedAt: never},
		{name: "server/not TLS", rule: server, stream: request, clearedAt: tlsRecordHeaderLen},
	} {
		for _, size := range []int{1, 2, 3, 4, 5, 6, 64, tlsRecordHeaderLen + payloadLen, 1024} {
			t.Run(fmt.Sprintf("%s in reads of %d", test.name, size), func(t *testing.T) {
				raw := &clientHelloStubConn{reader: bytes.NewReader(test.stream)}
				conn := newClientHelloConn(raw, HandshakeTimeout, test.rule)
				require.False(t, raw.deadline.IsZero())

				var got []byte
				buffer := make([]byte, size)
				for {
					n, err := conn.Read(buffer)
					got = append(got, buffer[:n]...)
					cleared := len(got) >= test.clearedAt
					require.Equal(t, cleared, raw.deadline.IsZero(), "after %d bytes", len(got))
					require.Equal(t, cleared, conn.ReaderReplaceable(), "after %d bytes", len(got))
					if errors.Is(err, io.EOF) {
						break
					}
					require.NoError(t, err)
				}
				require.Equal(t, test.stream, got)

				conn.finish()
				require.Equal(t, 2, raw.changes, "the deadline must be set once and cleared once")
			})
		}
	}
}

func TestClientHelloConnLeavesForeignDeadline(t *testing.T) {
	for _, test := range []struct {
		name string
		set  func(stdnet.Conn, time.Time) error
	}{
		{name: "SetDeadline", set: stdnet.Conn.SetDeadline},
		{name: "SetReadDeadline", set: stdnet.Conn.SetReadDeadline},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, client := stdnet.Pipe()
				defer client.Close()
				defer server.Close()
				conn := newClientHelloConn(server, HandshakeTimeout, ClientHelloRule{})

				const timeout = time.Hour
				start := time.Now()
				require.NoError(t, test.set(conn, start.Add(timeout)))

				// Neither a complete ClientHello nor the end of the handshake
				// may clear the deadline that is in place now.
				go func() { _, _ = client.Write(clientHelloRecord(300)) }()
				require.NoError(t, clientHelloReadRecord(conn))
				conn.finish()

				_, err := conn.Read(make([]byte, 1))
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				require.Equal(t, timeout, time.Since(start))
			})
		})
	}
}

func TestClientHelloConnLeavesConcurrentForeignDeadline(t *testing.T) {
	deadline := time.Now().Add(time.Hour)
	hello := clientHelloRecord(0)
	for range 1000 {
		raw := &clientHelloStubConn{reader: bytes.NewReader(hello)}
		conn := newClientHelloConn(raw, HandshakeTimeout, ClientHelloRule{})
		var group sync.WaitGroup
		group.Go(func() { _, _ = conn.Read(make([]byte, len(hello))) })
		group.Go(func() { _ = conn.SetReadDeadline(deadline) })
		group.Wait()
		require.Equal(t, deadline, raw.deadline)
	}
}

func TestClientHelloConnCloseWrite(t *testing.T) {
	t.Run("half-closes the underlying connection", func(t *testing.T) {
		listener, err := stdnet.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer listener.Close()
		client, err := stdnet.Dial("tcp", listener.Addr().String())
		require.NoError(t, err)
		defer client.Close()
		require.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))
		server, err := listener.Accept()
		require.NoError(t, err)
		defer server.Close()

		conn := newClientHelloConn(server, HandshakeTimeout, ClientHelloRule{})
		_, err = io.WriteString(conn, "last words")
		require.NoError(t, err)
		require.NoError(t, conn.CloseWrite())
		received, err := io.ReadAll(client)
		require.NoError(t, err)
		require.Equal(t, "last words", string(received))

		_, err = io.WriteString(client, "reply")
		require.NoError(t, err)
		reply := make([]byte, 5)
		_, err = io.ReadFull(conn, reply)
		require.NoError(t, err)
		require.Equal(t, "reply", string(reply))
	})

	t.Run("closes a connection without half-close", func(t *testing.T) {
		server, client := stdnet.Pipe()
		defer client.Close()
		conn := newClientHelloConn(server, HandshakeTimeout, ClientHelloRule{})
		require.NoError(t, conn.CloseWrite())
		_, err := client.Write([]byte{1})
		require.ErrorIs(t, err, io.ErrClosedPipe)
	})
}

func TestClientHelloConnExposesUnderlyingConn(t *testing.T) {
	listener, err := stdnet.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	client, err := stdnet.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer client.Close()

	conn := newClientHelloConn(client, HandshakeTimeout, ClientHelloRule{})
	socket, found := FindUpstream[syscall.Conn](conn, nil)
	require.True(t, found)
	require.Same(t, client, socket)
	require.Same(t, client, UnwrapWriter(conn))

	// Reads must not bypass the wrapper while it is still counting.
	require.Same(t, conn, UnwrapReader(conn))
	conn.finish()
	require.Same(t, client, UnwrapReader(conn))
}
