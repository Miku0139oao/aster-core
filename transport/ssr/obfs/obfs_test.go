package obfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"net"
	"testing"
	"time"
)

var errFakeWrite = errors.New("fake write error")

// scriptedConn serves Read calls from a queue of chunks and records every
// Write call separately.
type scriptedConn struct {
	chunks     [][]byte
	writes     [][]byte
	writeErrAt int
}

func (c *scriptedConn) Read(b []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}
	chunk := c.chunks[0]
	if len(chunk) <= len(b) {
		n := copy(b, chunk)
		c.chunks = c.chunks[1:]
		return n, nil
	}
	n := copy(b, chunk[:len(b)])
	c.chunks[0] = chunk[n:]
	return n, nil
}

func (c *scriptedConn) Write(b []byte) (int, error) {
	if c.writeErrAt > 0 && len(c.writes)+1 == c.writeErrAt {
		return 0, errFakeWrite
	}
	c.writes = append(c.writes, append([]byte(nil), b...))
	return len(b), nil
}

func (c *scriptedConn) Close() error                     { return nil }
func (c *scriptedConn) LocalAddr() net.Addr              { return scriptedAddr{} }
func (c *scriptedConn) RemoteAddr() net.Addr             { return scriptedAddr{} }
func (c *scriptedConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptedConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptedConn) SetWriteDeadline(time.Time) error { return nil }

type scriptedAddr struct{}

func (scriptedAddr) Network() string { return "scripted" }
func (scriptedAddr) String() string  { return "scripted" }

func splitChunks(data []byte, sizes ...int) [][]byte {
	var chunks [][]byte
	rest := data
	for _, size := range sizes {
		if len(rest) == 0 {
			break
		}
		if size > len(rest) {
			size = len(rest)
		}
		chunks = append(chunks, rest[:size])
		rest = rest[size:]
	}
	if len(rest) > 0 {
		chunks = append(chunks, rest)
	}
	return chunks
}

// buildTLS12ServerHandshake builds the server side of the tls1.2_ticket_auth
// obfs handshake: ServerHello, optional NewSessionTicket, ChangeCipherSpec
// and Finished. The Finished record's declared length includes the trailing
// 10-byte HMAC, matching the reference SSR server.
func buildTLS12ServerHandshake(t *testing.T, ticket *tls12Ticket, withTicket bool, finishLen int) []byte {
	t.Helper()
	var data bytes.Buffer
	record := func(typ byte, payload []byte) {
		data.Write([]byte{typ, 3, 3})
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(len(payload)))
		data.Write(l[:])
		data.Write(payload)
	}

	verify := []byte("0123456789abcdefghijkl")
	body := make([]byte, 0, 75)
	body = append(body, 3, 3)
	body = append(body, verify...)
	body = append(body, ticket.hmacSHA1(verify)...)
	body = append(body, 0x20)
	body = append(body, ticket.clientID[:]...)
	body = append(body, []byte{0xc0, 0x2f, 0x00, 0x00, 0x05, 0xff, 0x01, 0x00}...)
	serverHello := make([]byte, 0, 4+len(body))
	serverHello = append(serverHello, 0x02, 0x00, 0x00, byte(len(body)))
	serverHello = append(serverHello, body...)
	record(0x16, serverHello)

	if withTicket {
		ticketData := bytes.Repeat([]byte{0x5a}, 40)
		payload := make([]byte, 0, 4+len(ticketData))
		payload = append(payload, 0x04, 0x00, byte(len(ticketData)>>8), byte(len(ticketData)))
		payload = append(payload, ticketData...)
		record(0x16, payload)
	}

	record(0x14, []byte{0x01}) // ChangeCipherSpec
	data.Write([]byte{0x16, 3, 3})
	var finishLength [2]byte
	binary.BigEndian.PutUint16(finishLength[:], uint16(finishLen))
	data.Write(finishLength[:])
	data.Write(bytes.Repeat([]byte{0x3c}, finishLen-10))
	data.Write(ticket.hmacSHA1(data.Bytes()))
	return data.Bytes()
}

func TestTLS12TicketReadFragmentedServerHandshake(t *testing.T) {
	ticket := newTLS12Ticket(&Base{Key: []byte("tls-ticket-obfs-test-key")}).(*tls12Ticket)
	payload := []byte("payload from the ssr server")
	handshake := buildTLS12ServerHandshake(t, ticket, true, 32)
	var wire bytes.Buffer
	wire.Write(handshake)
	packData(&wire, payload)

	sc := &scriptedConn{chunks: splitChunks(wire.Bytes(), 17, 29, 61)}
	conn := ticket.StreamConn(sc)

	if _, err := conn.Write([]byte("request data")); err != nil {
		t.Fatalf("write client hello: %v", err)
	}

	got := make([]byte, 128)
	n, err := conn.Read(got)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if !bytes.Equal(got[:n], payload) {
		t.Fatalf("unexpected payload: got %q, want %q", got[:n], payload)
	}
	if len(sc.writes) != 2 {
		t.Fatalf("expected 2 writes, got %d", len(sc.writes))
	}
	final := sc.writes[1]
	if !bytes.HasPrefix(final, []byte{0x14, 3, 3, 0, 1, 1, 0x16, 3, 3, 0, 0x20}) {
		t.Fatalf("unexpected handshake final write prefix: %x", final[:min(len(final), 12)])
	}
	if !bytes.HasSuffix(final, []byte("request data")) {
		t.Fatalf("handshake final write missing buffered payload: %q", final)
	}
}

func TestTLS12TicketReadPropagatesHandshakeWriteError(t *testing.T) {
	ticket := newTLS12Ticket(&Base{Key: []byte("tls-ticket-obfs-test-key")}).(*tls12Ticket)
	handshake := buildTLS12ServerHandshake(t, ticket, false, 32)

	sc := &scriptedConn{chunks: [][]byte{handshake}, writeErrAt: 2}
	conn := ticket.StreamConn(sc)

	if _, err := conn.Write([]byte("request data")); err != nil {
		t.Fatalf("write client hello: %v", err)
	}
	if _, err := conn.Read(make([]byte, 64)); !errors.Is(err, errFakeWrite) {
		t.Fatalf("expected handshake final write error, got %v", err)
	}
}

func TestTLS12TicketReadReferenceHandshakeCoalescedWithPayload(t *testing.T) {
	for _, finishLen := range []int{32, 40} {
		ticket := newTLS12Ticket(&Base{Key: []byte("tls-ticket-obfs-test-key")}).(*tls12Ticket)
		payload := []byte("coalesced payload")
		var wire bytes.Buffer
		wire.Write(buildTLS12ServerHandshake(t, ticket, finishLen == 40, finishLen))
		packData(&wire, payload)

		sc := &scriptedConn{chunks: [][]byte{wire.Bytes()}}
		conn := ticket.StreamConn(sc)

		if _, err := conn.Write([]byte("request data")); err != nil {
			t.Fatalf("finishLen %d: write client hello: %v", finishLen, err)
		}
		got := make([]byte, 128)
		n, err := conn.Read(got)
		if err != nil {
			t.Fatalf("finishLen %d: read failed: %v", finishLen, err)
		}
		if !bytes.Equal(got[:n], payload) {
			t.Fatalf("finishLen %d: unexpected payload: got %q, want %q", finishLen, got[:n], payload)
		}
	}
}

func TestTLS12TicketReadHandshakeOnlyDoesNotWaitForExtraBytes(t *testing.T) {
	ticket := newTLS12Ticket(&Base{Key: []byte("tls-ticket-obfs-test-key")}).(*tls12Ticket)
	handshake := buildTLS12ServerHandshake(t, ticket, true, 32)

	sc := &scriptedConn{chunks: [][]byte{handshake}}
	conn := ticket.StreamConn(sc)

	if _, err := conn.Write([]byte("request data")); err != nil {
		t.Fatalf("write client hello: %v", err)
	}
	if _, err := conn.Read(make([]byte, 64)); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after handshake-only response, got %v", err)
	}
	if len(sc.writes) != 2 {
		t.Fatalf("expected 2 writes, got %d", len(sc.writes))
	}
	if !bytes.HasSuffix(sc.writes[1], []byte("request data")) {
		t.Fatalf("handshake final write missing buffered payload: %q", sc.writes[1])
	}
}

func TestRandomHeadReadDiscardsHeadAndFlushesBufferedPayload(t *testing.T) {
	rh := newRandomHead(&Base{}).(*randomHead)
	head := []byte("0123456789abcdefgh") // server random head without a checksum marker
	serverPayload := []byte("server payload after random head")

	sc := &scriptedConn{chunks: [][]byte{head, serverPayload}}
	conn := rh.StreamConn(sc)

	if _, err := conn.Write([]byte("client payload")); err != nil {
		t.Fatalf("write random head: %v", err)
	}
	if len(sc.writes) != 1 {
		t.Fatalf("expected only the random head to be sent first, got %d writes", len(sc.writes))
	}
	header := sc.writes[0]
	if len(header) < 8 || len(header) > 103 {
		t.Fatalf("unexpected random head length: %d", len(header))
	}
	if crc32.ChecksumIEEE(header) != 0xffffffff {
		t.Fatalf("random head checksum mismatch: %x", header)
	}

	got := make([]byte, 64)
	n, err := conn.Read(got)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if !bytes.Equal(got[:n], serverPayload) {
		t.Fatalf("unexpected payload: got %q, want %q", got[:n], serverPayload)
	}
	if len(sc.writes) != 2 {
		t.Fatalf("expected buffered payload to be flushed after the header, got %d writes", len(sc.writes))
	}
	if string(sc.writes[1]) != "client payload" {
		t.Fatalf("unexpected flushed payload: %q", sc.writes[1])
	}
}

func TestRandomHeadReadHeadOnlyFlushesBufferedPayload(t *testing.T) {
	rh := newRandomHead(&Base{}).(*randomHead)
	sc := &scriptedConn{chunks: [][]byte{[]byte("0123456789abcdefgh")}}
	conn := rh.StreamConn(sc)

	if _, err := conn.Write([]byte("client payload")); err != nil {
		t.Fatalf("write random head: %v", err)
	}
	if _, err := conn.Read(make([]byte, 64)); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after head-only response, got %v", err)
	}
	if len(sc.writes) != 2 || string(sc.writes[1]) != "client payload" {
		t.Fatalf("expected buffered payload to be flushed, got writes %q", sc.writes)
	}
}

func TestRandomHeadReadPropagatesReadError(t *testing.T) {
	rh := newRandomHead(&Base{}).(*randomHead)
	sc := &scriptedConn{}
	conn := rh.StreamConn(sc)

	if _, err := conn.Write([]byte("client payload")); err != nil {
		t.Fatalf("write random head: %v", err)
	}
	if _, err := conn.Read(make([]byte, 64)); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}
}

func TestRandomHeadReadPropagatesFlushWriteError(t *testing.T) {
	rh := newRandomHead(&Base{}).(*randomHead)

	sc := &scriptedConn{chunks: [][]byte{[]byte("0123456789abcdefgh")}, writeErrAt: 2}
	conn := rh.StreamConn(sc)

	if _, err := conn.Write([]byte("client payload")); err != nil {
		t.Fatalf("write random head: %v", err)
	}
	if _, err := conn.Read(make([]byte, 64)); !errors.Is(err, errFakeWrite) {
		t.Fatalf("expected flush write error, got %v", err)
	}
}

func TestHTTPObfsReadFragmentedResponseHeader(t *testing.T) {
	obfs := newHTTPSimple(&Base{Host: "example.com", Port: 80}).(*httpObfs)
	header := "HTTP/1.1 200 OK\r\nConnection: keep-alive\r\nContent-Encoding: gzip\r\nContent-Type: text/html\r\nDate: Mon, 01 Jan 2024 00:00:00 GMT\r\nServer: nginx\r\nVary: Accept-Encoding\r\n\r\n"
	payload := []byte("first payload chunk")
	tail := []byte("tail")
	wire := append([]byte(header), append(append([]byte(nil), payload...), tail...)...)

	sc := &scriptedConn{chunks: splitChunks(wire, 10, 25, 30)}
	conn := obfs.StreamConn(sc)

	want := append(append([]byte(nil), payload...), tail...)
	got := make([]byte, 0, len(want))
	b := make([]byte, 7)
	for len(got) < len(want) {
		n, err := conn.Read(b)
		if err != nil {
			t.Fatalf("read failed after %d bytes: %v", len(got), err)
		}
		got = append(got, b[:n]...)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("unexpected payload: got %q, want %q", got, want)
	}
}

func TestHTTPObfsReadHeaderThenPayloadInNextRead(t *testing.T) {
	obfs := newHTTPSimple(&Base{Host: "example.com", Port: 80}).(*httpObfs)
	header := "HTTP/1.1 200 OK\r\nServer: nginx\r\n\r\n"
	payload := []byte("payload in the next tcp segment")

	sc := &scriptedConn{chunks: [][]byte{[]byte(header), payload}}
	conn := obfs.StreamConn(sc)

	got := make([]byte, len(payload))
	n, err := conn.Read(got)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if !bytes.Equal(got[:n], payload) {
		t.Fatalf("unexpected payload: got %q, want %q", got[:n], payload)
	}
}
