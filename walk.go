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
	KindText    // YText shared type: Delta, Len, Attributes; RichString renders it.
	KindXMLElem // YXmlElement shared type: Tag, Attributes, Children; RichString renders it.
	KindXMLText // YXmlText shared type: Delta, Len, Attributes; RichString renders it.
	KindXMLFrag // YXmlFragment shared type: Children.
	KindDoc     // Subdocument (opaque).
	KindWeak    // YWeakLink (opaque).
)

// isNode reports whether the kind is one a Node addresses.
func (k Kind) isNode() bool {
	return k == KindText || k == KindXMLText || k == KindXMLElem || k == KindXMLFrag
}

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
// value: scalars are copied, and a shared type carries its whole
// subtree, decoded - a container its entries or elements, a text its
// delta and attributes, an XML node its attributes and children - so
// the Map, Array or delta obtained from it reads Go memory and makes
// no further call into the module. A Value stays valid after its
// ReadTxn is committed and after the Doc is closed; it is a snapshot,
// not a view. Node is how a shared type is read again.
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

	// The identity of a shared type: the Doc it was read from, the
	// ID of the item holding it, and - for the value a root export
	// returned - the root's kind and name.
	doc  *Doc
	ref  ref
	root rootRef

	// The structure of the rich kinds. length and delta belong to
	// KindText and KindXMLText, tag to KindXMLElem, children to
	// KindXMLElem and KindXMLFrag, attrs to all but KindXMLFrag.
	length   int
	attrs    map[string]Value
	delta    []Run
	tag      string
	children []Value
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
// the one the Value was read under. The handle also carries the
// identity of the map it was read from, so its write methods address
// that map under a later WriteTxn.
func (v Value) Map() *Map {
	if v.kind != KindMap {
		return nil
	}

	return &Map{doc: v.doc, root: v.root, ref: v.ref, entries: v.dict}
}

// Array returns the nested YArray when Kind == KindArray, and nil
// otherwise. See Map.
func (v Value) Array() *Array {
	if v.kind != KindArray {
		return nil
	}

	return &Array{doc: v.doc, root: v.root, ref: v.ref, items: v.list}
}

// Node returns a handle to the shared type the value was read from,
// for KindText, KindXMLText, KindXMLElem and KindXMLFrag, and nil for
// every other kind. The handle addresses the node by identity - the
// ID of the item holding it - so it keeps naming the same node under
// later transactions, whatever peers insert or delete around it; a
// root value's handle names the root.
func (v Value) Node() *Node {
	if !v.kind.isNode() {
		return nil
	}

	return &Node{doc: v.doc, root: v.root, ref: v.ref}
}

// Holds reports whether v was read from the shared type n addresses,
// or holds that type anywhere in its subtree: as an embed in a delta,
// a child of an element or fragment, an entry of a map, an element of
// an array or the value of a node attribute, recursively. It reads Go
// memory only - the snapshot already carries its whole subtree - and
// makes no call into the module.
//
// It is how a resolved position is placed in the value that holds the
// type it landed in. A position resolves into the innermost type - the
// paragraph block an editor embeds in a field, not the field - so
// Node.Same against the field's node is false for a caret in one of
// its blocks, and the field's Value Holds it. A nil n is held by
// nothing.
func (v Value) Holds(n *Node) bool {
	if n == nil {
		return false
	}

	if own := v.Node(); own != nil && own.Same(n) {
		return true
	}

	for _, run := range v.delta {
		if run.Embed != nil && run.Embed.Holds(n) {
			return true
		}
	}

	for _, child := range v.children {
		if child.Holds(n) {
			return true
		}
	}

	for _, attr := range v.attrs {
		if attr.Holds(n) {
			return true
		}
	}

	for _, elem := range v.list {
		if elem.Holds(n) {
			return true
		}
	}

	for _, entry := range v.dict {
		if entry.Holds(n) {
			return true
		}
	}

	return false
}

// Delta returns the text's content as a delta, for KindText and
// KindXMLText, and nil for every other kind. It is what yjs's
// toDelta() yields for the same text: runs in document order, each a
// text run or an embedded value with the format attributes in force
// over it. An embedded shared type carries its own subtree, so a text
// whose blocks are nested YXmlText nodes reads whole in one call.
func (v Value) Delta() []Run {
	if v.kind != KindText && v.kind != KindXMLText {
		return nil
	}

	return v.delta
}

// Len returns the text's length in UTF-16 code units, for KindText and
// KindXMLText, and 0 for every other kind. It is what yjs reports as
// the text's length: an embedded value counts as one unit, a
// character outside the Basic Multilingual Plane as two. It is the
// unit every index in this package counts; UTF16Len measures a Go
// string in it.
func (v Value) Len() int {
	if v.kind != KindText && v.kind != KindXMLText {
		return 0
	}

	return v.length
}

// Attributes returns the node's attributes - what yjs's getAttributes
// returns - for KindText, KindXMLText and KindXMLElem, and nil for
// every other kind. Unlike the format attributes on a Run, a node
// attribute may hold any kind, shared types included, because yjs
// stores them the way it stores map entries. The map is the Value's
// own; do not modify it.
func (v Value) Attributes() map[string]Value {
	if v.kind != KindText && v.kind != KindXMLText && v.kind != KindXMLElem {
		return nil
	}

	return v.attrs
}

// Attribute returns one node attribute and true, or a zero Value and
// false when the node has no such attribute or the kind has no
// attributes. See Attributes.
func (v Value) Attribute(key string) (Value, bool) {
	a, ok := v.Attributes()[key]

	return a, ok
}

// Tag returns the element's tag name, for KindXMLElem, and "" for
// every other kind.
func (v Value) Tag() string {
	if v.kind != KindXMLElem {
		return ""
	}

	return v.tag
}

// Children returns the node's children in document order, for
// KindXMLElem and KindXMLFrag, and nil for every other kind. Each
// child is a KindXMLText, KindXMLElem or KindXMLFrag value carrying
// its own subtree.
func (v Value) Children() []Value {
	if v.kind != KindXMLElem && v.kind != KindXMLFrag {
		return nil
	}

	return v.children
}

// RichString renders the string content of a rich shared-type value
// and reports true: YText yields its plain text, YXmlText its text
// with formatting as tags, YXmlElement its serialised XML. For every
// other kind - including KindString, whose payload is String, and
// KindXMLFrag, which has no rendering - it returns ("", false).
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
// caches each root and each nested node it exports: the first read
// fetches the whole subtree in one call into the module, and every
// read after that - nested maps, arrays and embedded nodes included -
// is Go memory access.
//
// Nothing crosses to the module for a ReadTxn; each export opens and
// commits its own yrs transaction. The type is the binding's mutex
// scope and cache.
//
// While one is open, every Doc method other than the handle
// constructors and ClientID takes the same mutex and deadlocks when
// called from the goroutine holding the transaction; the list is in
// the WriteTxn documentation and applies to both. Reads through the
// transaction, and no-transaction reads such as Array.Len, are fine.
type ReadTxn struct {
	doc *Doc

	// mu guards the cache. The transaction's owner holds txMu, but a
	// no-transaction read such as Array.Len from another goroutine
	// may look the cache up concurrently.
	mu    sync.Mutex
	roots map[rootRef]Value
	nodes map[ref]Value
	open  bool

	// scoped marks the read view of a WriteTxn, which shares the
	// scope's hold on txMu. Its Commit is a no-op: the scope owns the
	// release.
	scoped bool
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

	t := &ReadTxn{
		doc:   d,
		roots: make(map[rootRef]Value),
		nodes: make(map[ref]Value),
		open:  true,
	}
	d.reading.Store(t)

	return t
}

// Commit releases the transaction. Safe to call more than once. On
// the read view of a WriteTxn it does nothing: the scope's Commit or
// Discard releases both.
//
// The cache lock is held for the whole body. A no-transaction read on
// another goroutine may be inside tryRoot and therefore inside the
// instance, and txMu must not be released - which would admit a
// writer - until that read has left it.
func (t *ReadTxn) Commit() {
	if t.scoped {
		return
	}

	t.close()
}

// close ends the transaction and releases txMu, whoever owns it.
func (t *ReadTxn) close() {
	if !t.detach() {
		return
	}

	t.doc.txMu.Unlock()
}

// detach ends the view without releasing txMu, and reports whether it
// was open. No later read reaches the instance through it: a
// no-transaction reader that finds it in d.reading sees it closed and
// falls back to taking txMu, which its owner still holds. The cache
// lock is held for the body, so a reader already inside tryRoot - and
// therefore inside the instance - has left before detach returns.
// A WriteTxn detaches its view before its Commit calls into the
// module, which is what keeps such a reader out of the instance while
// the batch is being applied.
func (t *ReadTxn) detach() bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.open {
		return false
	}

	t.open = false
	t.doc.reading.Store(nil)

	return true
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

	v := t.doc.live().exportRoot(t.doc, kind, name)
	t.roots[ref] = v

	return v, true
}

// tryNode is tryRoot for a nested node addressed by ref.
func (t *ReadTxn) tryNode(r ref) (Value, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.open {
		return Value{}, false
	}

	if v, ok := t.nodes[r]; ok {
		return v, true
	}

	v := t.doc.live().exportNode(t.doc, r)
	t.nodes[r] = v

	return v, true
}

// exportRoot fetches a root's whole subtree. The caller holds txMu.
func (in *instance) exportRoot(doc *Doc, kind rootKind, name string) Value {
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

	v, err := decodeTree(buf, doc)
	if err != nil {
		panic(err)
	}

	want := map[rootKind]Kind{
		rootMap:     KindMap,
		rootArray:   KindArray,
		rootText:    KindText,
		rootXMLFrag: KindXMLFrag,
	}[kind]

	if v.kind != want {
		panic(fmt.Sprintf("goyjs: export of root %q returned kind %s, want %s", name, v.kind, want))
	}

	v.root = rootRef{kind: kind, name: name}

	return v
}

// exportNode fetches the subtree of the nested type the ref names, or
// a KindUndefined value when the document does not hold it, holds a
// scalar under that ID, or has deleted it. The caller holds txMu.
func (in *instance) exportNode(doc *Doc, r ref) Value {
	buf, err := in.buffer("export_ref", in.exportRef,
		uint64(in.handle), r.client, uint64(r.clock))
	if err != nil {
		panic(err)
	}

	v, err := decodeTree(buf, doc)
	if err != nil {
		panic(err)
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

	return d.live().exportRoot(d, kind, name)
}

// nodeValue reads a nested node under a transaction, resolved as
// rootValue resolves one.
func (d *Doc) nodeValue(t *ReadTxn, r ref) Value {
	if t != nil {
		if t.doc != d {
			panic("goyjs: ReadTxn belongs to another Doc")
		}

		v, ok := t.tryNode(r)
		if !ok {
			panic("goyjs: read through a committed ReadTxn")
		}

		return v
	}

	if open := d.reading.Load(); open != nil {
		if open.doc != d {
			panic("goyjs: ReadTxn belongs to another Doc")
		}

		if v, ok := open.tryNode(r); ok {
			return v
		}
	}

	d.txMu.Lock()
	defer d.txMu.Unlock()

	return d.live().exportNode(d, r)
}

// Map returns a handle to the root YMap with the given name. The
// handle is valid for the document's lifetime; its reads take a
// ReadTxn and its writes a WriteTxn. Reading creates nothing: a root
// the document has never seen reads as an empty map and stays absent.
// Writing creates the root if the document has not seen it.
func (d *Doc) Map(name string) *Map {
	return &Map{doc: d, root: rootRef{kind: rootMap, name: name}}
}

// Array returns a handle to the root YArray with the given name. See
// Map.
func (d *Doc) Array(name string) *Array {
	return &Array{doc: d, root: rootRef{kind: rootArray, name: name}}
}

// Map is a handle to a YMap: a root, whose reads resolve through the
// ReadTxn each read takes, or a nested map carrying its decoded
// entries and the identity of the item holding it. Reads take a
// ReadTxn; writes take a WriteTxn.
type Map struct {
	doc     *Doc
	root    rootRef
	ref     ref
	entries map[string]Value
}

func (m *Map) resolve(t *ReadTxn) map[string]Value {
	if m.ref.nested {
		return m.entries
	}

	return m.doc.rootValue(t, rootMap, m.root.name).dict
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

// Array is a handle to a YArray: a root, or a nested array carrying
// its decoded elements and the identity of the item holding it. Reads
// take a ReadTxn; writes take a WriteTxn.
type Array struct {
	doc   *Doc
	root  rootRef
	ref   ref
	items []Value
}

func (a *Array) resolve(t *ReadTxn) []Value {
	if a.ref.nested {
		return a.items
	}

	return a.doc.rootValue(t, rootArray, a.root.name).list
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
