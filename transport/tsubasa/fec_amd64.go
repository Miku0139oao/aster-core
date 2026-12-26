//go:build amd64 && !no_tsubasa

package tsubasa

import "golang.org/x/sys/cpu"

var fecHasAVX2 = cpu.X86.HasAVX2

//go:noescape
func fecMulXorAVX2(dst, src, low, high []byte)

// fecAdd does dst ^= c·src over GF(2^8). AVX2 handles lengths of 16 bytes and
// up including the tail inside the assembly routine.
func fecAdd(dst, src []byte, c byte) {
	if fecHasAVX2 && len(src) >= 16 {
		fecMulXorAVX2(dst, src, fecNibbleLo[c][:], fecNibbleHi[c][:])
		return
	}
	mul := &fecMul[c]
	for i, b := range src {
		dst[i] ^= mul[b]
	}
}
