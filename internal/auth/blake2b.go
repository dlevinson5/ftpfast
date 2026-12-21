package auth

import (
	"encoding/binary"
	"fmt"
	"hash"
	"math/bits"
)

var blake2bIV = [8]uint64{
	0x6a09e667f3bcc908, 0xbb67ae8584caa73b,
	0x3c6ef372fe94f82b, 0xa54ff53a5f1d36f1,
	0x510e527fade682d1, 0x9b05688c2b3e6c1f,
	0x1f83d9abfb41bd6b, 0x5be0cd19137e2179,
}

var blake2bSigma = [10][16]uint8{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
	{14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3},
	{11, 8, 12, 0, 5, 2, 15, 13, 10, 14, 3, 6, 7, 1, 9, 4},
	{7, 9, 3, 1, 13, 12, 11, 14, 2, 6, 5, 10, 4, 0, 15, 8},
	{9, 0, 5, 7, 2, 4, 10, 15, 14, 1, 11, 12, 6, 8, 3, 13},
	{2, 12, 6, 10, 0, 11, 8, 3, 4, 13, 7, 5, 15, 14, 1, 9},
	{12, 5, 1, 15, 14, 13, 4, 10, 0, 7, 6, 3, 9, 2, 8, 11},
	{13, 11, 7, 14, 12, 1, 3, 9, 5, 0, 15, 4, 8, 6, 2, 10},
	{6, 15, 14, 9, 11, 3, 0, 8, 12, 2, 13, 7, 1, 4, 10, 5},
	{10, 2, 8, 4, 7, 6, 1, 5, 15, 11, 9, 14, 3, 12, 13, 0},
}

type blake2bDigest struct {
	h      [8]uint64
	tLow   uint64
	tHigh  uint64
	buf    [128]byte
	bufLen int
	outLen int
	key    [128]byte
	keyLen int
}

// NewBlake2b returns a pure-Go RFC 7693 BLAKE2b hash.Hash with digest length 1..64 bytes.
func NewBlake2b(outLen int, key []byte) (hash.Hash, error) {
	if outLen < 1 || outLen > 64 {
		return nil, fmt.Errorf("blake2b: invalid output length %d", outLen)
	}
	if len(key) > 64 {
		return nil, fmt.Errorf("blake2b: key too long (%d > 64)", len(key))
	}
	d := &blake2bDigest{
		outLen: outLen,
		keyLen: len(key),
	}
	copy(d.key[:], key)
	d.Reset()
	return d, nil
}

func (d *blake2bDigest) Size() int      { return d.outLen }
func (d *blake2bDigest) BlockSize() int { return 128 }

func (d *blake2bDigest) Reset() {
	d.h = blake2bIV
	d.h[0] ^= 0x01010000 ^ (uint64(d.keyLen) << 8) ^ uint64(d.outLen)
	d.tLow = 0
	d.tHigh = 0
	d.buf = [128]byte{}
	d.bufLen = 0
	if d.keyLen > 0 {
		d.buf = d.key
		d.bufLen = 128
	}
}

func (d *blake2bDigest) addCounter(n uint64) {
	var carry uint64
	d.tLow, carry = bits.Add64(d.tLow, n, 0)
	d.tHigh += carry
}

func (d *blake2bDigest) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		if d.bufLen == 128 {
			d.addCounter(128)
			blake2bCompress(&d.h, &d.buf, d.tLow, d.tHigh, false)
			d.bufLen = 0
		}
		n := copy(d.buf[d.bufLen:], p)
		d.bufLen += n
		p = p[n:]
	}
	return total, nil
}

func (d *blake2bDigest) Sum(b []byte) []byte {
	cp := *d
	cp.addCounter(uint64(cp.bufLen))
	for i := cp.bufLen; i < 128; i++ {
		cp.buf[i] = 0
	}
	blake2bCompress(&cp.h, &cp.buf, cp.tLow, cp.tHigh, true)

	var full [64]byte
	for i := range 8 {
		binary.LittleEndian.PutUint64(full[i*8:], cp.h[i])
	}
	return append(b, full[:cp.outLen]...)
}

func blake2bG(v *[16]uint64, a, b, c, d int, x, y uint64) {
	v[a] = v[a] + v[b] + x
	v[d] = bits.RotateLeft64(v[d]^v[a], -32)
	v[c] = v[c] + v[d]
	v[b] = bits.RotateLeft64(v[b]^v[c], -24)
	v[a] = v[a] + v[b] + y
	v[d] = bits.RotateLeft64(v[d]^v[a], -16)
	v[c] = v[c] + v[d]
	v[b] = bits.RotateLeft64(v[b]^v[c], -63)
}

func blake2bCompress(h *[8]uint64, block *[128]byte, tLow, tHigh uint64, last bool) {
	var m [16]uint64
	for i := range 16 {
		m[i] = binary.LittleEndian.Uint64(block[i*8:])
	}

	var v [16]uint64
	for i := range 8 {
		v[i] = h[i]
		v[i+8] = blake2bIV[i]
	}
	v[12] ^= tLow
	v[13] ^= tHigh
	if last {
		v[14] = ^v[14]
	}

	for r := range 12 {
		s := blake2bSigma[r%10]
		blake2bG(&v, 0, 4, 8, 12, m[s[0]], m[s[1]])
		blake2bG(&v, 1, 5, 9, 13, m[s[2]], m[s[3]])
		blake2bG(&v, 2, 6, 10, 14, m[s[4]], m[s[5]])
		blake2bG(&v, 3, 7, 11, 15, m[s[6]], m[s[7]])
		blake2bG(&v, 0, 5, 10, 15, m[s[8]], m[s[9]])
		blake2bG(&v, 1, 6, 11, 12, m[s[10]], m[s[11]])
		blake2bG(&v, 2, 7, 8, 13, m[s[12]], m[s[13]])
		blake2bG(&v, 3, 4, 9, 14, m[s[14]], m[s[15]])
	}

	for i := range 8 {
		h[i] ^= v[i] ^ v[i+8]
	}
}

func blake2bSum(outLen int, chunks ...[]byte) []byte {
	h, err := NewBlake2b(outLen, nil)
	if err != nil {
		panic(err)
	}
	for _, c := range chunks {
		_, _ = h.Write(c)
	}
	return h.Sum(nil)
}

// Blake2bLong implements RFC 9106 §3.2 variable-length hash function H'(T, X).
func Blake2bLong(outLen int, data []byte) []byte {
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(outLen))
	if outLen <= 64 {
		return blake2bSum(outLen, lenBuf[:], data)
	}

	out := make([]byte, 0, outLen)
	r := (outLen+31)/32 - 2
	v := blake2bSum(64, lenBuf[:], data)
	out = append(out, v[:32]...)
	for i := 2; i <= r; i++ {
		v = blake2bSum(64, v)
		out = append(out, v[:32]...)
	}
	rem := outLen - 32*r
	vLast := blake2bSum(rem, v)
	out = append(out, vLast...)
	return out
}
