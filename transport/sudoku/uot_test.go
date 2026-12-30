package sudoku

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestOversizedPacketIsTruncated(t *testing.T) {
	pattern := func(size int, seed byte) []byte {
		b := make([]byte, size)
		for i := range b {
			b[i] = seed + byte(i%251)
		}
		return b
	}
	const bufferSize = 512
	oversized := pattern(3000, 1)
	exact := pattern(bufferSize, 7)

	var stream bytes.Buffer
	for _, datagram := range []struct {
		addr    string
		payload []byte
	}{
		{"example.com:53", pattern(4000, 9)}, // no IP address, dropped although it does not fit either
		{"8.8.8.8:53", oversized},
		{"1.1.1.1:53", []byte("next")},
		{"[2001:db8::1]:443", exact},
		{"9.9.9.9:53", nil},
	} {
		if err := WriteDatagram(&stream, datagram.addr, datagram.payload); err != nil {
			t.Fatalf("write datagram for %s: %v", datagram.addr, err)
		}
	}

	pc := NewUoTPacketConn(&scriptConn{reader: bytes.NewReader(stream.Bytes())})
	p := make([]byte, bufferSize)
	for _, want := range []struct {
		addr    string
		payload []byte
	}{
		{"8.8.8.8:53", oversized[:bufferSize]},
		{"1.1.1.1:53", []byte("next")},
		{"[2001:db8::1]:443", exact},
		{"9.9.9.9:53", nil},
	} {
		n, from, err := pc.ReadFrom(p)
		if err != nil {
			t.Fatalf("read datagram from %s: %v", want.addr, err)
		}
		if from == nil || from.String() != want.addr {
			t.Fatalf("peer = %v, want %s", from, want.addr)
		}
		if !bytes.Equal(p[:n], want.payload) {
			t.Fatalf("datagram from %s: got %d bytes that differ from the %d expected", want.addr, n, len(want.payload))
		}
	}
	if _, _, err := pc.ReadFrom(p); !errors.Is(err, io.EOF) {
		t.Fatalf("read past the last datagram: err = %v, want io.EOF", err)
	}
}

func TestOversizedPacketCutShort(t *testing.T) {
	var stream bytes.Buffer
	if err := WriteDatagram(&stream, "8.8.8.8:53", make([]byte, 3000)); err != nil {
		t.Fatalf("write datagram: %v", err)
	}
	// The stream ends inside the part that does not fit in the buffer.
	stream.Truncate(stream.Len() - 1000)

	pc := NewUoTPacketConn(&scriptConn{reader: bytes.NewReader(stream.Bytes())})
	if n, from, err := pc.ReadFrom(make([]byte, 512)); err == nil {
		t.Fatalf("got %d bytes from %v, want an error", n, from)
	}
}
