package v5

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/netip"
	"runtime"
	"testing"
)

func TestPacketAndDissociateBytesLenMatchWireEncoding(t *testing.T) {
	packet := NewPacket(
		1,
		2,
		1,
		0,
		3,
		NewAddressAddrPort(netip.MustParseAddrPort("[2001:db8::1]:443")),
		[]byte{1, 2, 3},
	)
	var packetWire bytes.Buffer
	if err := packet.WriteTo(&packetWire); err != nil {
		t.Fatal(err)
	}
	if packetWire.Len() != packet.BytesLen() {
		t.Fatalf("packet wire length=%d, BytesLen=%d", packetWire.Len(), packet.BytesLen())
	}

	dissociate := NewDissociate(9)
	var dissociateWire bytes.Buffer
	if err := dissociate.WriteTo(&dissociateWire); err != nil {
		t.Fatal(err)
	}
	if dissociateWire.Len() != dissociate.BytesLen() {
		t.Fatalf("dissociate wire length=%d, BytesLen=%d", dissociateWire.Len(), dissociate.BytesLen())
	}
}

func TestFragWriteNativeRejectsInvalidFragmentGeometry(t *testing.T) {
	packet := NewPacket(1, 2, 1, 0, 1, Address{TYPE: AtypNone}, []byte{1})
	if err := fragWriteNative(nil, packet, new(bytes.Buffer), 0); err == nil {
		t.Fatal("expected zero fragment size to fail")
	}
	if err := fragWriteNative(nil, packet, new(bytes.Buffer), -1); err == nil {
		t.Fatal("expected negative fragment size to fail")
	}

	packet.DATA = make([]byte, 256)
	if err := fragWriteNative(nil, packet, new(bytes.Buffer), 1); err == nil {
		t.Fatal("expected more than 255 fragments to fail")
	}
}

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
	// An 11-byte packet (head + fixed header + AtypNone) claiming SIZE=0xffff
	// with no payload. The declared SIZE must not drive a 64KiB allocation.
	encoded := NewPacket(1, 2, 1, 0, 0xffff, Address{TYPE: AtypNone}, nil)
	var wire bytes.Buffer
	if err := encoded.WriteTo(&wire); err != nil {
		t.Fatal(err)
	}
	if wire.Len() != 11 {
		t.Fatalf("fixture length = %d, want 11", wire.Len())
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
			// Trusting SIZE up front allocates 64KiB per run (~64MiB here).
			if delta := after.TotalAlloc - before.TotalAlloc; delta > 8<<20 {
				t.Fatalf("allocated %d bytes for %d truncated headers; declared SIZE was trusted before reading payload", delta, runs)
			}
		})
	}
}

func TestReadPacketWithHeadReadsStreamPayloadIncrementally(t *testing.T) {
	encoded := NewPacket(1, 2, 1, 0, 3000, Address{TYPE: AtypNone}, bytes.Repeat([]byte{0xab}, 3000))
	var wire bytes.Buffer
	if err := encoded.WriteTo(&wire); err != nil {
		t.Fatal(err)
	}
	body := wire.Bytes()[2:]

	// A truncated stream must fail after the bytes that did arrive.
	truncated := body[:len(body)-10]
	if _, err := ReadPacketWithHead(CommandHead{TYPE: PacketType}, &packetStreamReader{data: truncated}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream error = %v, want io.ErrUnexpectedEOF", err)
	}

	decoded, err := ReadPacketWithHead(CommandHead{TYPE: PacketType}, &packetStreamReader{data: body})
	if err != nil {
		t.Fatalf("ReadPacketWithHead: %v", err)
	}
	if decoded.SIZE != 3000 || len(decoded.DATA) != 3000 || decoded.DATA[0] != 0xab || decoded.DATA[2999] != 0xab {
		t.Fatalf("unexpected decoded payload: SIZE=%d len=%d", decoded.SIZE, len(decoded.DATA))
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
	encoded := NewPacket(1, 2, 1, 0, uint16(len(payload)), NewAddressAddrPort(netip.MustParseAddrPort("192.0.2.1:53")), payload)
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
		if decoded.SIZE != uint16(len(payload)) || len(decoded.DATA) != len(payload) || !bytes.Equal(decoded.DATA, payload) {
			t.Fatalf("chunk=%d: decoded payload mismatch: SIZE=%d len=%d", chunk, decoded.SIZE, len(decoded.DATA))
		}
	}
}
