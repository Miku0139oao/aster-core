//go:build !no_tsubasa

package tsubasa

import (
	"bytes"
	"reflect"
	"testing"
)

func TestFECWire(t *testing.T) {
	sources := [][]byte{{0x80, 0xff, 5}, {}, {0xf5}, {0x16, 0xbe, 0xa2, 0xfe}}
	for seed, want := range map[uint32][]byte{
		0xf1234567: {0, 0xf8, 0x35, 0xc9, 0xe9, 0xd9},
		225:        {0, 0xc8, 0xd7, 0xf9, 0xd2, 0x8c}, // 首个系数的低字节为 0，按 1 处理。
	} {
		if got := handshakeFEC.encodeRepair(sources, seed); !bytes.Equal(got, want) {
			t.Fatalf("seed %x: got %x, want %x", seed, got, want)
		}
	}
}

func TestStreamFECWire(t *testing.T) {
	// 流与握手使用不同的系数。固定跨越两个 64 位字的向量，避免收发两端一起改错。
	want := []byte{
		0xaf, 0xcd, 0x1d, 0x7b, 0x39, 0xa8, 0x20, 0xe2,
		0xf4, 0x65, 0xb9, 0xa1, 0x6a, 0x9e, 0x78, 0x6e,
	}
	got := make([]byte, len(want))
	streamFEC.mix(nil, got, make([][]byte, len(got)), 0)
	if !bytes.Equal(got, want) {
		t.Fatalf("stream repair coefficients %x, want %x", got, want)
	}
}

func TestFECAddVectorMatchesTable(t *testing.T) {
	x := uint32(1)
	next := func() byte {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		return byte(x)
	}
	lengths := make([]int, 0, 100)
	for n := 0; n <= 80; n++ {
		lengths = append(lengths, n)
	}
	lengths = append(lengths, 127, 128, 129, 255, 256, 257, 511, 512, 700, 1399, 1400)
	for _, n := range lengths {
		for _, c := range []byte{0, 1, 2, 17, 133, 254, 255} {
			src := make([]byte, n)
			for i := range src {
				src[i] = next()
			}
			dst := make([]byte, n+7)
			for i := range dst {
				dst[i] = next()
			}
			want := append([]byte(nil), dst...)
			mul := &fecMul[c]
			for i, b := range src {
				want[i] ^= mul[b]
			}
			fecAdd(dst, src, c)
			if !bytes.Equal(dst, want) {
				t.Fatalf("n=%d c=%d: vector result differs", n, c)
			}
		}
	}
}

func TestFECRecover(t *testing.T) {
	want := [][]byte{{}, {3, 4}, bytes.Repeat([]byte{0xff}, 300), {7}}
	repairs := make(map[uint32][]byte)
	for seed := uint32(0); seed < 8; seed++ {
		repairs[seed] = handshakeFEC.encodeRepair(want, seed)
	}
	for mask := 0; mask < 1<<len(want); mask++ {
		got := append([][]byte(nil), want...)
		for i := range got {
			if mask&(1<<i) != 0 {
				got[i] = nil
			}
		}
		if !handshakeFEC.recoverSources(got, repairs) || !reflect.DeepEqual(got, want) {
			t.Fatalf("failed to recover loss mask %04b", mask)
		}
	}
}

func TestFECRank(t *testing.T) {
	want := [][]byte{{1}, {2, 3}}
	got := make([][]byte, 2)
	// 这两个种子的前两个系数均为 65，收到两包仍然无法解出。
	repairs := map[uint32][]byte{0: handshakeFEC.encodeRepair(want, 0), 49410: handshakeFEC.encodeRepair(want, 49410)}
	if handshakeFEC.recoverSources(got, repairs) || got[0] != nil || got[1] != nil {
		t.Fatal("dependent repairs should leave sources missing")
	}
	repairs[1] = handshakeFEC.encodeRepair(want, 1)
	if !handshakeFEC.recoverSources(got, repairs) || !reflect.DeepEqual(got, want) {
		t.Fatal("independent repair should enable recovery")
	}
}

func TestFECParallelStripeRecovery(t *testing.T) {
	// 模拟上游的大条带（128 包、半符号编码）：丢 17 包，多收到的修复足够重建，
	// 已知源消去走并行路径，结果必须与源符号逐字节一致。
	const packets = 128
	x := uint32(0x1234567)
	rnd := func() byte {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		return byte(x)
	}
	want := make([][]byte, 0, 2*packets)
	sources := make([][]byte, 0, 2*packets)
	for i := 0; i < packets; i++ {
		raw := make([]byte, 1350+int(rnd())%40)
		for j := range raw {
			raw[j] = rnd()
		}
		mid := (len(raw) + 1) / 2
		want = append(want, raw[:mid], raw[mid:])
		sources = append(sources, raw[:mid], raw[mid:])
	}
	repairs := make(map[uint32][]byte)
	for seed := uint32(0); seed < 40; seed++ {
		repairs[seed] = streamFEC.encodeRepair(sources, seed)
	}
	got := append([][]byte(nil), sources...)
	for _, p := range []int{3, 11, 12, 25, 40, 41, 57, 63, 78, 90, 99, 104, 111, 115, 119, 121, 126} {
		got[2*p], got[2*p+1] = nil, nil
	}
	if !streamFEC.recoverSources(got, repairs) {
		t.Fatal("parallel stripe recovery failed")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("parallel stripe recovery returned wrong symbols")
	}
}

func TestFECAllMissingSources(t *testing.T) {
	// 所有源都缺失（knownList 为空）时只能靠修复方程求解，且走并行候选路径。
	const n = 64
	x := uint32(0x9e3779b9)
	rnd := func() byte {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		return byte(x)
	}
	want := make([][]byte, n)
	sources := make([][]byte, n)
	for i := range want {
		b := make([]byte, 620+int(rnd())%60)
		for j := range b {
			b[j] = rnd()
		}
		want[i] = b
		sources[i] = b
	}
	repairs := make(map[uint32][]byte, n)
	for seed := uint32(0); seed < n; seed++ {
		repairs[seed] = streamFEC.encodeRepair(sources, seed)
	}
	got := make([][]byte, n)
	if !streamFEC.recoverSources(got, repairs) {
		t.Fatal("all-missing recovery failed")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("all-missing recovery returned wrong symbols")
	}
}

func TestFECBounds(t *testing.T) {
	sources := make([][]byte, 512)
	for i := range sources {
		sources[i] = []byte{}
	}
	repair := handshakeFEC.encodeRepair(sources, 0)
	sources[511] = nil
	if !handshakeFEC.recoverSources(sources, map[uint32][]byte{0: repair}) || sources[511] == nil {
		t.Fatal("failed to recover empty source at index 511")
	}
	for _, invalid := range [][][]byte{nil, {nil}, append(sources, []byte{}), {make([]byte, 65536)}} {
		if handshakeFEC.encodeRepair(invalid, 0) != nil || handshakeFEC.recoverSources(invalid, nil) {
			t.Fatal("accepted incomplete or oversized generation")
		}
	}
	for _, bad := range [][]byte{{0}, {0, 1}, {0, 0, 1}, make([]byte, 65538)} {
		got := [][]byte{nil}
		if handshakeFEC.recoverSources(got, map[uint32][]byte{225: bad}) || got[0] != nil {
			t.Fatalf("accepted malformed repair of size %d", len(bad))
		}
	}
}
