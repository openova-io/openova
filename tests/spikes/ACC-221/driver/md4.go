package main

// MD4 (RFC 1320) and the NT hash, which the lab's RDP server needs in its SAM file to check
// a network-level-authentication logon. The Go standard library has no MD4.

import (
	"encoding/binary"
	"encoding/hex"
	"math/bits"
	"unicode/utf16"
)

func md4Sum(msg []byte) [16]byte {
	a0, b0, c0, d0 := uint32(0x67452301), uint32(0xefcdab89), uint32(0x98badcfe), uint32(0x10325476)
	m := append(append([]byte{}, msg...), 0x80)
	for len(m)%64 != 56 {
		m = append(m, 0)
	}
	var lb [8]byte
	binary.LittleEndian.PutUint64(lb[:], uint64(len(msg))*8)
	m = append(m, lb[:]...)
	f := func(x, y, z uint32) uint32 { return (x & y) | (^x & z) }
	g := func(x, y, z uint32) uint32 { return (x & y) | (x & z) | (y & z) }
	h := func(x, y, z uint32) uint32 { return x ^ y ^ z }
	rl := bits.RotateLeft32
	for i := 0; i < len(m); i += 64 {
		var x [16]uint32
		for j := range x {
			x[j] = binary.LittleEndian.Uint32(m[i+4*j:])
		}
		a, b, c, d := a0, b0, c0, d0
		for _, k := range []int{0, 4, 8, 12} {
			a = rl(a+f(b, c, d)+x[k], 3)
			d = rl(d+f(a, b, c)+x[k+1], 7)
			c = rl(c+f(d, a, b)+x[k+2], 11)
			b = rl(b+f(c, d, a)+x[k+3], 19)
		}
		for _, k := range []int{0, 1, 2, 3} {
			a = rl(a+g(b, c, d)+x[k]+0x5a827999, 3)
			d = rl(d+g(a, b, c)+x[k+4]+0x5a827999, 5)
			c = rl(c+g(d, a, b)+x[k+8]+0x5a827999, 9)
			b = rl(b+g(c, d, a)+x[k+12]+0x5a827999, 13)
		}
		for _, k := range []int{0, 2, 1, 3} {
			a = rl(a+h(b, c, d)+x[k]+0x6ed9eba1, 3)
			d = rl(d+h(a, b, c)+x[k+8]+0x6ed9eba1, 9)
			c = rl(c+h(d, a, b)+x[k+4]+0x6ed9eba1, 11)
			b = rl(b+h(c, d, a)+x[k+12]+0x6ed9eba1, 15)
		}
		a0, b0, c0, d0 = a0+a, b0+b, c0+c, d0+d
	}
	var out [16]byte
	binary.LittleEndian.PutUint32(out[0:], a0)
	binary.LittleEndian.PutUint32(out[4:], b0)
	binary.LittleEndian.PutUint32(out[8:], c0)
	binary.LittleEndian.PutUint32(out[12:], d0)
	return out
}

func ntHash(pw string) string {
	u := utf16.Encode([]rune(pw))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	s := md4Sum(b)
	return hex.EncodeToString(s[:])
}
