package goyjs

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/ttab/goyjs/internal/lib0"
)

// The tree encoding is the one format in which document content
// crosses the ABI, in both directions: export and export_ref produce
// it, write_batch and the single-op write exports consume it.
// docs/abi.md §"Tree encoding" is the
// specification; this file is the Go side of it and must agree with
// rust/src/tree.rs byte for byte.
//
// A value is a tag byte followed by a payload whose shape the tag
// fixes. Variable-length payloads carry a lib0 varuint: a byte length
// for strings and bytes, an element count for containers, attribute
// maps and deltas. Every shared type carries a ref - the ID of the
// item holding it, or a marker for a root - and the rich types carry
// their structure: node attributes, a delta of runs and embeds for the
// text kinds, tag and children for the XML kinds. The tag numbering
// happens to follow Kind, but the decoder switches on tags by name;
// the numbering is not a promise.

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

// Ref markers: a shared type is a root, or is held by the item with
// the ID that follows.
const (
	refRoot   byte = 0
	refNested byte = 1
)

// Delta ops. Retain and delete are input-only; an exported delta holds
// runs and embeds.
const (
	opText   byte = 0
	opEmbed  byte = 1
	opRetain byte = 2
	opDelete byte = 3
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
		if err := t.ref(); err != nil {
			return Value{}, err
		}

		items, err := t.list()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindArray, list: items}, nil
	case tagMap:
		if err := t.ref(); err != nil {
			return Value{}, err
		}

		entries, err := t.dict()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindMap, dict: entries}, nil
	case tagText, tagXMLText:
		s, err := t.richText()
		if err != nil {
			return Value{}, err
		}

		kind := map[byte]Kind{tagText: KindText, tagXMLText: KindXMLText}[tag]

		return Value{kind: kind, str: s}, nil
	case tagXMLElem:
		s, err := t.xmlElement()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindXMLElem, str: s}, nil
	case tagXMLFrag:
		if err := t.ref(); err != nil {
			return Value{}, err
		}

		if _, err := t.list(); err != nil {
			return Value{}, err
		}

		return Value{kind: KindXMLFrag}, nil
	case tagDoc:
		return Value{kind: KindDoc}, nil
	case tagWeak:
		return Value{kind: KindWeak}, nil
	default:
		return Value{}, fmt.Errorf("unknown tree tag %d", tag)
	}
}

// ref reads a shared type's identity. A Value carries the rendered
// string of a rich type and the contents of a container; refs,
// attributes, deltas and children are read to find the end of the
// payload and dropped.
func (t *treeDecoder) ref() error {
	marker, err := t.byte()
	if err != nil {
		return err
	}

	switch marker {
	case refRoot:
		return nil
	case refNested:
		if _, err := t.d.ReadVarUint(); err != nil {
			return err
		}

		if _, err := t.d.ReadVarUint(); err != nil {
			return err
		}

		return nil
	default:
		return fmt.Errorf("unknown ref marker %d", marker)
	}
}

// richText reads the payload TEXT and XML_TEXT share - ref, rendered
// string, UTF-16 length, node attributes, delta - and returns the
// rendered string.
func (t *treeDecoder) richText() (string, error) {
	if err := t.ref(); err != nil {
		return "", err
	}

	s, err := t.d.ReadVarString()
	if err != nil {
		return "", err
	}

	if _, err := t.d.ReadVarUint(); err != nil {
		return "", err
	}

	if _, err := t.dict(); err != nil {
		return "", err
	}

	if err := t.delta(); err != nil {
		return "", err
	}

	return s, nil
}

// xmlElement reads an XML_ELEM payload - ref, rendered string, tag,
// node attributes, children - and returns the rendered string.
func (t *treeDecoder) xmlElement() (string, error) {
	if err := t.ref(); err != nil {
		return "", err
	}

	s, err := t.d.ReadVarString()
	if err != nil {
		return "", err
	}

	if _, err := t.d.ReadVarString(); err != nil {
		return "", err
	}

	if _, err := t.dict(); err != nil {
		return "", err
	}

	if _, err := t.list(); err != nil {
		return "", err
	}

	return s, nil
}

// delta reads an exported delta: runs and embeds, each followed by its
// format attributes. Retain and delete are input-only and refused.
func (t *treeDecoder) delta() error {
	n, err := t.count()
	if err != nil {
		return err
	}

	for i := 0; i < n; i++ {
		op, err := t.byte()
		if err != nil {
			return err
		}

		switch op {
		case opText:
			if _, err := t.d.ReadVarString(); err != nil {
				return err
			}
		case opEmbed:
			if _, err := t.value(); err != nil {
				return err
			}
		case opRetain, opDelete:
			return fmt.Errorf("delta op %d is input-only and cannot appear in an export", op)
		default:
			return fmt.Errorf("unknown delta op %d", op)
		}

		if _, err := t.dict(); err != nil {
			return err
		}
	}

	return nil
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

// encodeInput writes an Input in the tree encoding's input subset. A
// value being written has no identity yet, so its ref is the root
// marker.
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
		e.WriteBytes([]byte{tagMap, refRoot})
		e.WriteVarUint(uint64(len(in.mapV)))

		for k, child := range in.mapV {
			e.WriteVarString(k)
			encodeInputTo(e, child)
		}
	case inputArray:
		e.WriteBytes([]byte{tagArray, refRoot})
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
