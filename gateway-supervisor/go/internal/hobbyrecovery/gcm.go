package hobbyrecovery

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/binary"
	"errors"
)

type gcmFieldElem struct {
	hi uint64
	lo uint64
}

var ghashReductionTable = [16]uint16{
	0x0000, 0x1c20, 0x3840, 0x2460, 0x7080, 0x6ca0, 0x48c0, 0x54e0,
	0xe100, 0xfd20, 0xd940, 0xc560, 0x9180, 0x8da0, 0xa9c0, 0xb5e0,
}

func ghashDouble(x gcmFieldElem) gcmFieldElem {
	msbSet := x.hi&1 != 0
	var out gcmFieldElem
	out.hi = x.hi >> 1
	out.hi |= x.lo << 63
	out.lo = x.lo >> 1
	if msbSet {
		out.lo ^= 0xe100000000000000
	}
	return out
}

func reverseNibble(i int) int {
	return ((i & 1) << 3) | ((i & 2) << 1) | ((i & 4) >> 1) | ((i & 8) >> 3)
}

func buildProductTable(h [16]byte) [16]gcmFieldElem {
	var table [16]gcmFieldElem
	x := gcmFieldElem{
		lo: binary.BigEndian.Uint64(h[:8]),
		hi: binary.BigEndian.Uint64(h[8:]),
	}
	table[reverseNibble(1)] = x
	for i := 2; i < 16; i *= 2 {
		table[reverseNibble(i)] = ghashDouble(table[reverseNibble(i/2)])
	}
	for i := 2; i < 16; i *= 2 {
		base := table[i]
		for j := 1; j < i; j++ {
			table[i+j] = gcmFieldElem{
				hi: base.hi ^ table[j].hi,
				lo: base.lo ^ table[j].lo,
			}
		}
	}
	return table
}

func gcmMul(table *[16]gcmFieldElem, y *gcmFieldElem) {
	var z gcmFieldElem
	for i := 0; i < 2; i++ {
		word := y.hi
		if i == 1 {
			word = y.lo
		}
		for j := 0; j < 64; j += 4 {
			msw := z.hi & 0xf
			z.hi >>= 4
			z.hi |= z.lo << 60
			z.lo >>= 4
			z.lo ^= uint64(ghashReductionTable[msw]) << 48
			t := table[word&0xf]
			z.lo ^= t.lo
			z.hi ^= t.hi
			word >>= 4
		}
	}
	*y = z
}

func ghashUpdate(table *[16]gcmFieldElem, y *gcmFieldElem, block []byte) {
	var b [16]byte
	copy(b[:], block)
	y.lo ^= binary.BigEndian.Uint64(b[:8])
	y.hi ^= binary.BigEndian.Uint64(b[8:])
	gcmMul(table, y)
}

type streamGCM struct {
	ctr     cipher.Stream
	table   [16]gcmFieldElem
	y       gcmFieldElem
	tagMask [16]byte
	aadLen  uint64
	ctLen   uint64
	buf     [16]byte
	bufLen  int
	encrypt bool
}

func newStreamGCM(key, nonce, aad []byte, encrypt bool) (*streamGCM, error) {
	if len(key) != 32 || len(nonce) != 12 {
		return nil, errors.New("invalid AES-256-GCM key or nonce")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	var h [16]byte
	block.Encrypt(h[:], h[:])
	table := buildProductTable(h)

	var j0 [16]byte
	copy(j0[:12], nonce)
	j0[15] = 1
	var tagMask [16]byte
	block.Encrypt(tagMask[:], j0[:])

	var ctrStart [16]byte
	copy(ctrStart[:12], nonce)
	ctrStart[15] = 2

	s := &streamGCM{
		ctr:     cipher.NewCTR(block, ctrStart[:]),
		table:   table,
		tagMask: tagMask,
		aadLen:  uint64(len(aad)),
		encrypt: encrypt,
	}
	for off := 0; off < len(aad); off += 16 {
		end := off + 16
		if end > len(aad) {
			end = len(aad)
		}
		ghashUpdate(&s.table, &s.y, aad[off:end])
	}
	return s, nil
}

func (s *streamGCM) updateGHASH(ct []byte) {
	s.ctLen += uint64(len(ct))
	if s.bufLen > 0 {
		n := copy(s.buf[s.bufLen:], ct)
		s.bufLen += n
		ct = ct[n:]
		if s.bufLen == 16 {
			ghashUpdate(&s.table, &s.y, s.buf[:])
			s.bufLen = 0
		}
	}
	for len(ct) >= 16 {
		ghashUpdate(&s.table, &s.y, ct[:16])
		ct = ct[16:]
	}
	if len(ct) > 0 {
		s.bufLen = copy(s.buf[:], ct)
	}
}

func (s *streamGCM) Process(dst, src []byte) {
	if len(src) == 0 {
		return
	}
	if s.encrypt {
		s.ctr.XORKeyStream(dst, src)
		s.updateGHASH(dst)
	} else {
		s.updateGHASH(src)
		s.ctr.XORKeyStream(dst, src)
	}
}

func (s *streamGCM) Tag() [16]byte {
	if s.bufLen > 0 {
		for i := s.bufLen; i < 16; i++ {
			s.buf[i] = 0
		}
		ghashUpdate(&s.table, &s.y, s.buf[:])
		s.bufLen = 0
	}
	var lenBlock [16]byte
	binary.BigEndian.PutUint64(lenBlock[:8], s.aadLen*8)
	binary.BigEndian.PutUint64(lenBlock[8:], s.ctLen*8)
	ghashUpdate(&s.table, &s.y, lenBlock[:])

	var tag [16]byte
	binary.BigEndian.PutUint64(tag[:8], s.y.lo)
	binary.BigEndian.PutUint64(tag[8:], s.y.hi)
	for i := 0; i < 16; i++ {
		tag[i] ^= s.tagMask[i]
	}
	return tag
}

func (s *streamGCM) VerifyTag(expected []byte) error {
	if len(expected) != 16 {
		return errors.New("Unsupported state or unable to authenticate data")
	}
	actual := s.Tag()
	if subtle.ConstantTimeCompare(actual[:], expected) != 1 {
		return errors.New("Unsupported state or unable to authenticate data")
	}
	return nil
}
