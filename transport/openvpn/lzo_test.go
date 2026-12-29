package openvpn

import (
	"bytes"
	"crypto/rand"
	"errors"
	"math"
	mathrand "math/rand"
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

// lzoRepeatStream returns an LZO1X stream that decompresses to size times the
// byte 'a'. size must be at least 38.
func lzoRepeatStream(size int) []byte {
	stream := []byte{17 + 4, 'a', 'a', 'a', 'a', 32}
	rest := size - 4 - 33
	for rest > 255 {
		stream = append(stream, 0)
		rest -= 255
	}
	return append(stream, byte(rest), 0, 0, 17, 0, 0)
}

func lzoPacket(header byte, payload []byte) []byte {
	return append([]byte{header}, payload...)
}

func TestLZORejectsOversizedOutput(t *testing.T) {
	for _, size := range []int{38, 1500, maxLZOOutput} {
		out, err := lzo1xDecompressSafe(lzoPacket(lzoCompressLZO, lzoRepeatStream(size)))
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(out, bytes.Repeat([]byte{'a'}, size)) {
			t.Fatalf("size %d: wrong output of %d bytes", size, len(out))
		}
	}
	out, err := lzo1xDecompressSafe(lzoPacket(lzoCompressNone, make([]byte, maxUncompressedPacket)))
	if err != nil || len(out) != maxUncompressedPacket {
		t.Fatalf("uncompressed packet at the limit: %d bytes, %v", len(out), err)
	}

	longMatch := append([]byte{17 + 4, 'a', 'a', 'a', 'a', 32}, make([]byte, 60000)...)
	longMatch = append(longMatch, 1, 0, 0, 17, 0, 0)
	longLiteral := append(make([]byte, 60000), 1, 'a', 17, 0, 0)
	for _, test := range []struct {
		name   string
		packet []byte
	}{
		{"one byte over", lzoPacket(lzoCompressLZO, lzoRepeatStream(maxLZOOutput+1))},
		{"long match", lzoPacket(lzoCompressLZO, longMatch)},
		{"long literal", lzoPacket(lzoCompressLZO, longLiteral)},
		{"uncompressed", lzoPacket(lzoCompressNone, make([]byte, maxUncompressedPacket+1))},
	} {
		t.Run(test.name, func(t *testing.T) {
			var err error
			// No allocation at all also means that no large one happens.
			allocs := testing.AllocsPerRun(10, func() {
				_, err = lzo1xDecompressSafe(test.packet)
			})
			if !errors.Is(err, ErrLZODecompress) {
				t.Fatalf("err = %v, want ErrLZODecompress", err)
			}
			if allocs != 0 {
				t.Fatalf("rejecting the packet allocated %v times", allocs)
			}
		})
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

func TestLZO1XOutputSizeMatchesCompressor(t *testing.T) {
	const seed = 18
	rng := mathrand.New(mathrand.NewSource(seed))
	check := func(name string, data []byte) {
		t.Helper()
		stream := lzo.Compress1X(data)
		size, err := lzo1xOutputSize(stream, math.MaxInt32)
		if err != nil || size != len(data) {
			t.Fatalf("seed %d, %s: size = %d, %v, want %d", seed, name, size, err, len(data))
		}
		if len(data) > 0 {
			if _, err := lzo1xOutputSize(stream, len(data)-1); !errors.Is(err, ErrLZODecompress) {
				t.Fatalf("seed %d, %s: a limit below %d bytes is ignored: %v", seed, name, len(data), err)
			}
		}
		if len(data) > maxLZOOutput {
			if _, err := lzo1xDecompressSafe(lzoPacket(lzoCompressLZO, stream)); !errors.Is(err, ErrLZODecompress) {
				t.Fatalf("seed %d, %s: %d bytes: err = %v, want ErrLZODecompress", seed, name, len(data), err)
			}
			return
		}
		// The library reads its input in blocks of 4096 bytes. Real packets fit
		// in one.
		if len(stream) <= 4096 {
			out, err := lzo1xDecompressSafe(lzoPacket(lzoCompressLZO, stream))
			if err != nil || !bytes.Equal(out, data) {
				t.Fatalf("seed %d, %s: %d bytes do not survive a round trip: %v", seed, name, len(data), err)
			}
		}
	}

	lengths := []int{1400, 1500, 4096, 9000, maxLZOOutput, maxLZOOutput + 1, 20000, 65535}
	for n := 0; n <= 400; n++ {
		lengths = append(lengths, n)
	}
	for _, n := range lengths {
		random := make([]byte, n)
		rng.Read(random)
		check("random", random)

		fewValues := make([]byte, n)
		for i := range fewValues {
			fewValues[i] = byte(rng.Intn(3))
		}
		check("few values", fewValues)

		check("constant", bytes.Repeat([]byte{'x'}, n))
		check("text", bytes.Repeat([]byte("GET /index.html HTTP/1.1\r\n"), n/26+1)[:n])
	}

	// Repetitions at every range of match distances.
	for _, distance := range []int{100, 3000, 17000, 40000} {
		block := make([]byte, distance)
		rng.Read(block)
		check("distant repetition", append(block, block[:min(distance, 20000)]...))
	}
}

func TestLZO1XOutputSizeRejectsTruncatedStream(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdefghijklmnopqrstuvwxyz-"), 4)
	rand.Read(data[40:80])
	for _, stream := range [][]byte{lzo.Compress1X(data), lzo.Compress1X([]byte("ab")), lzoRepeatStream(1500)} {
		for n := range stream {
			if _, err := lzo1xOutputSize(stream[:n], maxLZOOutput); !errors.Is(err, ErrLZODecompress) {
				t.Fatalf("%d of %d bytes: err = %v, want ErrLZODecompress", n, len(stream), err)
			}
		}
	}
}

// checkLZOStream compares the scanner with the library for an arbitrary stream.
func checkLZOStream(t *testing.T, stream []byte) {
	t.Helper()
	want, libraryErr := lzo.Decompress1X(bytes.NewReader(stream), len(stream), 0)
	if libraryErr == nil {
		size, err := lzo1xOutputSize(stream, math.MaxInt32)
		if err != nil || size != len(want) {
			t.Fatalf("stream %x: size = %d, %v, want %d", stream, size, err, len(want))
		}
	}

	size, sizeErr := lzo1xOutputSize(stream, maxLZOOutput)
	if sizeErr == nil && size > maxLZOOutput {
		t.Fatalf("stream %x: size %d exceeds the limit", stream, size)
	}
	out, err := lzo1xDecompressSafe(lzoPacket(lzoCompressLZO, stream))
	if wantOK := sizeErr == nil && libraryErr == nil; (err == nil) != wantOK {
		t.Fatalf("stream %x: err = %v, scanner: %v, library: %v", stream, err, sizeErr, libraryErr)
	}
	if err == nil && !bytes.Equal(out, want) {
		t.Fatalf("stream %x: output differs from the library", stream)
	}
}

func TestLZO1XOutputSizeMatchesLibraryOnDamagedStreams(t *testing.T) {
	const seed = 1818
	rng := mathrand.New(mathrand.NewSource(seed))
	for i := 0; i < 5000; i++ {
		data := make([]byte, rng.Intn(600))
		for j := range data {
			data[j] = byte(rng.Intn(4))
		}
		stream := lzo.Compress1X(data)
		for range rng.Intn(4) {
			stream[rng.Intn(len(stream))] = byte(rng.Intn(256))
		}
		checkLZOStream(t, stream)
	}
}

func FuzzLZO1XOutputSize(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{17, 0, 0})
	f.Add([]byte{0, 0, 0, 0})
	f.Add(lzoRepeatStream(1500))
	f.Add(lzoRepeatStream(maxLZOOutput))
	f.Add(lzoRepeatStream(maxLZOOutput + 1))
	f.Add(lzo.Compress1X([]byte("ab")))
	f.Add(lzo.Compress1X(bytes.Repeat([]byte("GET /index.html HTTP/1.1\r\n"), 20)))
	f.Fuzz(func(t *testing.T, stream []byte) {
		if len(stream) > 8192 {
			t.Skip("longer than a packet")
		}
		checkLZOStream(t, stream)
		// Any first byte has to be handled as well.
		if out, err := lzo1xDecompressSafe(stream); err == nil && len(out) > maxLZOOutput {
			t.Fatalf("output of %d bytes exceeds the limit", len(out))
		}
	})
}
