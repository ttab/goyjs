package goyjs

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/ttab/goyjs/internal/lib0"
)

// The tree encoding is the one format in which document content
// crosses the ABI, in both directions: export and export_ref produce
// it, write_batch consumes it.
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

// maxTreeDepth is the deepest nesting the encoding carries, in both
// directions, as docs/abi.md §"Tree encoding" states it and the module
// enforces it on what it encodes and what it decodes. The decoder
// holds the same limit so the two sides stay one contract: a buffer
// deeper than the module can have produced is a bug on one side or the
// other, and is reported rather than followed down.
const maxTreeDepth = 256

// decodeTree reads one encoded value exported from doc. The buffer
// comes from the module the binding shipped with, so a malformed tree
// is a bug on one side or the other, never data; the error exists to
// name that bug. Every shared type in the tree is stamped with doc so
// the Node handle obtained from it can read the type again.
func decodeTree(buf []byte, doc *Doc) (Value, error) {
	dec := treeDecoder{d: lib0.NewDecoder(buf), doc: doc}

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
	d   *lib0.Decoder
	doc *Doc

	// depth is the nesting of the value being read: 0 for the top
	// value, one more for every value inside another - a container's
	// element, an attribute's value, an embed, a child.
	depth int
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
	if t.depth > maxTreeDepth {
		return Value{}, fmt.Errorf("tree nests deeper than the %d levels the encoding carries", maxTreeDepth)
	}

	t.depth++
	defer func() { t.depth-- }()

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
		r, err := t.ref()
		if err != nil {
			return Value{}, err
		}

		items, err := t.list()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindArray, doc: t.doc, ref: r, list: items}, nil
	case tagMap:
		r, err := t.ref()
		if err != nil {
			return Value{}, err
		}

		entries, err := t.dict()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindMap, doc: t.doc, ref: r, dict: entries}, nil
	case tagText:
		return t.richText(KindText)
	case tagXMLText:
		return t.richText(KindXMLText)
	case tagXMLElem:
		return t.xmlElement()
	case tagXMLFrag:
		r, err := t.ref()
		if err != nil {
			return Value{}, err
		}

		children, err := t.list()
		if err != nil {
			return Value{}, err
		}

		return Value{kind: KindXMLFrag, doc: t.doc, ref: r, children: children}, nil
	case tagDoc:
		return Value{kind: KindDoc}, nil
	case tagWeak:
		return Value{kind: KindWeak}, nil
	default:
		return Value{}, fmt.Errorf("unknown tree tag %d", tag)
	}
}

// ref reads a shared type's identity: the root marker, or the ID of
// the item holding it.
func (t *treeDecoder) ref() (ref, error) {
	marker, err := t.byte()
	if err != nil {
		return ref{}, err
	}

	switch marker {
	case refRoot:
		return ref{}, nil
	case refNested:
		client, err := t.d.ReadVarUint()
		if err != nil {
			return ref{}, err
		}

		clock, err := t.d.ReadVarUint()
		if err != nil {
			return ref{}, err
		}

		if clock > math.MaxUint32 {
			return ref{}, fmt.Errorf("ref clock %d exceeds u32", clock)
		}

		return ref{nested: true, client: client, clock: uint32(clock)}, nil
	default:
		return ref{}, fmt.Errorf("unknown ref marker %d", marker)
	}
}

// richText reads the payload TEXT and XML_TEXT share - ref, rendered
// string, UTF-16 length, node attributes, delta - into a Value of the
// given kind.
func (t *treeDecoder) richText(kind Kind) (Value, error) {
	r, err := t.ref()
	if err != nil {
		return Value{}, err
	}

	s, err := t.d.ReadVarString()
	if err != nil {
		return Value{}, err
	}

	n, err := t.d.ReadVarUint()
	if err != nil {
		return Value{}, err
	}

	if n > math.MaxUint32 {
		return Value{}, fmt.Errorf("text length %d exceeds u32", n)
	}

	attrs, err := t.dict()
	if err != nil {
		return Value{}, err
	}

	runs, err := t.delta()
	if err != nil {
		return Value{}, err
	}

	return Value{
		kind: kind, doc: t.doc, ref: r,
		str: s, length: int(n), attrs: attrs, delta: runs,
	}, nil
}

// xmlElement reads an XML_ELEM payload: ref, rendered string, tag,
// node attributes, children.
func (t *treeDecoder) xmlElement() (Value, error) {
	r, err := t.ref()
	if err != nil {
		return Value{}, err
	}

	s, err := t.d.ReadVarString()
	if err != nil {
		return Value{}, err
	}

	tag, err := t.d.ReadVarString()
	if err != nil {
		return Value{}, err
	}

	attrs, err := t.dict()
	if err != nil {
		return Value{}, err
	}

	children, err := t.list()
	if err != nil {
		return Value{}, err
	}

	return Value{
		kind: KindXMLElem, doc: t.doc, ref: r,
		str: s, tag: tag, attrs: attrs, children: children,
	}, nil
}

// delta reads an exported delta: runs and embeds, each followed by its
// format attributes. Retain and delete are input-only and refused.
func (t *treeDecoder) delta() ([]Run, error) {
	n, err := t.count()
	if err != nil {
		return nil, err
	}

	runs := make([]Run, 0, n)

	for i := 0; i < n; i++ {
		op, err := t.byte()
		if err != nil {
			return nil, err
		}

		var run Run

		switch op {
		case opText:
			s, err := t.d.ReadVarString()
			if err != nil {
				return nil, err
			}

			run.Text = s
		case opEmbed:
			v, err := t.value()
			if err != nil {
				return nil, err
			}

			run.Embed = &v
		case opRetain, opDelete:
			return nil, fmt.Errorf("delta op %d is input-only and cannot appear in an export", op)
		default:
			return nil, fmt.Errorf("unknown delta op %d", op)
		}

		attrs, err := t.dict()
		if err != nil {
			return nil, err
		}

		run.Attributes = attrs
		runs = append(runs, run)
	}

	return runs, nil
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
// marker, and the fields only the module can fill - the rendered
// string, the UTF-16 length - are written empty.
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
	case inputNull:
		e.WriteBytes([]byte{tagNull})
	case inputBool:
		b := byte(0)
		if in.bool {
			b = 1
		}

		e.WriteBytes([]byte{tagBool, b})
	case inputInt:
		e.WriteBytes([]byte{tagInt})
		e.WriteBytes(binary.LittleEndian.AppendUint64(nil, uint64(in.int)))
	case inputFloat:
		e.WriteBytes([]byte{tagFloat})
		e.WriteBytes(binary.LittleEndian.AppendUint64(nil, math.Float64bits(in.float)))
	case inputBytes:
		e.WriteBytes([]byte{tagBytes})
		e.WriteVarUint(uint64(len(in.bytes)))
		e.WriteBytes(in.bytes)
	case inputJSONMap:
		e.WriteBytes([]byte{tagJSONMap})
		encodeEntriesTo(e, in.mapV)
	case inputJSONArray:
		e.WriteBytes([]byte{tagJSONArray})
		encodeListTo(e, in.arrV)
	case inputMap:
		e.WriteBytes([]byte{tagMap, refRoot})
		encodeEntriesTo(e, in.mapV)
	case inputArray:
		e.WriteBytes([]byte{tagArray, refRoot})
		encodeListTo(e, in.arrV)
	case inputText, inputXMLText:
		tag := tagText
		if in.kind == inputXMLText {
			tag = tagXMLText
		}

		// ref, rendered string, length: the module's fields, empty.
		e.WriteBytes([]byte{tag, refRoot})
		e.WriteVarString("")
		e.WriteVarUint(0)
		encodeAttrsTo(e, in.attrs)
		encodeDeltaTo(e, in.delta)
	case inputXMLElem:
		e.WriteBytes([]byte{tagXMLElem, refRoot})
		e.WriteVarString("")
		e.WriteVarString(in.tag)
		encodeAttrsTo(e, in.attrs)
		encodeListTo(e, in.arrV)
	case inputXMLFrag:
		e.WriteBytes([]byte{tagXMLFrag, refRoot})
		encodeListTo(e, in.arrV)
	default:
		// Unreachable: every inputKind has a case above. Kept so a
		// kind added without an encoder writes something the module
		// accepts rather than nothing.
		e.WriteBytes([]byte{tagNull})
	}
}

func encodeEntriesTo(e *lib0.Encoder, entries map[string]Input) {
	e.WriteVarUint(uint64(len(entries)))

	for k, v := range entries {
		e.WriteVarString(k)
		encodeInputTo(e, v)
	}
}

func encodeListTo(e *lib0.Encoder, items []Input) {
	e.WriteVarUint(uint64(len(items)))

	for _, v := range items {
		encodeInputTo(e, v)
	}
}

// encodeAttrsTo writes an attribute map, node or format: the two share
// a layout and differ only in what values the module accepts, which
// checkFormatAttrs has already enforced for a format position.
func encodeAttrsTo(e *lib0.Encoder, attrs Attrs) {
	encodeEntriesTo(e, attrs)
}

// encodeDeltaTo writes a write delta. Empty text inserts are dropped,
// as yjs's applyDelta drops them; they would move nothing and insert
// nothing.
func encodeDeltaTo(e *lib0.Encoder, delta Delta) {
	n := 0

	for _, op := range delta {
		if !op.empty() {
			n++
		}
	}

	e.WriteVarUint(uint64(n))

	for _, op := range delta {
		if op.empty() {
			continue
		}

		e.WriteBytes([]byte{op.kind})

		switch op.kind {
		case opText:
			e.WriteVarString(op.text)
			encodeAttrsTo(e, op.attrs)
		case opEmbed:
			encodeInputTo(e, op.embed)
			encodeAttrsTo(e, op.attrs)
		case opRetain:
			e.WriteVarUint(uint64(op.n))
			encodeAttrsTo(e, op.attrs)
		case opDelete:
			e.WriteVarUint(uint64(op.n))
		}
	}
}

// empty reports whether the op inserts nothing and moves nothing: an
// Insert of the empty string.
func (op Op) empty() bool {
	return op.kind == opText && op.text == ""
}
