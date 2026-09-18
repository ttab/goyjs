package goyjs

import (
	"errors"
	"fmt"

	"github.com/ttab/goyjs/internal/lib0"
)

// Writes.
//
// A write is a batch: a WriteTxn records ops as the write methods are
// called, and Commit sends them to the module in one write_batch
// call, which validates every op against the document and then applies
// them all in one yrs transaction, or refuses them all. A single
// applyDelta is therefore one transaction, and so is any sequence of
// ops recorded in one scope - a peer applying the resulting update
// sees the whole batch or none of it. The batch encoding is
// docs/abi.md §"Batch encoding"; this file is the Go side of it.
//
// Every index, length and count on a text is in UTF-16 code units, the
// unit yjs counts. An embedded value is one unit. UTF16Len measures a
// Go string in it.

// Batch op kinds, as docs/abi.md §"Batch encoding" numbers them.
const (
	wopMapSet          byte = 0
	wopMapDelete       byte = 1
	wopArrayInsert     byte = 2
	wopArrayPush       byte = 3
	wopArrayDelete     byte = 4
	wopTextInsert      byte = 5
	wopTextInsertEmbed byte = 6
	wopTextDelete      byte = 7
	wopTextFormat      byte = 8
	wopTextApplyDelta  byte = 9
	wopAttrSet         byte = 10
	wopAttrRemove      byte = 11
	wopXMLInsert       byte = 12
	wopXMLPush         byte = 13
	wopXMLDelete       byte = 14
)

// Target markers: a named root, created if absent, or a nested type
// by ref.
const (
	targetRoot byte = 0
	targetRef  byte = 1
)

// ErrStaleNode is the error a WriteError matches with errors.Is when a
// nested node the scope wrote to is gone: deleted by a peer, replaced
// by a lost concurrent create, or removed by an earlier op of the same
// scope - the value of a key the scope re-set or deleted, an embed
// inside a range it deleted, or anything nested under either. The
// first two are a normal outcome of concurrent editing, and the
// response is to re-read the parent and derive the edit again; the
// third is the scope's own ordering. The document is unchanged.
var ErrStaleNode = errors.New("goyjs: node is gone")

// ErrOutOfRange is the error a WriteError matches with errors.Is when
// an index or length falls outside the target's current length,
// counting the scope's own earlier ops, or when a text index falls
// between the two UTF-16 units of a surrogate pair. yjs would append,
// truncate or pad past the end and split the character inside a pair;
// the module refuses instead, because an index past the end is a view
// the caller has that the document no longer matches, an index inside
// a character is one no correct UTF-16 arithmetic produces, and in
// either case placing the edit somewhere else is the failure to
// prevent. The document is unchanged.
var ErrOutOfRange = errors.New("goyjs: index out of range")

// WriteError is a refused write: the batch a WriteTxn committed was
// not applied, and the document is as it was. Commit returns one for
// an op the module refused, and for an op the binding refused when it
// was recorded - a shared type in a format position, a negative index,
// a handle from another Doc - in which case nothing was sent.
//
// errors.Is(err, ErrStaleNode) and errors.Is(err, ErrOutOfRange) tell
// the two outcomes a caller acts on apart; anything else is a caller
// error, such as a text op on a map. Code is the module's status code
// and is for logging, as ApplyError.Code is.
type WriteError struct {
	// Index is the position in the scope of the op that was refused,
	// counting from the first op recorded, or -1 when the refusal is
	// not attributable to one op.
	Index int
	// Code is the module's status code for the refusal. See
	// docs/abi.md §"Errors".
	Code int
	// Message says what was refused and why.
	Message string
}

func (e *WriteError) Error() string {
	if e.Index < 0 {
		return fmt.Sprintf("goyjs: write refused (%s: %s)", codeName(e.Code), e.Message)
	}

	return fmt.Sprintf("goyjs: write refused at op %d (%s: %s)", e.Index, codeName(e.Code), e.Message)
}

// Is matches ErrStaleNode for a stale ref and ErrOutOfRange for an
// index or length the target cannot honour.
func (e *WriteError) Is(target error) bool {
	switch target {
	case ErrStaleNode:
		return e.Code == codeStaleRef
	case ErrOutOfRange:
		return e.Code == codeOutOfRange
	}

	return false
}

// WriteTxn is a write scope: a batch of ops applied as one yrs
// transaction. Open one with Doc.NewWriteTxn, or let Doc.Write open
// and close it. The scope holds the document's mutex from open to
// Commit or Discard, so nothing else can read or write the document
// while it is open, and the ops it records are applied together in one
// call into the module - a peer applying the resulting update sees all
// of them or none.
//
// Reads inside the scope go through ReadTxn, which returns the scope's
// read view. They see the document as it was when the scope opened;
// the scope's own writes become visible to the next transaction, not
// to this one. A read that takes no transaction - Array.Len, a Value
// read with a nil ReadTxn - goes through the same view while the scope
// is recording, from any goroutine; once Commit starts applying, such
// a read queues on the mutex until the scope releases, so it never
// enters the instance beside the batch and never sees it half
// applied.
//
// Every other Doc method takes the mutex the scope holds and deadlocks
// when called from inside it: NewReadTxn, NewWriteTxn and Write, the
// single-op writes MapSet, MapSetString, MapDelete, ArrayPush and
// ArrayPushString, ApplyUpdateV1 and ApplyUpdateV2, StateVectorV1,
// EncodeStateV1, EncodeStateV2, EncodeDiffV1 and EncodeDiffV2, and
// Close. What is safe inside a scope is the handle constructors - Map,
// Array, Text, XMLFragment - which touch nothing, ClientID, which is
// read once at construction, and reads through the scope's own view.
//
// The write methods report nothing when called; every failure is
// reported by Commit. An op the binding refuses when it is recorded -
// a shared type in a format position, a negative index, a child that
// is not an XML value, a handle from another Doc - stops the scope
// recording, and Commit returns that error without calling the module.
// An op the module refuses - a stale node, an out-of-range index, an
// op on a node of the wrong kind - refuses the whole batch, and Commit
// returns a *WriteError naming it. Either way the document is
// unchanged.
//
// A trap during Commit - a yrs panic inside the batch - returns a
// *TrapError and the Doc is dead, as after any trap. How much of the
// batch yrs applied before the panic cannot be known, and does not
// matter: the partial state exists only in an instance nothing will
// ever encode an update from again, so no peer sees it, and from the
// outside the failed batch is a no-op like any other refusal. What the
// caller has lost is the Doc: it re-syncs into a new one and derives
// the edit again from what it then reads.
type WriteTxn struct {
	doc  *Doc
	view *ReadTxn

	// ops holds the recorded ops in the batch encoding, without the
	// leading count; n is the count.
	ops lib0.Encoder
	n   int

	// err is the first recording error. Once set, nothing further is
	// recorded and Commit returns it.
	err error

	done bool
}

// NewWriteTxn opens a write scope on the document, taking its mutex.
// Commit or Discard releases it; until then every other call on the
// Doc blocks. Doc.Write is the form that cannot forget to.
func (d *Doc) NewWriteTxn() *WriteTxn {
	d.txMu.Lock()

	if d.inst == nil {
		d.txMu.Unlock()
		panic("goyjs: use of a closed Doc")
	}

	view := &ReadTxn{
		doc:    d,
		roots:  make(map[rootRef]Value),
		nodes:  make(map[ref]Value),
		open:   true,
		scoped: true,
	}
	d.reading.Store(view)

	return &WriteTxn{doc: d, view: view}
}

// Write opens a write scope, runs fn in it, and commits the scope if
// fn returns nil or discards it if fn returns an error, which Write
// then returns. It is the way to read and write under one hold on the
// document, which is what makes a create-if-absent safe against a
// concurrent writer on the same Doc:
//
//	err := doc.Write(func(w *goyjs.WriteTxn) error {
//		t := w.ReadTxn()
//		if _, exists := fields.Get(t, key); !exists {
//			fields.Set(w, key, goyjs.XMLTextValue(nil, seed))
//		}
//		return nil
//	})
//
// The read and the conditional create are one scope, so another
// goroutine's create cannot slip between them. A concurrent create by
// a peer still can - yjs resolves two sets of one map key to one
// winner, and the loser's value, with anything typed into it, is
// deleted - and nothing on the wire prevents it. What the scope gives
// the caller afterwards is ErrStaleNode on the next write to the loser
// and ok == false on the next read of it, instead of silent acceptance.
func (d *Doc) Write(fn func(w *WriteTxn) error) error {
	w := d.NewWriteTxn()
	defer w.Discard()

	if err := fn(w); err != nil {
		return err
	}

	return w.Commit()
}

// ReadTxn returns the scope's read view: a ReadTxn that shares the
// scope's hold on the document and caches like any other. It sees the
// document as it was when the scope opened, not the scope's own
// writes. Its Commit is a no-op; the scope's Commit or Discard
// releases both.
func (w *WriteTxn) ReadTxn() *ReadTxn {
	return w.view
}

// Commit applies the recorded ops as one yrs transaction and releases
// the document. It returns the first recording error if there was
// one, without calling the module; a *WriteError if the module refused
// the batch; a *TrapError if the module trapped. In every failing case
// the document is unchanged from the caller's point of view. A scope
// with no ops commits nothing and succeeds. Commit after Commit or
// Discard does nothing.
func (w *WriteTxn) Commit() error {
	if w.done {
		return nil
	}

	defer w.release()

	if w.err != nil {
		return w.err
	}

	if w.n == 0 {
		return nil
	}

	// The read view closes before the first call into the module. A
	// no-transaction read on another goroutine - Array.Len, a Value
	// read with a nil ReadTxn - reaches the instance through the view
	// while it is open, under the view's own lock and nothing else;
	// once it is closed such a read falls back to txMu, which the scope
	// holds until release, so nothing enters the instance beside the
	// batch. The view is documented as the pre-write document, and
	// nothing reads through it after this point.
	w.view.detach()

	var batch lib0.Encoder

	batch.WriteVarUint(uint64(w.n))
	batch.WriteBytes(w.ops.Bytes())

	in := w.doc.live()

	ptr, n, err := in.put(batch.Bytes())
	if err != nil {
		return err
	}

	defer in.free(ptr, n)

	code, err := in.call32("write_batch", in.writeBatch,
		uint64(in.handle), uint64(ptr), uint64(n), 0, 0)
	if err != nil {
		return err
	}

	if int32(code) != codeOK {
		return in.writeFailure()
	}

	return nil
}

// Discard releases the document without applying anything. Nothing
// was applied, so there is nothing to undo. Discard after Commit or
// Discard does nothing.
func (w *WriteTxn) Discard() {
	if w.done {
		return
	}

	w.release()
}

// release ends the scope: the view, if Commit has not already closed
// it, and then the mutex.
func (w *WriteTxn) release() {
	w.done = true
	w.view.detach()
	w.doc.txMu.Unlock()
}

// fail records the first error of the scope. Every later record is
// dropped; Commit returns the error.
func (w *WriteTxn) fail(code int, err error) {
	if w.err != nil {
		return
	}

	w.err = &WriteError{Index: w.n, Code: code, Message: err.Error()}
}

// writeTarget is what an op is applied to: a root by kind and name, or
// a nested type by the ref of the item holding it. Node, Map and Array
// each carry one.
type writeTarget struct {
	doc  *Doc
	root rootRef
	ref  ref
}

// record appends one op to the scope: the kind, the target, then the
// payload the caller writes. It refuses a target from another Doc and
// does nothing once the scope has failed or ended.
func (w *WriteTxn) record(target writeTarget, kind byte, payload func(e *lib0.Encoder)) {
	if w.done {
		panic("goyjs: write through a committed WriteTxn")
	}

	if w.err != nil {
		return
	}

	if target.doc != w.doc {
		w.fail(codeInvalidArgument, errors.New("the handle belongs to another Doc"))

		return
	}

	w.ops.WriteBytes([]byte{kind})
	encodeTargetTo(&w.ops, target)
	payload(&w.ops)
	w.n++
}

// encodeTargetTo writes a target in the batch encoding: a root by kind
// and name, or a nested type by ref. position_at takes the same
// encoding, which is why it is not inline in record.
func encodeTargetTo(e *lib0.Encoder, target writeTarget) {
	if target.ref.nested {
		e.WriteBytes([]byte{targetRef})
		e.WriteVarUint(target.ref.client)
		e.WriteVarUint(uint64(target.ref.clock))

		return
	}

	e.WriteBytes([]byte{targetRoot, byte(target.root.kind)})
	e.WriteVarString(target.root.name)
}

// checked runs a recording-time check and records its failure. It
// reports whether the op may be recorded.
func (w *WriteTxn) checked(code int, err error) bool {
	if err == nil {
		return true
	}

	w.fail(code, err)

	return false
}

func checkIndex(what string, index int) error {
	if index < 0 {
		return fmt.Errorf("%s index %d is negative", what, index)
	}

	return nil
}

func checkCount(what string, n int) error {
	if n < 0 {
		return fmt.Errorf("%s count %d is negative", what, n)
	}

	return nil
}

// --- Map and Array ---

func (m *Map) target() writeTarget {
	return writeTarget{doc: m.doc, root: m.root, ref: m.ref}
}

func (a *Array) target() writeTarget {
	return writeTarget{doc: a.doc, root: a.root, ref: a.ref}
}

// Set sets key to value, replacing any previous value at that key. A
// shared-type value - a MapValue, an XMLTextValue - is created and
// filled inside the scope's transaction, which is how a rich value is
// created under a map key. A root map is created if the document has
// not seen it.
//
// Two peers setting the same key concurrently resolve to one winner,
// and the loser's value is deleted with everything in it. See
// Doc.Write for the pattern that keeps a create-if-absent safe on this
// side.
func (m *Map) Set(w *WriteTxn, key string, value Input) {
	if !w.checked(codeInvalidArgument, checkInput(value, "Map.Set")) {
		return
	}

	w.record(m.target(), wopMapSet, func(e *lib0.Encoder) {
		e.WriteVarString(key)
		encodeInputTo(e, value)
	})
}

// Delete removes key. A missing key, or a root the document has never
// seen, is a successful no-op: the caller wanted the key gone and it
// is.
func (m *Map) Delete(w *WriteTxn, key string) {
	w.record(m.target(), wopMapDelete, func(e *lib0.Encoder) {
		e.WriteVarString(key)
	})
}

// Insert inserts value at index, which may equal the array's length
// counting the scope's earlier ops on it. A larger index is
// ErrOutOfRange from Commit.
func (a *Array) Insert(w *WriteTxn, index int, value Input) {
	if !w.checked(codeOutOfRange, checkIndex("Array.Insert", index)) ||
		!w.checked(codeInvalidArgument, checkInput(value, "Array.Insert")) {
		return
	}

	w.record(a.target(), wopArrayInsert, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		encodeInputTo(e, value)
	})
}

// Push appends value. A root array is created if the document has not
// seen it.
func (a *Array) Push(w *WriteTxn, value Input) {
	if !w.checked(codeInvalidArgument, checkInput(value, "Array.Push")) {
		return
	}

	w.record(a.target(), wopArrayPush, func(e *lib0.Encoder) {
		encodeInputTo(e, value)
	})
}

// Delete removes count elements starting at index. A range past the
// end is ErrOutOfRange from Commit.
func (a *Array) Delete(w *WriteTxn, index, count int) {
	if !w.checked(codeOutOfRange, checkIndex("Array.Delete", index)) ||
		!w.checked(codeOutOfRange, checkCount("Array.Delete", count)) {
		return
	}

	w.record(a.target(), wopArrayDelete, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		e.WriteVarUint(uint64(count))
	})
}

// --- Node: text ops ---

func (n *Node) target() writeTarget {
	return writeTarget{doc: n.doc, root: n.root, ref: n.ref}
}

// Insert inserts text at index in a YText or YXmlText, inheriting the
// formatting in force at that index, as yjs's insert(index, text)
// without attributes does. index is in UTF-16 code units and may equal
// the text's length; larger, or inside a surrogate pair, is
// ErrOutOfRange from Commit. An empty text inserts nothing, as in yjs.
func (n *Node) Insert(w *WriteTxn, index int, text string) {
	if !w.checked(codeOutOfRange, checkIndex("Insert", index)) {
		return
	}

	if text == "" {
		return
	}

	w.record(n.target(), wopTextInsert, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		e.WriteVarString(text)
		e.WriteBytes([]byte{0})
	})
}

// InsertWithAttributes inserts text at index with exactly the given
// format attributes, as yjs's insert(index, text, attributes) does: an
// attribute in force at the index that attrs does not name is negated
// over the run, so a nil or empty attrs inserts unformatted text. index
// is in UTF-16 code units. An empty text inserts nothing.
func (n *Node) InsertWithAttributes(w *WriteTxn, index int, text string, attrs Attrs) {
	if !w.checked(codeOutOfRange, checkIndex("InsertWithAttributes", index)) ||
		!w.checked(codeInvalidArgument, checkFormatAttrs(attrs, "InsertWithAttributes")) {
		return
	}

	if text == "" {
		return
	}

	w.record(n.target(), wopTextInsert, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		e.WriteVarString(text)
		e.WriteBytes([]byte{1})
		encodeAttrsTo(e, attrs)
	})
}

// InsertEmbed inserts an embedded value at index with the given format
// attributes, as yjs's insertEmbed does. A JSON embed is stored as one
// value; a shared-type embed - an XMLTextValue for a block - is
// created and filled inside the scope's transaction, and its Node is
// read from the next export. The embed occupies one UTF-16 unit.
func (n *Node) InsertEmbed(w *WriteTxn, index int, embed Input, attrs Attrs) {
	if !w.checked(codeOutOfRange, checkIndex("InsertEmbed", index)) ||
		!w.checked(codeInvalidArgument, checkInput(embed, "InsertEmbed")) ||
		!w.checked(codeInvalidArgument, checkFormatAttrs(attrs, "InsertEmbed")) {
		return
	}

	w.record(n.target(), wopTextInsertEmbed, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		encodeInputTo(e, embed)
		encodeAttrsTo(e, attrs)
	})
}

// Delete removes length UTF-16 units starting at index. A range past
// the end, or one that starts or ends inside a surrogate pair, is
// ErrOutOfRange from Commit.
func (n *Node) Delete(w *WriteTxn, index, length int) {
	if !w.checked(codeOutOfRange, checkIndex("Delete", index)) ||
		!w.checked(codeOutOfRange, checkCount("Delete", length)) {
		return
	}

	w.record(n.target(), wopTextDelete, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		e.WriteVarUint(uint64(length))
	})
}

// Format applies format attributes over length UTF-16 units starting
// at index, as yjs's format does. A Null value removes that attribute
// over the range. A zero length changes nothing. A range past the end,
// or one that starts or ends inside a surrogate pair, is ErrOutOfRange
// from Commit.
func (n *Node) Format(w *WriteTxn, index, length int, attrs Attrs) {
	if !w.checked(codeOutOfRange, checkIndex("Format", index)) ||
		!w.checked(codeOutOfRange, checkCount("Format", length)) ||
		!w.checked(codeInvalidArgument, checkFormatAttrs(attrs, "Format")) {
		return
	}

	w.record(n.target(), wopTextFormat, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		e.WriteVarUint(uint64(length))
		encodeAttrsTo(e, attrs)
	})
}

// ApplyDelta applies a delta to a YText or YXmlText as yjs's
// applyDelta does with its default options: the cursor starts at 0,
// every Insert and Embed is explicit about its attributes, a Retain
// with attributes formats what it passes over, a Delete deletes at the
// cursor. It is one op in the scope and so, like the whole scope, one
// yrs transaction. A retain or delete that runs past the end of the
// text, or lands inside a surrogate pair, is ErrOutOfRange from
// Commit. Nothing is stripped from a trailing newline.
func (n *Node) ApplyDelta(w *WriteTxn, delta Delta) {
	if !w.checked(codeInvalidArgument, checkDelta(delta, "ApplyDelta")) {
		return
	}

	w.record(n.target(), wopTextApplyDelta, func(e *lib0.Encoder) {
		encodeDeltaTo(e, delta)
	})
}

// --- Node: attributes ---

// SetAttribute sets a node attribute on a YText, YXmlText or
// YXmlElement, as yjs's setAttribute does. The value may be any Input,
// shared types included; a Null is stored as null, not removed.
func (n *Node) SetAttribute(w *WriteTxn, key string, value Input) {
	if !w.checked(codeInvalidArgument, checkInput(value, "SetAttribute")) {
		return
	}

	w.record(n.target(), wopAttrSet, func(e *lib0.Encoder) {
		e.WriteVarString(key)
		encodeInputTo(e, value)
	})
}

// RemoveAttribute removes a node attribute, as yjs's removeAttribute
// does. Removing an attribute the node does not have is a no-op.
func (n *Node) RemoveAttribute(w *WriteTxn, key string) {
	w.record(n.target(), wopAttrRemove, func(e *lib0.Encoder) {
		e.WriteVarString(key)
	})
}

// --- Node: children ---

// InsertChild inserts a child at index in a YXmlElement or
// YXmlFragment. The child must be an XMLTextValue, XMLElementValue or
// XMLFragmentValue, and is created and filled inside the scope's
// transaction. index may equal the number of children counting the
// scope's earlier ops; larger is ErrOutOfRange from Commit.
func (n *Node) InsertChild(w *WriteTxn, index int, child Input) {
	if !w.checked(codeOutOfRange, checkIndex("InsertChild", index)) ||
		!w.checked(codeInvalidArgument, checkChildren([]Input{child}, "InsertChild")) {
		return
	}

	w.record(n.target(), wopXMLInsert, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		encodeInputTo(e, child)
	})
}

// PushChild appends a child to a YXmlElement or YXmlFragment. See
// InsertChild.
func (n *Node) PushChild(w *WriteTxn, child Input) {
	if !w.checked(codeInvalidArgument, checkChildren([]Input{child}, "PushChild")) {
		return
	}

	w.record(n.target(), wopXMLPush, func(e *lib0.Encoder) {
		encodeInputTo(e, child)
	})
}

// DeleteChildren removes count children starting at index from a
// YXmlElement or YXmlFragment. A range past the end is ErrOutOfRange
// from Commit.
func (n *Node) DeleteChildren(w *WriteTxn, index, count int) {
	if !w.checked(codeOutOfRange, checkIndex("DeleteChildren", index)) ||
		!w.checked(codeOutOfRange, checkCount("DeleteChildren", count)) {
		return
	}

	w.record(n.target(), wopXMLDelete, func(e *lib0.Encoder) {
		e.WriteVarUint(uint64(index))
		e.WriteVarUint(uint64(count))
	})
}

// --- Single-op forms ---
//
// Each opens a scope, records one op and commits it, so each is one
// yrs transaction and a sequence of them is a sequence of
// transactions. They are enough to seed a document or drive a test;
// an edit that has to land whole goes through Doc.Write.

// MapSetString sets a key in the named root YMap to a string value.
func (d *Doc) MapSetString(name, key, value string) error {
	return d.MapSet(name, key, String(value))
}

// MapSet sets root[key] to value, replacing any prior value at that
// key, in a transaction of its own. See Map.Set.
func (d *Doc) MapSet(root, key string, value Input) error {
	return d.Write(func(w *WriteTxn) error {
		d.Map(root).Set(w, key, value)

		return nil
	})
}

// MapDelete removes a key from the named root YMap in a transaction of
// its own. A missing key, or a root the document has never seen, is a
// no-op, so callers need not special-case the "remove on disconnect
// after the entry has already been cleared elsewhere" race.
func (d *Doc) MapDelete(name, key string) error {
	return d.Write(func(w *WriteTxn) error {
		d.Map(name).Delete(w, key)

		return nil
	})
}

// ArrayPushString appends a string value to the named root YArray.
func (d *Doc) ArrayPushString(name, value string) error {
	return d.ArrayPush(name, String(value))
}

// ArrayPush appends value to the named root YArray in a transaction of
// its own. See Array.Push.
func (d *Doc) ArrayPush(root string, value Input) error {
	return d.Write(func(w *WriteTxn) error {
		d.Array(root).Push(w, value)

		return nil
	})
}
