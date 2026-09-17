package goyjs

// #include <stdlib.h>
// #include "libyrs.h"
import "C"

import (
	"unsafe"
)

// Kind identifies the concrete shape of a Value returned by the
// read-only tree walk.
type Kind int

const (
	KindUndefined Kind = iota
	KindNull
	KindBool
	KindInt
	KindFloat
	KindString
	KindBytes
	KindJSONArray
	KindJSONMap
	KindArray   // YArray shared type.
	KindMap     // YMap shared type.
	KindText    // YText shared type (opaque; tree walk does not enter it).
	KindXMLElem // YXmlElement shared type (opaque).
	KindXMLText // YXmlText shared type (opaque).
	KindXMLFrag // YXmlFragment shared type (opaque).
	KindDoc     // Subdocument (opaque).
	KindWeak    // YWeakLink (opaque).
)

// Value is the decoded form of a yffi YOutput cell. Scalar payloads are
// copied into Go-owned memory at decode time; shared-type values
// (KindMap, KindArray, ...) carry a borrowed Branch pointer that is
// owned by the originating Doc and remains valid for the document's
// lifetime.
type Value struct {
	kind   Kind
	bool   bool
	int    int64
	float  float64
	str    string
	bytes  []byte
	branch *C.Branch // borrowed; owned by the source Doc.
	// JSON-shaped collections (Y_JSON_ARR / Y_JSON_MAP), decoded
	// eagerly.
	jsonArray []Value
	jsonMap   map[string]Value
}

// Kind reports the value's shape.
func (v Value) Kind() Kind { return v.kind }

// Bool returns the boolean payload (Kind == KindBool).
func (v Value) Bool() bool { return v.bool }

// Int returns the integer payload (Kind == KindInt).
func (v Value) Int() int64 { return v.int }

// Float returns the floating-point payload (Kind == KindFloat).
func (v Value) Float() float64 { return v.float }

// String returns the string payload (Kind == KindString).
func (v Value) String() string { return v.str }

// Bytes returns the binary payload (Kind == KindBytes).
func (v Value) Bytes() []byte { return v.bytes }

// JSONArray returns the JSON-shaped array payload (Kind == KindJSONArray).
func (v Value) JSONArray() []Value { return v.jsonArray }

// JSONMap returns the JSON-shaped map payload (Kind == KindJSONMap).
func (v Value) JSONMap() map[string]Value { return v.jsonMap }

// Map returns a borrowed handle to the nested YMap when Kind == KindMap.
// The returned *Map is valid for the document's lifetime; operations on
// it still require an active transaction.
func (v Value) Map() *Map {
	if v.kind != KindMap || v.branch == nil {
		return nil
	}

	return &Map{branch: v.branch}
}

// Array returns a borrowed handle to the nested YArray when
// Kind == KindArray. The returned *Array is valid for the document's
// lifetime; operations on it still require an active transaction.
func (v Value) Array() *Array {
	if v.kind != KindArray || v.branch == nil {
		return nil
	}

	return &Array{branch: v.branch}
}

// RichString renders the best-effort string content of a rich shared-type
// value (YText, YXmlText, YXmlElement) and reports true. For shared types
// with no string form (fragment, subdoc, weak) it returns ("", false).
//
// YText / YXmlText yield their plain text; YXmlElement yields its serialized
// XML. The value's borrowed branch is read through the supplied transaction,
// so the same caution as Map.Get / Array.Get applies: pass an already-open
// ReadTxn rather than calling Doc.Map inside one.
func (v Value) RichString(t *ReadTxn) (string, bool) {
	if v.branch == nil {
		return "", false
	}

	switch v.kind {
	case KindText:
		return cStringFree(C.ytext_string(v.branch, t.txn)), true
	case KindXMLText:
		return cStringFree(C.yxmltext_string(v.branch, t.txn)), true
	case KindXMLElem:
		return cStringFree(C.yxmlelem_string(v.branch, t.txn)), true
	case KindUndefined, KindNull, KindBool, KindInt, KindFloat,
		KindString, KindBytes, KindJSONArray, KindJSONMap,
		KindArray, KindMap, KindXMLFrag, KindDoc, KindWeak:
		return "", false
	}

	return "", false
}

// cStringFree converts a yffi-owned C string to a Go string and releases it
// with ystring_destroy. A nil input yields "".
func cStringFree(c *C.char) string {
	if c == nil {
		return ""
	}

	defer C.ystring_destroy(c)

	return C.GoString(c)
}

// ReadTxn is a read-only yrs transaction. It must be released with
// Commit. Open a single transaction per Doc and use it across all reads
// in a logical "view" — yrs serializes transactions per document and the
// binding enforces that with a mutex.
type ReadTxn struct {
	doc *Doc
	txn *C.YTransaction
}

// NewReadTxn opens a read transaction on the document.
//
// IMPORTANT: do not call Map(name) / Array(name) on the Doc while
// holding a ReadTxn — those calls take an internal write lock on the
// underlying yrs document and will deadlock against this transaction.
// Resolve root-type handles via Doc.Map / Doc.Array before opening the
// transaction.
func (d *Doc) NewReadTxn() *ReadTxn {
	d.txMu.Lock()

	return &ReadTxn{doc: d, txn: C.ydoc_read_transaction(d.ptr)}
}

// Commit releases the transaction.
func (t *ReadTxn) Commit() {
	if t.txn == nil {
		return
	}
	C.ytransaction_commit(t.txn)
	t.txn = nil
	t.doc.txMu.Unlock()
}

// Map returns a borrowed handle to the root YMap with the given name.
// Calling this on the Doc (rather than on a ReadTxn) is intentional:
// the underlying yffi `ymap` call may need to take a write lock to
// create the root type, so it must run outside any active transaction.
// The returned handle is valid for the document's lifetime.
func (d *Doc) Map(name string) *Map {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	d.txMu.Lock()
	defer d.txMu.Unlock()

	b := C.ymap(d.ptr, cName)
	if b == nil {
		return nil
	}

	return &Map{branch: b}
}

// Array returns a borrowed handle to the root YArray with the given
// name. See Map for the rationale on why this lives on Doc.
func (d *Doc) Array(name string) *Array {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	d.txMu.Lock()
	defer d.txMu.Unlock()

	b := C.yarray(d.ptr, cName)
	if b == nil {
		return nil
	}

	return &Array{branch: b}
}

// Map is a borrowed read-only view into a YMap. Operations require an
// active ReadTxn.
type Map struct {
	branch *C.Branch
}

// Len returns the number of entries in the map.
func (m *Map) Len(t *ReadTxn) int {
	return int(C.ymap_len(m.branch, t.txn))
}

// Get returns the value stored under key and true if present, or a zero
// Value and false otherwise.
func (m *Map) Get(t *ReadTxn, key string) (Value, bool) {
	cKey := C.CString(key)
	defer C.free(unsafe.Pointer(cKey))
	out := C.ymap_get(m.branch, t.txn, cKey)
	if out == nil {
		return Value{}, false
	}
	defer C.youtput_destroy(out)
	return decodeOutput(out), true
}

// ForEach iterates the map's entries in unspecified order. Iteration
// stops early if fn returns false.
func (m *Map) ForEach(t *ReadTxn, fn func(key string, value Value) bool) {
	it := C.ymap_iter(m.branch, t.txn)
	defer C.ymap_iter_destroy(it)
	for {
		entry := C.ymap_iter_next(it)
		if entry == nil {
			return
		}
		key := C.GoString(entry.key)
		v := decodeOutput(entry.value)
		stop := !fn(key, v)
		C.ymap_entry_destroy(entry)
		if stop {
			return
		}
	}
}

// Array is a borrowed read-only view into a YArray.
type Array struct {
	branch *C.Branch
}

// Len returns the number of elements in the array.
func (a *Array) Len() int {
	return int(C.yarray_len(a.branch))
}

// Get returns the element at index i and true, or a zero Value and
// false if i is out of range.
func (a *Array) Get(t *ReadTxn, i int) (Value, bool) {
	out := C.yarray_get(a.branch, t.txn, C.uint32_t(i))
	if out == nil {
		return Value{}, false
	}
	defer C.youtput_destroy(out)
	return decodeOutput(out), true
}

// ForEach iterates the array's elements in order. Iteration stops early
// if fn returns false.
func (a *Array) ForEach(t *ReadTxn, fn func(i int, value Value) bool) {
	it := C.yarray_iter(a.branch, t.txn)
	defer C.yarray_iter_destroy(it)
	for i := 0; ; i++ {
		out := C.yarray_iter_next(it)
		if out == nil {
			return
		}
		v := decodeOutput(out)
		stop := !fn(i, v)
		C.youtput_destroy(out)
		if stop {
			return
		}
	}
}

// decodeOutput converts a yffi YOutput cell to a goyjs Value. Scalars
// are copied into Go memory; shared-type cells capture the borrowed
// Branch pointer (which is owned by the source Doc and outlives any
// transaction).
//
//nolint:gocyclo // tag dispatch is naturally branchy.
func decodeOutput(out *C.YOutput) Value {
	if out == nil {
		return Value{kind: KindUndefined}
	}
	tag := int8(out.tag)
	switch tag {
	case C.Y_JSON_NULL:
		return Value{kind: KindNull}
	case C.Y_JSON_UNDEF:
		return Value{kind: KindUndefined}
	case C.Y_JSON_BOOL:
		flag := *(*C.uint8_t)(unsafe.Pointer(&out.value))
		return Value{kind: KindBool, bool: flag != 0}
	case C.Y_JSON_NUM:
		f := *(*C.double)(unsafe.Pointer(&out.value))
		return Value{kind: KindFloat, float: float64(f)}
	case C.Y_JSON_INT:
		i := *(*C.int64_t)(unsafe.Pointer(&out.value))
		return Value{kind: KindInt, int: int64(i)}
	case C.Y_JSON_STR:
		strPtr := *(**C.char)(unsafe.Pointer(&out.value))
		return Value{kind: KindString, str: C.GoString(strPtr)}
	case C.Y_JSON_BUF:
		bufPtr := *(**C.char)(unsafe.Pointer(&out.value))
		n := int(out.len)
		return Value{kind: KindBytes, bytes: C.GoBytes(unsafe.Pointer(bufPtr), C.int(n))}
	case C.Y_JSON_ARR:
		arrPtr := *(**C.YOutput)(unsafe.Pointer(&out.value))
		n := int(out.len)
		if n == 0 || arrPtr == nil {
			return Value{kind: KindJSONArray, jsonArray: nil}
		}
		cells := unsafe.Slice(arrPtr, n)
		items := make([]Value, n)
		for i := range cells {
			items[i] = decodeOutput(&cells[i])
		}
		return Value{kind: KindJSONArray, jsonArray: items}
	case C.Y_JSON_MAP:
		mapPtr := *(**C.YMapEntry)(unsafe.Pointer(&out.value))
		n := int(out.len)
		if n == 0 || mapPtr == nil {
			return Value{kind: KindJSONMap, jsonMap: map[string]Value{}}
		}
		cells := unsafe.Slice(mapPtr, n)
		entries := make(map[string]Value, n)
		for i := range cells {
			key := C.GoString(cells[i].key)
			entries[key] = decodeOutput(cells[i].value)
		}
		return Value{kind: KindJSONMap, jsonMap: entries}
	case C.Y_ARRAY:
		b := *(**C.Branch)(unsafe.Pointer(&out.value))
		return Value{kind: KindArray, branch: b}
	case C.Y_MAP:
		b := *(**C.Branch)(unsafe.Pointer(&out.value))
		return Value{kind: KindMap, branch: b}
	case C.Y_TEXT:
		b := *(**C.Branch)(unsafe.Pointer(&out.value))
		return Value{kind: KindText, branch: b}
	case C.Y_XML_ELEM:
		b := *(**C.Branch)(unsafe.Pointer(&out.value))
		return Value{kind: KindXMLElem, branch: b}
	case C.Y_XML_TEXT:
		b := *(**C.Branch)(unsafe.Pointer(&out.value))
		return Value{kind: KindXMLText, branch: b}
	case C.Y_XML_FRAG:
		b := *(**C.Branch)(unsafe.Pointer(&out.value))
		return Value{kind: KindXMLFrag, branch: b}
	case C.Y_DOC:
		return Value{kind: KindDoc}
	case C.Y_WEAK_LINK:
		return Value{kind: KindWeak}
	default:
		return Value{kind: KindUndefined}
	}
}
