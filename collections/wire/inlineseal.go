package wire

import (
	"encoding/binary"
	"fmt"
)

// AppendAdInlineSealedErr appends to dst a copy of src, an inline-names ad, in which every entry
// encrypt names that is not already sealed is emitted sealed with s. Every other entry is copied byte
// for byte, a sealed one unopened.
//
// No value is decoded. What a sealed value seals is the value's node encoding in the key form of the ad
// it is sealed in, and in an inline-names ad that is exactly the stored node, so sealing an entry is
// sealing its node bytes -- what the inline encoder produces for the same value with sealing on.
//
// The copy keeps src's delta flag and carries no hot header. sealed counts the entries it sealed. On any
// error dst is returned as it was passed and the caller must not store anything in its place: an error
// wrapping ErrMalformed for a src that is not a well-formed inline-names ad, and one wrapping
// ErrSealFailed for a value that would not seal or a nil s. A value that would not seal is never copied
// unsealed in its place.
func AppendAdInlineSealedErr(dst []byte, src Ad, encrypt func(name string) bool, s Sealer) (out []byte, sealed int, err error) {
	var cBuf cursor
	ok := src.bodyStartIn(&cBuf)
	c := &cBuf
	switch {
	case !ok || !c.inline || src[2]&flagStandalone != 0:
		return dst, 0, fmt.Errorf("%w: not an inline-names ad", ErrMalformed)
	case s == nil:
		return dst, 0, fmt.Errorf("%w: no sealer to seal with", ErrSealFailed)
	}
	hotCount := c.uvarint()
	for i := uint64(0); i < hotCount && c.ok; i++ {
		c.uvarint()
		c.uvarint()
	}
	n := c.uvarint()
	if !c.ok {
		return dst, 0, fmt.Errorf("%w: unreadable ad header", ErrMalformed)
	}
	start := len(dst)
	dst = append(dst, magicByte, formatVer, flagInlineNames|src[2]&flagDelta)
	dst = binary.AppendUvarint(dst, 0) // hot header: empty
	dst = binary.AppendUvarint(dst, n)
	for i := uint64(0); i < n; i++ {
		nameStart := c.pos
		name := c.readNameBytes()
		if !c.ok {
			return dst[:start], sealed, fmt.Errorf("%w: unreadable attribute name", ErrMalformed)
		}
		nodeStart := c.pos
		skipNode(c, 0)
		if !c.ok {
			return dst[:start], sealed, fmt.Errorf("%w: unreadable attribute value", ErrMalformed)
		}
		node := src[nodeStart:c.pos]
		if IsEncryptedNode(node) || !encrypt(string(name)) {
			dst = append(dst, src[nameStart:c.pos]...) // contiguous (name, node) entry
			continue
		}
		nonce, ct, serr := s.Seal(node)
		if serr != nil {
			return dst[:start], sealed, fmt.Errorf("%w: attribute %s: %w", ErrSealFailed, name, serr)
		}
		dst = append(dst, src[nameStart:nodeStart]...)
		dst = append(dst, nEncrypted)
		dst = binary.AppendUvarint(dst, uint64(len(nonce)))
		dst = append(dst, nonce...)
		dst = binary.AppendUvarint(dst, uint64(len(ct)))
		dst = append(dst, ct...)
		sealed++
	}
	return dst, sealed, nil
}
