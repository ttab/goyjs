package goyjs

import "fmt"

// Input is a value to be written into the document: the payload of
// Map.Set, Array.Push, Node.InsertEmbed, Node.SetAttribute and the
// other write methods, and the shape a rich value is created in.
// Construct one with the functions below; the zero Input is the empty
// string.
//
// Two families of constructor exist because yjs stores two families
// of value. JSON values - String, Null, Bool, Int, Float, Bytes,
// JSONMap, JSONArray - are stored as one item and read back as the
// JSON kinds. Shared types - MapValue, ArrayValue, TextValue,
// XMLTextValue, XMLElementValue, XMLFragmentValue - become nested
// collaborative types that peers edit concurrently, and read back as
// KindMap, KindArray and the rich kinds. A rich Input carries its
// whole content: node attributes, a delta, a tag, children. It is
// created and filled inside the transaction that writes it, so a peer
// never sees the node empty.
type Input struct {
	kind  inputKind
	str   string
	bool  bool
	int   int64
	float float64
	bytes []byte
	// mapV holds the entries of inputMap and inputJSONMap; arrV the
	// elements of inputArray and inputJSONArray and the children of
	// inputXMLElem and inputXMLFrag.
	mapV map[string]Input
	arrV []Input
	// attrs, delta and tag are the rich kinds' content.
	attrs Attrs
	delta Delta
	tag   string
}

type inputKind int

// The zero value is inputString so that a zero Input is an empty
// string, which is what it has always been.
const (
	inputString inputKind = iota
	inputMap
	inputArray
	inputNull
	inputBool
	inputInt
	inputFloat
	inputBytes
	inputJSONMap
	inputJSONArray
	inputText
	inputXMLText
	inputXMLElem
	inputXMLFrag
)

func (k inputKind) String() string {
	switch k {
	case inputString:
		return "string"
	case inputMap:
		return "map"
	case inputArray:
		return "array"
	case inputNull:
		return "null"
	case inputBool:
		return "bool"
	case inputInt:
		return "int"
	case inputFloat:
		return "float"
	case inputBytes:
		return "bytes"
	case inputJSONMap:
		return "json_map"
	case inputJSONArray:
		return "json_array"
	case inputText:
		return "text"
	case inputXMLText:
		return "xml_text"
	case inputXMLElem:
		return "xml_elem"
	case inputXMLFrag:
		return "xml_frag"
	}

	return fmt.Sprintf("inputKind(%d)", int(k))
}

// isJSON reports whether the kind is stored as a JSON value: the only
// kinds a format attribute may hold.
func (k inputKind) isJSON() bool {
	switch k {
	case inputString, inputNull, inputBool, inputInt, inputFloat,
		inputBytes, inputJSONMap, inputJSONArray:
		return true
	case inputMap, inputArray, inputText, inputXMLText, inputXMLElem, inputXMLFrag:
		return false
	}

	return false
}

// isXMLNode reports whether the kind may be a child of a YXmlElement or
// YXmlFragment: yjs allows exactly the three XML kinds there.
func (k inputKind) isXMLNode() bool {
	return k == inputXMLText || k == inputXMLElem || k == inputXMLFrag
}

// String wraps a string scalar as an Input.
func String(v string) Input { return Input{kind: inputString, str: v} }

// Null is the JSON null. As a format attribute value it removes the
// attribute over the range being formatted, as {bold: null} does in
// yjs.
func Null() Input { return Input{kind: inputNull} }

// Bool wraps a boolean as an Input.
func Bool(v bool) Input { return Input{kind: inputBool, bool: v} }

// Int wraps a 64-bit integer as an Input. It is stored as yrs's
// BigInt and reads back as KindInt here and as a JavaScript BigInt in
// yjs, which is not what a browser expects of a number: a value meant
// for a yjs peer is a Float.
func Int(v int64) Input { return Input{kind: inputInt, int: v} }

// Float wraps a number as an Input. It is the JavaScript number, which
// is what every numeric value written by a yjs peer is.
func Float(v float64) Input { return Input{kind: inputFloat, float: v} }

// Bytes wraps binary data as an Input. It reads back as KindBytes here
// and as a Uint8Array in yjs.
func Bytes(v []byte) Input { return Input{kind: inputBytes, bytes: v} }

// JSONMap wraps a JSON object as an Input: one value, stored whole,
// whose entries must themselves be JSON kinds. It reads back as
// KindJSONMap. A collaborative map is MapValue.
func JSONMap(entries map[string]Input) Input {
	return Input{kind: inputJSONMap, mapV: entries}
}

// JSONArray wraps a JSON array as an Input: one value, stored whole,
// whose elements must themselves be JSON kinds. It reads back as
// KindJSONArray. A collaborative array is ArrayValue.
func JSONArray(items ...Input) Input {
	return Input{kind: inputJSONArray, arrV: items}
}

// MapValue wraps a map of nested Inputs as a YMap-valued Input. The
// keys become YMap keys; yjs maps are unordered.
func MapValue(entries map[string]Input) Input {
	return Input{kind: inputMap, mapV: entries}
}

// ArrayValue wraps a slice of nested Inputs as a YArray-valued Input.
func ArrayValue(items ...Input) Input {
	return Input{kind: inputArray, arrV: items}
}

// TextValue is a YText created empty and filled by applying delta, as
// Node.ApplyDelta would apply it to an empty text. It reads back as
// KindText.
func TextValue(delta Delta) Input {
	return Input{kind: inputText, delta: delta}
}

// XMLTextValue is a YXmlText created with the given node attributes -
// what yjs's setAttribute sets; the properties of a block in an
// editor's document - and filled by applying delta. It is the value a
// yjs editor stores per rich field, and the value such a field's
// blocks embed. It reads back as KindXMLText. attrs may be nil.
func XMLTextValue(attrs Attrs, delta Delta) Input {
	return Input{kind: inputXMLText, attrs: attrs, delta: delta}
}

// XMLElementValue is a YXmlElement with the given tag name, node
// attributes and children, in order. A child must be an XMLTextValue,
// XMLElementValue or XMLFragmentValue. It reads back as KindXMLElem.
func XMLElementValue(tag string, attrs Attrs, children ...Input) Input {
	return Input{kind: inputXMLElem, tag: tag, attrs: attrs, arrV: children}
}

// XMLFragmentValue is a YXmlFragment with the given children, in
// order. A child must be an XMLTextValue, XMLElementValue or
// XMLFragmentValue. It reads back as KindXMLFrag.
func XMLFragmentValue(children ...Input) Input {
	return Input{kind: inputXMLFrag, arrV: children}
}

// Attrs is a set of attributes to write: node attributes for
// SetAttribute, XMLTextValue and XMLElementValue, or format attributes
// for InsertWithAttributes, InsertEmbed, Format, Insert, Embed and
// Retain. The two positions take different values, because yjs
// stores them differently: a node attribute may hold any Input,
// shared types included, while a format attribute holds JSON kinds
// only - a shared type in a format position is refused when the op is
// recorded. A Null value in a format position removes that attribute
// over the range.
type Attrs map[string]Input

// Delta is a write delta in the form yjs's applyDelta takes: a
// sequence of ops applied at a cursor that starts at 0. Insert and
// Embed add content at the cursor and move it past what they added;
// Retain moves it, formatting what it passes over when given
// attributes; Delete removes content at the cursor without moving it.
// Every count is in UTF-16 code units, and an embedded value counts as
// one.
type Delta []Op

// Op is one op of a Delta. Construct one with Insert, Embed, Retain or
// Delete.
type Op struct {
	kind  byte
	text  string
	embed Input
	n     int
	attrs Attrs
}

// Insert is a text run with exactly the given format attributes. A nil
// or empty attrs is explicit and empty, as applyDelta's
// `op.attributes || {}` is: the run is unformatted whatever formatting
// is in force at the cursor. An empty text inserts nothing, as in yjs.
func Insert(text string, attrs Attrs) Op {
	return Op{kind: opText, text: text, attrs: attrs}
}

// Embed is an embedded value with the given format attributes. A JSON
// Input is what yjs's insertEmbed(index, {…}) stores; a shared-type
// Input - an XMLTextValue for a block - is integrated as a nested type
// and filled from its own content inside the same transaction.
func Embed(v Input, attrs Attrs) Op {
	return Op{kind: opEmbed, embed: v, attrs: attrs}
}

// Retain moves the cursor n units, formatting the units it passes over
// with attrs. A nil or empty attrs moves the cursor and formats
// nothing.
func Retain(n int, attrs Attrs) Op {
	return Op{kind: opRetain, n: n, attrs: attrs}
}

// Delete removes n units at the cursor.
func Delete(n int) Op {
	return Op{kind: opDelete, n: n}
}

// checkInput refuses an Input the module would refuse, with a message
// naming the position, so that a caller bug is reported when the op is
// recorded rather than from inside a batch.
func checkInput(in Input, where string) error {
	switch in.kind {
	case inputString, inputNull, inputBool, inputInt, inputFloat, inputBytes:
		return nil
	case inputJSONMap:
		for k, v := range in.mapV {
			if !v.kind.isJSON() {
				return fmt.Errorf("%s: JSON map entry %q holds a %s, which is not a JSON value", where, k, v.kind)
			}

			if err := checkInput(v, where); err != nil {
				return err
			}
		}

		return nil
	case inputJSONArray:
		for i, v := range in.arrV {
			if !v.kind.isJSON() {
				return fmt.Errorf("%s: JSON array element %d holds a %s, which is not a JSON value", where, i, v.kind)
			}

			if err := checkInput(v, where); err != nil {
				return err
			}
		}

		return nil
	case inputMap:
		for _, v := range in.mapV {
			if err := checkInput(v, where); err != nil {
				return err
			}
		}

		return nil
	case inputArray:
		for _, v := range in.arrV {
			if err := checkInput(v, where); err != nil {
				return err
			}
		}

		return nil
	case inputText, inputXMLText:
		if err := checkNodeAttrs(in.attrs, where); err != nil {
			return err
		}

		return checkDelta(in.delta, where)
	case inputXMLElem:
		if err := checkNodeAttrs(in.attrs, where); err != nil {
			return err
		}

		return checkChildren(in.arrV, where)
	case inputXMLFrag:
		return checkChildren(in.arrV, where)
	}

	return fmt.Errorf("%s: unknown input kind %d", where, int(in.kind))
}

func checkNodeAttrs(attrs Attrs, where string) error {
	for k, v := range attrs {
		if err := checkInput(v, fmt.Sprintf("%s: attribute %q", where, k)); err != nil {
			return err
		}
	}

	return nil
}

// checkFormatAttrs refuses a shared type in a format position: yjs
// writes format attributes as JSON, so nothing else can be one.
func checkFormatAttrs(attrs Attrs, where string) error {
	for k, v := range attrs {
		if !v.kind.isJSON() {
			return fmt.Errorf("%s: format attribute %q holds a %s; only JSON values format text", where, k, v.kind)
		}

		if err := checkInput(v, fmt.Sprintf("%s: format attribute %q", where, k)); err != nil {
			return err
		}
	}

	return nil
}

func checkChildren(children []Input, where string) error {
	for i, c := range children {
		if !c.kind.isXMLNode() {
			return fmt.Errorf("%s: child %d is a %s; a child must be an XML text, element or fragment", where, i, c.kind)
		}

		if err := checkInput(c, fmt.Sprintf("%s: child %d", where, i)); err != nil {
			return err
		}
	}

	return nil
}

func checkDelta(delta Delta, where string) error {
	for i, op := range delta {
		at := fmt.Sprintf("%s: delta op %d", where, i)

		switch op.kind {
		case opText:
			if err := checkFormatAttrs(op.attrs, at); err != nil {
				return err
			}
		case opEmbed:
			if err := checkInput(op.embed, at); err != nil {
				return err
			}

			if err := checkFormatAttrs(op.attrs, at); err != nil {
				return err
			}
		case opRetain:
			if op.n < 0 {
				return fmt.Errorf("%s: retain of %d units is negative", at, op.n)
			}

			if err := checkFormatAttrs(op.attrs, at); err != nil {
				return err
			}
		case opDelete:
			if op.n < 0 {
				return fmt.Errorf("%s: delete of %d units is negative", at, op.n)
			}
		default:
			return fmt.Errorf("%s: unknown delta op kind %d", at, op.kind)
		}
	}

	return nil
}
