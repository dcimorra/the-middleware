package esphome

import (
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"math/bits"
)

// ChaCha20-Poly1305 as RFC 8439 defines it, written here because the
// standard library keeps its own copy internal and the core takes no
// dependencies (AGENTS.md rule 1). The ESPHome native API's Noise handshake
// names exactly this cipher, so nothing else would do. Checked against the
// RFC's own vectors in aead_test.go; a change that breaks them breaks every
// Echo's link at once.

const tagSize = 16

var errOpen = errors.New("esphome: message authentication failed")

func rotl(x uint32, n int) uint32 { return bits.RotateLeft32(x, n) }

func quarter(s *[16]uint32, a, b, c, d int) {
	s[a] += s[b]
	s[d] = rotl(s[d]^s[a], 16)
	s[c] += s[d]
	s[b] = rotl(s[b]^s[c], 12)
	s[a] += s[b]
	s[d] = rotl(s[d]^s[a], 8)
	s[c] += s[d]
	s[b] = rotl(s[b]^s[c], 7)
}

// chachaBlock writes the 64 byte keystream block for counter into out.
func chachaBlock(key *[32]byte, counter uint32, nonce *[12]byte, out *[64]byte) {
	var init [16]uint32
	init[0], init[1], init[2], init[3] = 0x61707865, 0x3320646e, 0x79622d32, 0x6b206574
	for i := 0; i < 8; i++ {
		init[4+i] = binary.LittleEndian.Uint32(key[4*i:])
	}
	init[12] = counter
	for i := 0; i < 3; i++ {
		init[13+i] = binary.LittleEndian.Uint32(nonce[4*i:])
	}
	s := init
	for i := 0; i < 10; i++ {
		quarter(&s, 0, 4, 8, 12)
		quarter(&s, 1, 5, 9, 13)
		quarter(&s, 2, 6, 10, 14)
		quarter(&s, 3, 7, 11, 15)
		quarter(&s, 0, 5, 10, 15)
		quarter(&s, 1, 6, 11, 12)
		quarter(&s, 2, 7, 8, 13)
		quarter(&s, 3, 4, 9, 14)
	}
	for i := range s {
		binary.LittleEndian.PutUint32(out[4*i:], s[i]+init[i])
	}
}

// chachaXOR xors src with the keystream starting at counter into dst.
func chachaXOR(key *[32]byte, counter uint32, nonce *[12]byte, dst, src []byte) {
	var block [64]byte
	for len(src) > 0 {
		chachaBlock(key, counter, nonce, &block)
		counter++
		n := len(src)
		if n > 64 {
			n = 64
		}
		for i := 0; i < n; i++ {
			dst[i] = src[i] ^ block[i]
		}
		src, dst = src[n:], dst[n:]
	}
}

// poly1305 computes the tag of msg under the one-time key, with 26 bit
// limbs (the "donna" layout), so every product fits in 64 bits.
func poly1305(key *[32]byte, msg []byte) [16]byte {
	r0 := binary.LittleEndian.Uint32(key[0:]) & 0x3ffffff
	r1 := (binary.LittleEndian.Uint32(key[3:]) >> 2) & 0x3ffff03
	r2 := (binary.LittleEndian.Uint32(key[6:]) >> 4) & 0x3ffc0ff
	r3 := (binary.LittleEndian.Uint32(key[9:]) >> 6) & 0x3f03fff
	r4 := (binary.LittleEndian.Uint32(key[12:]) >> 8) & 0x00fffff
	s1, s2, s3, s4 := r1*5, r2*5, r3*5, r4*5
	var h0, h1, h2, h3, h4 uint32

	for len(msg) > 0 {
		var blk [17]byte
		n := copy(blk[:16], msg)
		msg = msg[n:]
		blk[n] = 1 // the high bit: 2^128 for a full block, 2^(8n) for the last
		hibit := uint32(blk[16]) << 24
		h0 += binary.LittleEndian.Uint32(blk[0:]) & 0x3ffffff
		h1 += (binary.LittleEndian.Uint32(blk[3:]) >> 2) & 0x3ffffff
		h2 += (binary.LittleEndian.Uint32(blk[6:]) >> 4) & 0x3ffffff
		h3 += (binary.LittleEndian.Uint32(blk[9:]) >> 6) & 0x3ffffff
		h4 += (binary.LittleEndian.Uint32(blk[12:]) >> 8) | hibit

		d0 := uint64(h0)*uint64(r0) + uint64(h1)*uint64(s4) + uint64(h2)*uint64(s3) + uint64(h3)*uint64(s2) + uint64(h4)*uint64(s1)
		d1 := uint64(h0)*uint64(r1) + uint64(h1)*uint64(r0) + uint64(h2)*uint64(s4) + uint64(h3)*uint64(s3) + uint64(h4)*uint64(s2)
		d2 := uint64(h0)*uint64(r2) + uint64(h1)*uint64(r1) + uint64(h2)*uint64(r0) + uint64(h3)*uint64(s4) + uint64(h4)*uint64(s3)
		d3 := uint64(h0)*uint64(r3) + uint64(h1)*uint64(r2) + uint64(h2)*uint64(r1) + uint64(h3)*uint64(r0) + uint64(h4)*uint64(s4)
		d4 := uint64(h0)*uint64(r4) + uint64(h1)*uint64(r3) + uint64(h2)*uint64(r2) + uint64(h3)*uint64(r1) + uint64(h4)*uint64(r0)

		c := d0 >> 26
		h0 = uint32(d0) & 0x3ffffff
		d1 += c
		c = d1 >> 26
		h1 = uint32(d1) & 0x3ffffff
		d2 += c
		c = d2 >> 26
		h2 = uint32(d2) & 0x3ffffff
		d3 += c
		c = d3 >> 26
		h3 = uint32(d3) & 0x3ffffff
		d4 += c
		c = d4 >> 26
		h4 = uint32(d4) & 0x3ffffff
		h0 += uint32(c) * 5
		h1 += h0 >> 26
		h0 &= 0x3ffffff
	}

	// full carry, then h - p chosen in constant time if h >= p
	c := h1 >> 26
	h1 &= 0x3ffffff
	h2 += c
	c = h2 >> 26
	h2 &= 0x3ffffff
	h3 += c
	c = h3 >> 26
	h3 &= 0x3ffffff
	h4 += c
	c = h4 >> 26
	h4 &= 0x3ffffff
	h0 += c * 5
	c = h0 >> 26
	h0 &= 0x3ffffff
	h1 += c

	g0 := h0 + 5
	c = g0 >> 26
	g0 &= 0x3ffffff
	g1 := h1 + c
	c = g1 >> 26
	g1 &= 0x3ffffff
	g2 := h2 + c
	c = g2 >> 26
	g2 &= 0x3ffffff
	g3 := h3 + c
	c = g3 >> 26
	g3 &= 0x3ffffff
	g4 := h4 + c - (1 << 26)

	mask := (g4 >> 31) - 1 // all ones when g4 did not go negative, i.e. h >= p
	g0 &= mask
	g1 &= mask
	g2 &= mask
	g3 &= mask
	g4 &= mask
	mask = ^mask
	h0 = (h0 & mask) | g0
	h1 = (h1 & mask) | g1
	h2 = (h2 & mask) | g2
	h3 = (h3 & mask) | g3
	h4 = (h4 & mask) | g4

	// h mod 2^128, then + s
	h0 = h0 | h1<<26
	h1 = h1>>6 | h2<<20
	h2 = h2>>12 | h3<<14
	h3 = h3>>18 | h4<<8

	f := uint64(h0) + uint64(binary.LittleEndian.Uint32(key[16:]))
	h0 = uint32(f)
	f = uint64(h1) + uint64(binary.LittleEndian.Uint32(key[20:])) + f>>32
	h1 = uint32(f)
	f = uint64(h2) + uint64(binary.LittleEndian.Uint32(key[24:])) + f>>32
	h2 = uint32(f)
	f = uint64(h3) + uint64(binary.LittleEndian.Uint32(key[28:])) + f>>32
	h3 = uint32(f)

	var tag [16]byte
	binary.LittleEndian.PutUint32(tag[0:], h0)
	binary.LittleEndian.PutUint32(tag[4:], h1)
	binary.LittleEndian.PutUint32(tag[8:], h2)
	binary.LittleEndian.PutUint32(tag[12:], h3)
	return tag
}

func aeadTag(key *[32]byte, nonce *[12]byte, ad, ct []byte) [16]byte {
	var block [64]byte
	chachaBlock(key, 0, nonce, &block)
	var otk [32]byte
	copy(otk[:], block[:32])
	pad := func(n int) int { return (16 - n%16) % 16 }
	mac := make([]byte, 0, len(ad)+pad(len(ad))+len(ct)+pad(len(ct))+16)
	mac = append(mac, ad...)
	mac = append(mac, make([]byte, pad(len(ad)))...)
	mac = append(mac, ct...)
	mac = append(mac, make([]byte, pad(len(ct)))...)
	mac = binary.LittleEndian.AppendUint64(mac, uint64(len(ad)))
	mac = binary.LittleEndian.AppendUint64(mac, uint64(len(ct)))
	return poly1305(&otk, mac)
}

// seal returns ciphertext || tag.
func seal(key *[32]byte, nonce *[12]byte, plaintext, ad []byte) []byte {
	out := make([]byte, len(plaintext)+tagSize)
	chachaXOR(key, 1, nonce, out, plaintext)
	tag := aeadTag(key, nonce, ad, out[:len(plaintext)])
	copy(out[len(plaintext):], tag[:])
	return out
}

// open checks the tag before anything is decrypted.
func open(key *[32]byte, nonce *[12]byte, sealed, ad []byte) ([]byte, error) {
	if len(sealed) < tagSize {
		return nil, errOpen
	}
	ct := sealed[:len(sealed)-tagSize]
	tag := aeadTag(key, nonce, ad, ct)
	if subtle.ConstantTimeCompare(tag[:], sealed[len(ct):]) != 1 {
		return nil, errOpen
	}
	out := make([]byte, len(ct))
	chachaXOR(key, 1, nonce, out, ct)
	return out, nil
}
