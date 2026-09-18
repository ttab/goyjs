package goyjs

import (
	"fmt"
	"sync"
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
	KindText    // YText shared type; RichString renders it.
	KindXMLElem // YXmlElement shared type; RichString renders it.
	KindXMLText // YXmlText shared type; RichString renders it.
	KindXMLFrag // YXmlFragment shared type (opaque).
	KindDoc     // Subdocument (opaque).
	KindWeak    // YWeakLink (opaque).
)

// String returns the constant's name without the Kind prefix, lower
// cased: "map", "xml_elem", "json_array". A consumer's error messages
// are the reason this exists - a bare Kind formats as an integer.
func (k Kind) String() string {
	switch k {
	case KindUndefined:
		return "undefined"
	case KindNull:
		return "null"
	case KindBool:
		return "bool"
	case KindInt:
		return "int"
	case KindFloat:
		return "float"
	case KindString:
		return "string"
	case KindBytes:
		return "bytes"
	case KindJSONArray:
		return "json_array"
	case KindJSONMap:
		return "json_map"
	case KindArray:
		return "array"
	case KindMap:
		return "map"
	case KindText:
		return "text"
	case KindXMLElem:
		return "xml_elem"
	case KindXMLText:
		return "xml_text"
	case KindXMLFrag:
		return "xml_frag"
	case KindDoc:
		return "doc"
	case KindWeak:
		return "weak"
	}

	return fmt.Sprintf("Kind(%d)", int(k))
}

// Value is one node of an exported document tree. It is a plain Go
// value: scalars are copied, and a shared container (KindMap,
// KindArray) carries its whole subtree, decoded, so the Map or Array
// obtained from it reads Go memory and makes no further call into the
// module. A Value stays valid after its ReadTxn is committed and after
// the Doc is closed; it is a snapshot, not a view.
type Value struct {
	kind  Kind
	bool  bool
	int   int64
	float float64
	// str is the string payload of KindString, and the rendered text
	// of KindText, KindXMLText and KindXMLElem; the accessors keep the
	// two apart.
	str   string
	bytes []byte
	// list holds the elements of KindJSONArray and KindArray, dict
	// the entries of KindJSONMap and KindMap; kind says which.
	list []Value
	dict map[string]Value
}

// Kind reports the value's shape.
func (v Value) Kind() Kind { return v.kind }

// Bool returns the boolean payload (Kind == KindBool).
func (v Value) Bool() bool { return v.bool }

// Int returns the integer payload (Kind == KindInt).
func (v Value) Int() int64 { return v.int }

// Float returns the floating-point payload (Kind == KindFloat).
func (v Value) Float() float64 { return v.float }

// String returns the string payload when Kind == KindString and ""
// otherwise. It is an accessor, not a fmt.Stringer rendering: a rich
// type's text comes from RichString, and every other kind is "". A
// Value printed with %v or %s therefore shows nothing unless it holds
// a string - print Kind alongside it, which formats as its name.
func (v Value) String() string {
	if v.kind != KindString {
		return ""
	}

	return v.str
}

// Bytes returns the binary payload (Kind == KindBytes).
func (v Value) Bytes() []byte { return v.bytes }

// JSONArray returns the JSON-shaped array payload (Kind == KindJSONArray).
func (v Value) JSONArray() []Value {
	if v.kind != KindJSONArray {
		return nil
	}

	return v.list
}

// JSONMap returns the JSON-shaped map payload (Kind == KindJSONMap).
func (v Value) JSONMap() map[string]Value {
	if v.kind != KindJSONMap {
		return nil
	}

	return v.dict
}

// Map returns the nested YMap when Kind == KindMap, and nil otherwise.
// The Map reads the subtree the Value already holds; the ReadTxn its
// methods take is accepted for uniformity with root maps and may be
// the one the Value was read under.
func (v Value) Map() *Map {
	if v.kind != KindMap {
		return nil
	}

	return &Map{entries: v.dict}
}

// Array returns the nested YArray when Kind == KindArray, and nil
// otherwise. See Map.
func (v Value) Array() *Array {
	if v.kind != KindArray {
		return nil
	}

	return &Array{items: v.list}
}

// RichString renders the string content of a rich shared-type value
// and reports true: YText and YXmlText yield their plain text,
// YXmlElement its serialised XML. For every other kind - including
// KindString, whose payload is String - it returns ("", false).
//
// It takes no transaction, unlike the readers on Map and Array: the
// module rendered the text during the export that produced the Value,
// so there is nothing left to read.
func (v Value) RichString() (string, bool) {
	switch v.kind {
	case KindText, KindXMLText, KindXMLElem:
		return v.str, true
	case KindUndefined, KindNull, KindBool, KindInt, KindFloat,
		KindString, KindBytes, KindJSONArray, KindJSONMap,
		KindArray, KindMap, KindXMLFrag, KindDoc, KindWeak:
		return "", false
	}

	return "", false
}

// ReadTxn is a consistent read view of a Doc. It holds the document's
// mutex until Commit, so nothing can change underneath it, and it
// caches each root it exports: the first read of a root fetches the
// whole subtree in one call into the module, and every read after that
// - nested maps and arrays included - is Go memory access.
//
// Nothing crosses to the module for a ReadTxn; each export opens and
// commits its own yrs transaction. The type is the binding's mutex
// scope and cache.
type ReadTxn struct {
	doc *Doc

	// mu guards the cache. The transaction's owner holds txMu, but a
	// no-transaction read such as Array.Len from another goroutine
	// may look the cache up concurrently.
	mu    sync.Mutex
	roots map[rootRef]Value
	open  bool
}

type rootRef struct {
	kind rootKind
	name string
}

// NewReadTxn opens a read transaction on the document. Commit it to
// release the document; until then every other call on the Doc blocks.
//
// Doc.Map and Doc.Array may be called before or after this: they touch
// nothing and cannot deadlock against an open transaction. Resolving
// roots first remains the idiomatic order.
func (d *Doc) NewReadTxn() *ReadTxn {
	d.txMu.Lock()

	if d.inst == nil {
		d.txMu.Unlock()
		panic("goyjs: use of a closed Doc")
	}

	t := &ReadTxn{doc: d, roots: make(map[rootRef]Value), open: true}
	d.reading.Store(t)

	return t
}

// Commit releases the transaction. Safe to call more than once.
//
// The cache lock is held for the whole body. A no-transaction read on
// another goroutine may be inside tryRoot and therefore inside the
// instance, and txMu must not be released - which would admit a
// writer - until that read has left it.
func (t *ReadTxn) Commit() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.open {
		return
	}

	t.open = false
	t.doc.reading.Store(nil)
	t.doc.txMu.Unlock()
}

// root returns the exported tree of a named root, from the cache or
// the module. Reading through a committed transaction is a caller
// error and panics.
func (t *ReadTxn) root(kind rootKind, name string) Value {
	v, ok := t.tryRoot(kind, name)
	if !ok {
		panic("goyjs: read through a committed ReadTxn")
	}

	return v
}

// tryRoot is root for a transaction the caller found rather than was
// handed: it reports false for a committed transaction instead of
// panicking, so the caller can fall back to a transaction of its own.
func (t *ReadTxn) tryRoot(kind rootKind, name string) (Value, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.open {
		return Value{}, false
	}

	ref := rootRef{kind: kind, name: name}

	if v, ok := t.roots[ref]; ok {
		return v, true
	}

	v := t.doc.live().exportRoot(kind, name)
	t.roots[ref] = v

	return v, true
}

// exportRoot fetches a root's whole subtree. The caller holds txMu.
func (in *instance) exportRoot(kind rootKind, name string) Value {
	op := "export"

	ptr, n, err := in.putString(name)
	if err != nil {
		panic(err)
	}

	defer in.free(ptr, n)

	buf, err := in.buffer(op, in.export,
		uint64(in.handle), uint64(kind), uint64(ptr), uint64(n), 0, 0)
	if err != nil {
		panic(err)
	}

	v, err := decodeTree(buf)
	if err != nil {
		panic(err)
	}

	if want := map[rootKind]Kind{rootMap: KindMap, rootArray: KindArray}[kind]; v.kind != want {
		panic(fmt.Sprintf("goyjs: export of root %q returned kind %s, want %s", name, v.kind, want))
	}

	return v
}

// rootValue reads a root under a transaction: the one given, else the
// one the Doc has open, else a transaction of its own for the call.
func (d *Doc) rootValue(t *ReadTxn, kind rootKind, name string) Value {
	if t != nil {
		if t.doc != d {
			panic("goyjs: ReadTxn belongs to another Doc")
		}

		return t.root(kind, name)
	}

	// The transaction the Doc has open, if it has one. It can commit
	// between the load and the read, in which case the read falls back
	// to a transaction of its own: a caller that never asked for a
	// transaction cannot be held to its lifetime.
	if open := d.reading.Load(); open != nil {
		if open.doc != d {
			panic("goyjs: ReadTxn belongs to another Doc")
		}

		if v, ok := open.tryRoot(kind, name); ok {
			return v
		}
	}

	d.txMu.Lock()
	defer d.txMu.Unlock()

	return d.live().exportRoot(kind, name)
}

// Map returns a handle to the root YMap with the given name. The
// handle is valid for the document's lifetime; its reads take a
// ReadTxn. Reading creates nothing: a root the document has never seen
// reads as an empty map and stays absent.
func (d *Doc) Map(name string) *Map {
	return &Map{doc: d, name: name}
}

// Array returns a handle to the root YArray with the given name. See
// Map.
func (d *Doc) Array(name string) *Array {
	return &Array{doc: d, name: name}
}

// Map is a read-only view of a YMap: a root, resolved through the
// ReadTxn each read takes, or a nested map carrying its decoded
// entries.
type Map struct {
	doc     *Doc
	name    string
	entries map[string]Value
}

func (m *Map) resolve(t *ReadTxn) map[string]Value {
	if m.doc == nil {
		return m.entries
	}

	return m.doc.rootValue(t, rootMap, m.name).dict
}

// Len returns the number of entries in the map.
func (m *Map) Len(t *ReadTxn) int {
	return len(m.resolve(t))
}

// Get returns the value stored under key and true if present, or a zero
// Value and false otherwise.
func (m *Map) Get(t *ReadTxn, key string) (Value, bool) {
	v, ok := m.resolve(t)[key]

	return v, ok
}

// ForEach iterates the map's entries in unspecified order. Iteration
// stops early if fn returns false.
func (m *Map) ForEach(t *ReadTxn, fn func(key string, value Value) bool) {
	for k, v := range m.resolve(t) {
		if !fn(k, v) {
			return
		}
	}
}

// Array is a read-only view of a YArray: a root, or a nested array
// carrying its decoded elements.
type Array struct {
	doc   *Doc
	name  string
	items []Value
}

func (a *Array) resolve(t *ReadTxn) []Value {
	if a.doc == nil {
		return a.items
	}

	return a.doc.rootValue(t, rootArray, a.name).list
}

// Len returns the number of elements in the array. It takes no
// transaction: a nested array holds its elements, and a root array is
// read through the Doc's open ReadTxn if there is one, else under a
// transaction of its own.
func (a *Array) Len() int {
	return len(a.resolve(nil))
}

// Get returns the element at index i and true, or a zero Value and
// false if i is out of range.
func (a *Array) Get(t *ReadTxn, i int) (Value, bool) {
	items := a.resolve(t)
	if i < 0 || i >= len(items) {
		return Value{}, false
	}

	return items[i], true
}

// ForEach iterates the array's elements in order. Iteration stops early
// if fn returns false.
func (a *Array) ForEach(t *ReadTxn, fn func(i int, value Value) bool) {
	for i, v := range a.resolve(t) {
		if !fn(i, v) {
			return
		}
	}
}
