package obfs

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
)

// shortReadConn delivers data in single-byte reads and occasionally returns
// (0, nil), mimicking the wrapped WebSocket reader chain that can produce
// short reads at arbitrary protocol boundaries.
type shortReadConn struct {
	net.Conn
	r        io.Reader
	zeroNext bool
}

func (c *shortReadConn) Read(p []byte) (int, error) {
	if c.zeroNext {
		c.zeroNext = false
		return 0, nil
	}
	if len(p) > 1 {
		p = p[:1]
	}
	n, err := c.r.Read(p)
	if n > 0 {
		c.zeroNext = true
	}
	return n, err
}

func (c *shortReadConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *shortReadConn) Close() error                { return nil }

type wireReader struct {
	data []byte
	pos  int
}

func (r *wireReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func appendMuxFrame(dst []byte, opcode, opts byte, payload []byte) []byte {
	var meta [2]byte
	binary.BigEndian.PutUint16(meta[:], 4) // id(2) + opcode/opts(2)
	dst = append(dst, meta[:]...)
	dst = append(dst, 0x01, 0x02) // session id
	dst = append(dst, opcode, opts)
	if opts == OptionData {
		var length [2]byte
		binary.BigEndian.PutUint16(length[:], uint16(len(payload)))
		dst = append(dst, length[:]...)
		dst = append(dst, payload...)
	}
	return dst
}

func TestMuxReadHandlesShortStatusRead(t *testing.T) {
	var wire []byte
	wire = appendMuxFrame(wire, SessionStatusKeep, OptionData, []byte("hello"))
	wire = appendMuxFrame(wire, SessionStatusKeep, OptionData, []byte(" world"))

	mux := &Mux{Conn: &shortReadConn{r: &wireReader{data: wire}}}

	read := func(want string) {
		t.Helper()
		buf := make([]byte, len(want))
		if _, err := io.ReadFull(mux, buf); err != nil {
			t.Fatalf("read %q error: %v", want, err)
		}
		if got := string(buf); got != want {
			t.Fatalf("read = %q, want %q", got, want)
		}
	}
	read("hello")
	read(" world")
}
