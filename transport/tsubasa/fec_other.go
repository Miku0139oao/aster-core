//go:build !amd64 && !no_tsubasa

package tsubasa

func fecAdd(dst, src []byte, c byte) {
	mul := &fecMul[c]
	for i, b := range src {
		dst[i] ^= mul[b]
	}
}
