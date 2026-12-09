package crypt

import "crypto/cipher"

// EME-AES (Halevi-Rogaway 2003 / IEEE P1619.2) implementation matching rclone / rfjakob/eme.
// Operates on slices whose length is a positive multiple of 16 bytes (AES block size), up to 128 blocks.

type emeDirection int

const (
	emeEncrypt emeDirection = iota
	emeDecrypt
)

func multByTwo(out, in []byte) {
	last := in[15]
	out[0] = 2 * in[0]
	if last >= 128 {
		out[0] ^= 135
	}
	for j := 1; j < 16; j++ {
		out[j] = 2 * in[j]
		if in[j-1] >= 128 {
			out[j]++
		}
	}
}

func xorBlocks(out, in1, in2 []byte) {
	for i := 0; i < 16; i++ {
		out[i] = in1[i] ^ in2[i]
	}
}

func aesTransform(bc cipher.Block, dst, src []byte, dir emeDirection) {
	if dir == emeEncrypt {
		bc.Encrypt(dst, src)
	} else {
		bc.Decrypt(dst, src)
	}
}

// emeTransform encrypts or decrypts inputData with EME mode using AES block cipher bc and 16-byte tweak.
func emeTransform(bc cipher.Block, tweak []byte, inputData []byte, dir emeDirection) []byte {
	const bs = 16
	m := len(inputData) / bs
	if m == 0 || len(inputData)%bs != 0 || len(tweak) != bs {
		panic("emeTransform: invalid input or tweak length")
	}

	// Build L table: L_0 = 2 * E(K, 0^128), L_i = 2 * L_{i-1}
	zero := make([]byte, bs)
	li := make([]byte, bs)
	bc.Encrypt(li, zero)
	L := make([][]byte, m)
	for i := 0; i < m; i++ {
		next := make([]byte, bs)
		multByTwo(next, li)
		L[i] = next
		li = next
	}

	// First pass: C_j = T_dir(K, P_j ^ L_j)
	C := make([]byte, len(inputData))
	tmp := make([]byte, bs)
	for j := 0; j < m; j++ {
		pj := inputData[j*bs : (j+1)*bs]
		xorBlocks(tmp, pj, L[j])
		aesTransform(bc, C[j*bs:(j+1)*bs], tmp, dir)
	}

	// MP = C_0 ^ C_1 ^ ... ^ C_{m-1} ^ T
	mp := make([]byte, bs)
	xorBlocks(mp, C[0:bs], tweak)
	for j := 1; j < m; j++ {
		xorBlocks(mp, mp, C[j*bs:(j+1)*bs])
	}

	// MC = T_dir(K, MP)
	mc := make([]byte, bs)
	aesTransform(bc, mc, mp, dir)

	// M = MP ^ MC
	M := make([]byte, bs)
	xorBlocks(M, mp, mc)

	// Middle pass: CCC_j = C_j ^ (2^j * M) for j = 1..m-1
	mShift := make([]byte, bs)
	copy(mShift, M)
	for j := 1; j < m; j++ {
		nextM := make([]byte, bs)
		multByTwo(nextM, mShift)
		mShift = nextM
		xorBlocks(C[j*bs:(j+1)*bs], C[j*bs:(j+1)*bs], mShift)
	}

	// CCC_0 = MC ^ T ^ CCC_1 ^ ... ^ CCC_{m-1}
	ccc0 := make([]byte, bs)
	xorBlocks(ccc0, mc, tweak)
	for j := 1; j < m; j++ {
		xorBlocks(ccc0, ccc0, C[j*bs:(j+1)*bs])
	}
	copy(C[0:bs], ccc0)

	// Final pass: out_j = T_dir(K, CCC_j) ^ L_j
	for j := 0; j < m; j++ {
		aesTransform(bc, tmp, C[j*bs:(j+1)*bs], dir)
		xorBlocks(C[j*bs:(j+1)*bs], tmp, L[j])
	}
	return C
}
