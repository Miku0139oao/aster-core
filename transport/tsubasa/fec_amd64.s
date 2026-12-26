//go:build amd64 && !no_tsubasa

#include "textflag.h"

// func fecMulXorAVX2(dst, src, low, high []byte)
// Writes dst ^= c·src for len(dst) == len(src), with c's nibble tables in
// low/high (16 bytes each): c·b = low[b&15] ^ high[b>>4] over GF(2^8).
// 64-byte and 32-byte blocks use AVX2, a 16-byte block uses VEX.128, and the
// remaining under-16 bytes use the same tables byte by byte.
TEXT ·fecMulXorAVX2(SB), NOSPLIT, $0-96
	MOVQ dst_base+0(FP), DI
	MOVQ src_base+24(FP), SI
	MOVQ src_len+32(FP), DX
	MOVQ low_base+48(FP), AX
	MOVQ high_base+72(FP), BX
	MOVQ $15, R8
	MOVQ R8, X5
	MOVOU (AX), X6
	MOVOU (BX), X7
	VINSERTI128  $1, X6, Y6, Y6
	VINSERTI128  $1, X7, Y7, Y7
	VPBROADCASTB X5, Y8

	MOVQ DX, R9
	SHRQ $6, R9
	JZ   tail32

loop64:
	VMOVDQU (SI), Y0
	VMOVDQU (DI), Y4
	VPSRLQ  $4, Y0, Y1
	VPAND   Y8, Y0, Y0
	VPAND   Y8, Y1, Y1
	VPSHUFB Y0, Y6, Y2
	VPSHUFB Y1, Y7, Y3
	VPXOR   Y3, Y2, Y3
	VPXOR   Y4, Y3, Y4
	VMOVDQU Y4, (DI)
	VMOVDQU 32(SI), Y0
	VMOVDQU 32(DI), Y4
	VPSRLQ  $4, Y0, Y1
	VPAND   Y8, Y0, Y0
	VPAND   Y8, Y1, Y1
	VPSHUFB Y0, Y6, Y2
	VPSHUFB Y1, Y7, Y3
	VPXOR   Y3, Y2, Y3
	VPXOR   Y4, Y3, Y4
	VMOVDQU Y4, 32(DI)
	ADDQ    $64, SI
	ADDQ    $64, DI
	DECQ    R9
	JNZ     loop64

tail32:
	TESTQ $32, DX
	JZ    tail16
	VMOVDQU (SI), Y0
	VMOVDQU (DI), Y4
	VPSRLQ  $4, Y0, Y1
	VPAND   Y8, Y0, Y0
	VPAND   Y8, Y1, Y1
	VPSHUFB Y0, Y6, Y2
	VPSHUFB Y1, Y7, Y3
	VPXOR   Y3, Y2, Y3
	VPXOR   Y4, Y3, Y4
	VMOVDQU Y4, (DI)
	ADDQ    $32, SI
	ADDQ    $32, DI

tail16:
	TESTQ $16, DX
	JZ    tailbytes
	VMOVDQU (SI), X0
	VMOVDQU (DI), X4
	VPSRLQ  $4, X0, X1
	VPAND   X8, X0, X0
	VPAND   X8, X1, X1
	VPSHUFB X0, X6, X2
	VPSHUFB X1, X7, X3
	VPXOR   X3, X2, X3
	VPXOR   X4, X3, X4
	VMOVDQU X4, (DI)
	ADDQ    $16, SI
	ADDQ    $16, DI

tailbytes:
	MOVQ DX, CX
	ANDQ $15, CX
	JZ   done
	// DX is free now: DL carries the scaled byte.
byteLoop:
	MOVBLZX (SI), R8
	MOVQ R8, R9
	ANDQ $15, R9
	MOVBLZX (AX)(R9*1), R10
	SHRQ $4, R8
	MOVBLZX (BX)(R8*1), R8
	XORQ R8, R10
	MOVQ R10, DX
	XORB DL, (DI)
	INCQ SI
	INCQ DI
	DECQ CX
	JNZ  byteLoop

done:
	VZEROUPPER
	RET
