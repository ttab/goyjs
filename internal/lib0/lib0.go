// Package lib0 provides the minimal lib0 encoder/decoder primitives
// used by the Yjs wire formats consumed in this repo: the awareness
// protocol (varstring of JSON) and the Hocuspocus envelope (varstring
// doc name + varuint type + payload).
//
// Only varuint, the signed varint and varstring are implemented
// because that's all the formats need - the signed varint carries a
// relative position's association. Adding more primitives is
// mechanical when the need arises.
package lib0

import "errors"

// ErrOverflow is returned when a varuint payload exceeds 64 bits.
var ErrOverflow = errors.New("lib0: varuint overflow")

// ErrTruncated is returned when input ends before a full encoding
// has been read.
var ErrTruncated = errors.New("lib0: input truncated")

// Encoder appends varuints and varstrings to a growing byte buffer.
// Zero value is ready to use; call Bytes to retrieve the encoded
// payload.
type Encoder struct {
	buf []byte
}

// Bytes returns the encoded payload. The slice aliases the encoder's
// internal buffer; copy if you need to retain it past further writes.
func (e *Encoder) Bytes() []byte {
	return e.buf
}

// Reset clears the buffer so the encoder can be reused.
func (e *Encoder) Reset() {
	e.buf = e.buf[:0]
}

// WriteVarUint appends a lib0 unsigned varint encoding of v.
func (e *Encoder) WriteVarUint(v uint64) {
	for v >= 0x80 {
		e.buf = append(e.buf, byte(v)|0x80)
		v >>= 7
	}

	e.buf = append(e.buf, byte(v))
}

// WriteVarInt appends a lib0 signed varint encoding of v. The first
// byte carries six bits of magnitude, the sign in 0x40 and a
// continuation flag in 0x80; every later byte carries seven bits and
// a continuation flag. It is what lib0's writeVarInt produces, and
// how a relative position's association travels.
func (e *Encoder) WriteVarInt(v int64) {
	neg := v < 0
	// uint64(-v) is the magnitude for every value including MinInt64,
	// whose negation wraps to itself in int64 and reads as 1<<63.
	u := uint64(v)
	if neg {
		u = uint64(-v)
	}

	first := byte(u & 0x3F)
	if neg {
		first |= 0x40
	}

	u >>= 6
	if u > 0 {
		first |= 0x80
	}

	e.buf = append(e.buf, first)

	for u > 0 {
		b := byte(u & 0x7F)

		u >>= 7
		if u > 0 {
			b |= 0x80
		}

		e.buf = append(e.buf, b)
	}
}

// WriteVarString appends a varstring (varuint length + UTF-8 bytes).
func (e *Encoder) WriteVarString(s string) {
	e.WriteVarUint(uint64(len(s)))
	e.buf = append(e.buf, s...)
}

// WriteBytes appends raw bytes without a length prefix. Used after a
// final varuint where the rest of the frame is opaque payload.
func (e *Encoder) WriteBytes(b []byte) {
	e.buf = append(e.buf, b...)
}

// Decoder reads varuints and varstrings from a fixed byte slice.
type Decoder struct {
	buf []byte
	pos int
}

// NewDecoder constructs a decoder over the supplied bytes. The slice
// is not copied; callers should not mutate it during decoding.
func NewDecoder(buf []byte) *Decoder {
	return &Decoder{buf: buf}
}

// Pos returns the current read offset.
func (d *Decoder) Pos() int {
	return d.pos
}

// Remaining returns the unread bytes. The slice aliases the
// decoder's buffer.
func (d *Decoder) Remaining() []byte {
	return d.buf[d.pos:]
}

// EOF reports whether the decoder has consumed every byte.
func (d *Decoder) EOF() bool {
	return d.pos >= len(d.buf)
}

// ReadVarUint decodes a lib0 unsigned varint.
func (d *Decoder) ReadVarUint() (uint64, error) {
	var (
		v     uint64
		shift uint
	)

	for d.pos < len(d.buf) {
		b := d.buf[d.pos]
		d.pos++

		// The last byte a uint64 can reach carries one significant
		// bit. Anything above it would be shifted out silently, so an
		// overlong encoding is refused rather than decoded to a
		// truncated value - the Rust decoder refuses it too, and the
		// two sides must agree on what is representable.
		if shift == 63 && b&0x7F > 1 {
			return 0, ErrOverflow
		}

		v |= uint64(b&0x7F) << shift
		if b < 0x80 {
			return v, nil
		}

		shift += 7
		if shift >= 64 {
			return 0, ErrOverflow
		}
	}

	return 0, ErrTruncated
}

// ReadVarInt decodes a lib0 signed varint. A magnitude that does not
// fit in 63 bits is ErrOverflow: lib0 stops at 2^53, so nothing yjs
// produces comes near it, and refusing is better than wrapping.
func (d *Decoder) ReadVarInt() (int64, error) {
	if d.pos >= len(d.buf) {
		return 0, ErrTruncated
	}

	r := d.buf[d.pos]
	d.pos++

	num := uint64(r & 0x3F)
	neg := r&0x40 != 0
	shift := uint(6)

	for r&0x80 != 0 {
		if d.pos >= len(d.buf) {
			return 0, ErrTruncated
		}

		r = d.buf[d.pos]
		d.pos++

		// Bits 62 and up: the byte at shift 62 may carry one bit, and
		// nothing beyond it may carry any.
		if shift > 62 || (shift == 62 && r&0x7F > 1) {
			return 0, ErrOverflow
		}

		num |= uint64(r&0x7F) << shift
		shift += 7
	}

	if neg {
		return -int64(num), nil
	}

	return int64(num), nil
}

// ReadVarString decodes a varstring (varuint length + UTF-8 bytes).
func (d *Decoder) ReadVarString() (string, error) {
	n, err := d.ReadVarUint()
	if err != nil {
		return "", err
	}

	end := d.pos + int(n)
	if end > len(d.buf) || end < d.pos {
		return "", ErrTruncated
	}

	s := string(d.buf[d.pos:end])
	d.pos = end

	return s, nil
}

// ReadAll returns the unread bytes and advances the cursor past them.
// Used to consume the opaque payload at the end of a frame.
func (d *Decoder) ReadAll() []byte {
	out := d.buf[d.pos:]
	d.pos = len(d.buf)

	return out
}

// ReadN returns the next n bytes and advances the cursor. Returns
// ErrTruncated if fewer than n bytes remain.
func (d *Decoder) ReadN(n int) ([]byte, error) {
	if n < 0 {
		return nil, ErrTruncated
	}

	if d.pos+n > len(d.buf) {
		return nil, ErrTruncated
	}

	out := d.buf[d.pos : d.pos+n]
	d.pos += n

	return out, nil
}
