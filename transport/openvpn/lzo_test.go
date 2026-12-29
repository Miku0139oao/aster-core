package openvpn

import (
	"bytes"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/rasky/go-lzo"
)

func TestLzo1xSafe(t *testing.T) {
	data := make([]byte, 1024)
	rand.Read(data)
	compressed, err := lzo1xCompressSafe(data)
	if err != nil {
		t.Fatal(err)
	}
	decompressed, err := lzo1xDecompressSafe(compressed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, decompressed) {
		t.Fatal("decompressed data is not equal to original")
	}
}

func TestLzo1xSafeDecompressesPeerCompressedPayloads(t *testing.T) {
	random := make([]byte, 1400)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		data []byte
	}{
		{"literal", []byte("short")},
		{"repetitive", bytes.Repeat([]byte("openvpn-comp-lzo-test-"), 60)},
		{"incompressible", random},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := append([]byte{lzoCompressLZO}, lzo.Compress1X(tc.data)...)
			got, err := lzo1xDecompressSafe(payload)
			if err != nil {
				t.Fatalf("decompress: %v", err)
			}
			if !bytes.Equal(got, tc.data) {
				t.Fatalf("decompressed %d bytes, want %d", len(got), len(tc.data))
			}
		})
	}
}

func TestLzo1xSafeRejectsDecompressionBomb(t *testing.T) {
	bomb := make([]byte, 512*1024)
	compressed := lzo.Compress1X(bomb)
	if len(compressed) >= len(bomb)/4 {
		t.Fatalf("test payload did not compress enough: %d bytes", len(compressed))
	}
	payload := append([]byte{lzoCompressLZO}, compressed...)
	if _, err := lzo1xDecompressSafe(payload); !errors.Is(err, ErrLZODecompress) {
		t.Fatalf("expected ErrLZODecompress for oversized output, got %v", err)
	}
}

func TestLzo1xBoundedMatchesReferenceDecoder(t *testing.T) {
	pseudoRandom := func(n int, seed uint32) []byte {
		out := make([]byte, n)
		x := seed
		for i := range out {
			x = x*1664525 + 1013904223
			out[i] = byte(x >> 24)
		}
		return out
	}
	inputs := [][]byte{
		[]byte("a"),
		[]byte("ab"),
		[]byte("abc"),
		[]byte("hello openvpn comp-lzo"),
		bytes.Repeat([]byte("A"), 100),
		bytes.Repeat([]byte("0123456789abcdef"), 40),
		pseudoRandom(64, 1),
		pseudoRandom(1024, 2),
		pseudoRandom(4096, 3),
		append(bytes.Repeat([]byte("xyz"), 300), pseudoRandom(500, 4)...),
	}
	for i, data := range inputs {
		compressed := lzo.Compress1X(data)
		want, err := lzo.Decompress1X(bytes.NewReader(compressed), len(compressed), 0)
		if err != nil {
			t.Fatalf("input %d: reference decompress: %v", i, err)
		}
		got, err := lzo1xDecompressBounded(compressed, maxLZODecompressedSize)
		if err != nil {
			t.Fatalf("input %d: bounded decompress: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("input %d: bounded output differs from reference (got %d bytes, want %d)", i, len(got), len(want))
		}
		payload := append([]byte{lzoCompressLZO}, compressed...)
		got, err = lzo1xDecompressSafe(payload)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("input %d: lzo1xDecompressSafe err=%v equal=%t", i, err, bytes.Equal(got, data))
		}
	}
}

func TestLzo1xBoundedEnforcesOutputLimit(t *testing.T) {
	atLimit := bytes.Repeat([]byte("x"), maxLZODecompressedSize)
	compressed := lzo.Compress1X(atLimit)
	if got, err := lzo1xDecompressBounded(compressed, maxLZODecompressedSize); err != nil || !bytes.Equal(got, atLimit) {
		t.Fatalf("output at limit: err=%v len=%d", err, len(got))
	}
	if _, err := lzo1xDecompressBounded(compressed, maxLZODecompressedSize-1); !errors.Is(err, ErrLZODecompress) {
		t.Fatalf("expected ErrLZODecompress past limit, got %v", err)
	}
}
