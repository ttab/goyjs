package lib0

import (
	"bytes"
	"errors"
	"testing"
)

// TestVarUintVectors checks canonical encoding boundaries that match
// the lib0 reference test vectors.
func TestVarUintVectors(t *testing.T) {
	cases := []struct {
		v   uint64
		enc []byte
	}{
		{0, []byte{0x00}},
		{1, []byte{0x01}},
		{127, []byte{0x7F}},
		{128, []byte{0x80, 0x01}},
		{129, []byte{0x81, 0x01}},
		{255, []byte{0xFF, 0x01}},
		{256, []byte{0x80, 0x02}},
		{16383, []byte{0xFF, 0x7F}},
		{16384, []byte{0x80, 0x80, 0x01}},
		{1<<32 - 1, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0x0F}},
	}
	for _, c := range cases {
		var e Encoder
		e.WriteVarUint(c.v)

		if !bytes.Equal(e.Bytes(), c.enc) {
			t.Errorf("encode %d: got % x, want % x", c.v, e.Bytes(), c.enc)
		}

		d := NewDecoder(e.Bytes())

		got, err := d.ReadVarUint()
		if err != nil {
			t.Errorf("decode %d: %v", c.v, err)

			continue
		}

		if got != c.v {
			t.Errorf("decode %d: got %d", c.v, got)
		}

		if !d.EOF() {
			t.Errorf("decode %d: %d bytes remaining", c.v, len(d.Remaining()))
		}
	}
}

func TestVarStringRoundTrip(t *testing.T) {
	cases := []string{
		"",
		"hello",
		"hello world",
		"å räksmörgås",
		"🚀 emoji 🎉",
		string(make([]byte, 200)),
	}
	for _, s := range cases {
		var e Encoder
		e.WriteVarString(s)
		d := NewDecoder(e.Bytes())

		got, err := d.ReadVarString()
		if err != nil {
			t.Errorf("decode %q: %v", s, err)

			continue
		}

		if got != s {
			t.Errorf("round-trip %q: got %q", s, got)
		}
	}
}

func TestDecodeTruncated(t *testing.T) {
	d := NewDecoder([]byte{0x80})
	if _, err := d.ReadVarUint(); !errors.Is(err, ErrTruncated) {
		t.Errorf("readVarUint on truncated: %v, want ErrTruncated", err)
	}

	var e Encoder
	e.WriteVarUint(10)
	e.WriteBytes([]byte("abcd"))

	d2 := NewDecoder(e.Bytes())
	if _, err := d2.ReadVarString(); !errors.Is(err, ErrTruncated) {
		t.Errorf("readVarString on truncated: %v, want ErrTruncated", err)
	}
}

func TestDecodeOverflow(t *testing.T) {
	// 11 bytes of 0xFF: shift reaches 70 before we'd terminate.
	d := NewDecoder(bytes.Repeat([]byte{0xFF}, 11))
	if _, err := d.ReadVarUint(); !errors.Is(err, ErrOverflow) {
		t.Errorf("readVarUint on overflow: %v, want ErrOverflow", err)
	}
}

func TestReadAll(t *testing.T) {
	var e Encoder
	e.WriteVarUint(7)
	e.WriteBytes([]byte("payload"))
	d := NewDecoder(e.Bytes())

	n, err := d.ReadVarUint()
	if err != nil {
		t.Fatal(err)
	}

	if n != 7 {
		t.Fatalf("varuint = %d, want 7", n)
	}

	got := d.ReadAll()
	if string(got) != "payload" {
		t.Fatalf("ReadAll = %q, want payload", got)
	}

	if !d.EOF() {
		t.Errorf("not EOF after ReadAll")
	}
}

// TestVarIntVectors holds the signed varint to what lib0's writeVarInt
// produces: six bits then the sign in the first byte, seven bits per
// byte after it.
func TestVarIntVectors(t *testing.T) {
	cases := []struct {
		v   int64
		enc []byte
	}{
		{0, []byte{0x00}},
		{1, []byte{0x01}},
		{-1, []byte{0x41}},
		{63, []byte{0x3F}},
		{-63, []byte{0x7F}},
		{64, []byte{0x80, 0x01}},
		{-64, []byte{0xC0, 0x01}},
		{300, []byte{0xAC, 0x04}},
		{-300, []byte{0xEC, 0x04}},
		{1 << 53, []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x20}},
	}
	for _, c := range cases {
		var e Encoder
		e.WriteVarInt(c.v)

		if !bytes.Equal(e.Bytes(), c.enc) {
			t.Errorf("encode %d: got % x, want % x", c.v, e.Bytes(), c.enc)
		}

		d := NewDecoder(e.Bytes())

		got, err := d.ReadVarInt()
		if err != nil {
			t.Fatalf("decode %d: %v", c.v, err)
		}

		if got != c.v {
			t.Errorf("decode % x: got %d, want %d", c.enc, got, c.v)
		}

		if !d.EOF() {
			t.Errorf("decode % x: %d bytes left", c.enc, len(d.Remaining()))
		}
	}
}

// TestVarIntEdges covers the widest values that round-trip, and the
// two ways a buffer fails to hold one.
func TestVarIntEdges(t *testing.T) {
	for _, v := range []int64{1<<63 - 1, -(1<<63 - 1)} {
		var e Encoder
		e.WriteVarInt(v)

		got, err := NewDecoder(e.Bytes()).ReadVarInt()
		if err != nil || got != v {
			t.Errorf("round trip %d: got %d, %v", v, got, err)
		}
	}

	if _, err := NewDecoder([]byte{0x80}).ReadVarInt(); !errors.Is(err, ErrTruncated) {
		t.Errorf("continuation with nothing after it: err=%v, want ErrTruncated", err)
	}

	if _, err := NewDecoder(nil).ReadVarInt(); !errors.Is(err, ErrTruncated) {
		t.Errorf("empty: err=%v, want ErrTruncated", err)
	}

	// Ten bytes of continuation carry more than 63 bits.
	over := []byte{0xBF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x7F}
	if _, err := NewDecoder(over).ReadVarInt(); !errors.Is(err, ErrOverflow) {
		t.Errorf("overlong: err=%v, want ErrOverflow", err)
	}
}
