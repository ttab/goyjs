package goyjs

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/ttab/goyjs/internal/lib0"
)

// The tree encoding is the one format in which document content
// crosses the ABI, in both directions: export produces it, map_set and
// array_push consume it. docs/abi.md §"Tree encoding" is the
// specification; this file is the Go side of it and must agree with
// rust/src/tree.rs byte for byte.
//
// A value is a tag byte followed by a payload whose shape the tag
// fixes. Variable-length payloads carry a lib0 varuint: a byte length
// for strings and bytes, an element count for containers. The tag
// numbering happens to follow Kind, but the decoder switches on tags by
// name; the numbering is not a promise.

const (
	tagUndefined byte = iota
	tagNull
	tagBool
	tagInt
	tagFloat
	tagString
	tagBytes
	tagJSONArray
	tagJSONMap
	tagArray
	tagMap
	tagText
	tagXMLElem
	tagXMLText
	tagXMLFrag
	tagDoc
	tagWeak
)

// decodeTree reads one encoded value. The buffer comes from the module
// the binding shipped with, so a malformed tree is a bug on one side or
// the other, never data; the error exists to name that bug.
func decodeTree(buf []byte) (Value, error) {
	dec := treeDecoder{d: lib0.NewDecoder(buf)}

	v, err := dec.value()
	if err != nil {
		return Value{}, fmt.Errorf("goyjs: decode exported tree: %w", err)
	}

	if !dec.d.EOF() {
		return Value{}, fmt.Errorf("goyjs: decode exported tree: %d trailing bytes", len(dec.d.Remaining()))
	}

	return v, nil
}

type treeDecoder struct {
	d *lib0.Decoder
}

func (t *treeDecoder) byte() (byte, error) {
	b, err := t.d.ReadN(1)
	if err != nil {
		return 0, err
	}

	return b[0], nil
}

// count reads a container's element count, refusing one larger than
// the bytes remaining. Every element takes at least one byte, so such
// a count cannot be honest, and accepting it would either reserve
// gigabytes or - once the count no longer fits an int and turns
// negative - decode a corrupt tree as an empty container with no error
// at all. The count that survives this is safe to preallocate.
func (t *treeDecoder) count() (int, error) {
	n, err := t.d.ReadVarUint()
	if err != nil {
		return 0, err
	}

	if remaining := len(t.d.Remaining()); n > uint64(remaining) {
		return 0, fmt.Errorf(
			"container count %d exceeds the %d bytes remaining", n, remaining)
	}

	return int(n), nil
}

//nolint:gocyclo // tag dispatch is naturally branchy.
func (t *treeDecoder) value() (Value, error) {
	tag, err := t.byte()
	if err != nil {
		return Value{}, err
	}

	switch tag {
	case tagUndefined:
		return Value{kind: KindUndefined}, nil
	case tagNull:
		return Value{kind: KindNull}, nil
	case tagBool:
		b, err := t.byte()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindBool, bool: b != 0}, nil
	case tagInt:
		raw, err := t.d.ReadN(8)
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindInt, int: int64(binary.LittleEndian.Uint64(raw))}, nil
	case tagFloat:
		raw, err := t.d.ReadN(8)
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindFloat, float: math.Float64frombits(binary.LittleEndian.Uint64(raw))}, nil
	case tagString:
		s, err := t.d.ReadVarString()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindString, str: s}, nil
	case tagBytes:
		n, err := t.d.ReadVarUint()
		if err != nil {
			return Value{}, err
		}

		if n > uint64(len(t.d.Remaining())) {
			return Value{}, lib0.ErrTruncated
		}

		raw, err := t.d.ReadN(int(n))
		if err != nil {
			return Value{}, err
		}

		out := make([]byte, len(raw))
		copy(out, raw)

		return Value{kind: KindBytes, bytes: out}, nil
	case tagJSONArray:
		items, err := t.list()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindJSONArray, list: items}, nil
	case tagJSONMap:
		entries, err := t.dict()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindJSONMap, dict: entries}, nil
	case tagArray:
		items, err := t.list()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindArray, list: items}, nil
	case tagMap:
		entries, err := t.dict()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindMap, dict: entries}, nil
	case tagText, tagXMLElem, tagXMLText:
		s, err := t.d.ReadVarString()
		if err != nil {
			return Value{}, err
		}

		kind := map[byte]Kind{tagText: KindText, tagXMLElem: KindXMLElem, tagXMLText: KindXMLText}[tag]

		return Value{kind: kind, str: s}, nil
	case tagXMLFrag:
		return Value{kind: KindXMLFrag}, nil
	case tagDoc:
		return Value{kind: KindDoc}, nil
	case tagWeak:
		return Value{kind: KindWeak}, nil
	default:
		return Value{}, fmt.Errorf("unknown tree tag %d", tag)
	}
}

func (t *treeDecoder) list() ([]Value, error) {
	n, err := t.count()
	if err != nil {
		return nil, err
	}

	items := make([]Value, 0, n)

	for i := 0; i < n; i++ {
		v, err := t.value()
		if err != nil {
			return nil, err
		}

		items = append(items, v)
	}

	return items, nil
}

func (t *treeDecoder) dict() (map[string]Value, error) {
	n, err := t.count()
	if err != nil {
		return nil, err
	}

	entries := make(map[string]Value, n)

	for i := 0; i < n; i++ {
		key, err := t.d.ReadVarString()
		if err != nil {
			return nil, err
		}

		v, err := t.value()
		if err != nil {
			return nil, err
		}

		entries[key] = v
	}

	return entries, nil
}

// encodeInput writes an Input in the tree encoding's input subset.
func encodeInput(in Input) []byte {
	var e lib0.Encoder

	encodeInputTo(&e, in)

	return e.Bytes()
}

func encodeInputTo(e *lib0.Encoder, in Input) {
	switch in.kind {
	case inputString:
		e.WriteBytes([]byte{tagString})
		e.WriteVarString(in.str)
	case inputMap:
		e.WriteBytes([]byte{tagMap})
		e.WriteVarUint(uint64(len(in.mapV)))

		for k, child := range in.mapV {
			e.WriteVarString(k)
			encodeInputTo(e, child)
		}
	case inputArray:
		e.WriteBytes([]byte{tagArray})
		e.WriteVarUint(uint64(len(in.arrV)))

		for _, child := range in.arrV {
			encodeInputTo(e, child)
		}
	default:
		// Unreachable: the zero Input is inputString, an empty
		// string, and the constructors produce nothing else. Kept so
		// a kind added without an encoder writes something the module
		// accepts rather than nothing.
		e.WriteBytes([]byte{tagNull})
	}
}
