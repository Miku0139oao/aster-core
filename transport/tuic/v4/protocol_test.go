package v4

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"runtime"
	"testing"
)

// packetStreamReader exposes only Read/ReadByte, so it takes the streaming
// (incremental) path in readPacketData rather than the buffered-length path.
type packetStreamReader struct{ data []byte }

func (r *packetStreamReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *packetStreamReader) ReadByte() (byte, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	b := r.data[0]
	r.data = r.data[1:]
	return b, nil
}

func TestReadPacketWithHeadDoesNotPreallocateDeclaredSize(t *testing.T) {
	// A 12-byte packet (head + fixed header + empty domain name + port)
	// claiming LEN=0xffff with no payload. LEN must not drive a 64KiB
	// allocation before the payload arrives.
	encoded := NewPacket(1, 0xffff, Address{TYPE: AtypDomainName, ADDR: []byte{0}, PORT: 53}, nil)
	var wire bytes.Buffer
	if err := encoded.WriteTo(&wire); err != nil {
		t.Fatal(err)
	}
	if wire.Len() != 12 {
		t.Fatalf("fixture length = %d, want 12", wire.Len())
	}
	body := wire.Bytes()[2:]

	readers := []struct {
		name string
		make func() BufferedReader
	}{
		{"buffered", func() BufferedReader { return bytes.NewReader(body) }},
		{"stream", func() BufferedReader { return &packetStreamReader{data: body} }},
	}
	for _, tc := range readers {
		t.Run(tc.name, func(t *testing.T) {
			const runs = 1024
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			for i := 0; i < runs; i++ {
				_, err := ReadPacketWithHead(CommandHead{TYPE: PacketType}, tc.make())
				if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("error = %v, want EOF before payload", err)
				}
			}
			runtime.ReadMemStats(&after)
			// Trusting LEN up front allocates 64KiB per run (~64MiB here).
			if delta := after.TotalAlloc - before.TotalAlloc; delta > 8<<20 {
				t.Fatalf("allocated %d bytes for %d truncated headers; declared LEN was trusted before reading payload", delta, runs)
			}
		})
	}
}

func TestReadPacketWithHeadReadsStreamPayloadIncrementally(t *testing.T) {
	encoded := NewPacket(1, 3000, Address{TYPE: AtypDomainName, ADDR: []byte{0}, PORT: 53}, bytes.Repeat([]byte{0xcd}, 3000))
	var wire bytes.Buffer
	if err := encoded.WriteTo(&wire); err != nil {
		t.Fatal(err)
	}
	body := wire.Bytes()[2:]

	truncated := body[:len(body)-10]
	if _, err := ReadPacketWithHead(CommandHead{TYPE: PacketType}, &packetStreamReader{data: truncated}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream error = %v, want io.ErrUnexpectedEOF", err)
	}

	decoded, err := ReadPacketWithHead(CommandHead{TYPE: PacketType}, &packetStreamReader{data: body})
	if err != nil {
		t.Fatalf("ReadPacketWithHead: %v", err)
	}
	if decoded.LEN != 3000 || len(decoded.DATA) != 3000 || decoded.DATA[0] != 0xcd || decoded.DATA[2999] != 0xcd {
		t.Fatalf("unexpected decoded payload: LEN=%d len=%d", decoded.LEN, len(decoded.DATA))
	}
}

// chunkedReader returns at most chunk bytes per Read call, simulating a QUIC
// uni stream whose payload arrives in several pieces.
type chunkedReader struct {
	data  []byte
	chunk int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.chunk, len(r.data))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func TestReadPacketWithHeadOverBufioReader(t *testing.T) {
	// Uni-stream Packet bodies are decoded from a *bufio.Reader. bufio.Reader
	// also has Len(), but it only counts buffered bytes, so readPacketData
	// must not treat it as the remaining message length: a payload larger
	// than the buffer (or not yet fully buffered) still has to be read in full.
	payload := bytes.Repeat([]byte{0x5a}, 5000)
	encoded := NewPacket(1, uint16(len(payload)), Address{TYPE: AtypDomainName, ADDR: []byte{0}, PORT: 53}, payload)
	var wire bytes.Buffer
	if err := encoded.WriteTo(&wire); err != nil {
		t.Fatal(err)
	}
	body := append([]byte(nil), wire.Bytes()[2:]...)

	for _, chunk := range []int{64, 1000, 4096} {
		reader := bufio.NewReaderSize(&chunkedReader{data: append([]byte(nil), body...), chunk: chunk}, 4096)
		decoded, err := ReadPacketWithHead(CommandHead{TYPE: PacketType}, reader)
		if err != nil {
			t.Fatalf("chunk=%d: ReadPacketWithHead: %v", chunk, err)
		}
		if decoded.LEN != uint16(len(payload)) || len(decoded.DATA) != len(payload) || !bytes.Equal(decoded.DATA, payload) {
			t.Fatalf("chunk=%d: decoded payload mismatch: LEN=%d len=%d", chunk, decoded.LEN, len(decoded.DATA))
		}
	}
}
