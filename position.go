package goyjs

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/tetratelabs/wazero/api"
	"github.com/ttab/goyjs/internal/lib0"
)

// Positions.
//
// A Position names a place in a shared sequence by the identity of
// what is there rather than by counting, so that it stays the same
// place while peers edit around it. Yjs calls it a relative position,
// yrs a sticky index. It is what an editor publishes into awareness
// for a caret, and what an agent holds while it decides what to do
// with a span it has read: an offset is true only for the document it
// was computed from, a Position is true for the document as it will
// be when it is resolved.
//
// The two encodings yjs defines for a position - the binary form of
// encodeRelativePosition and the JSON form of relativePositionToJSON,
// which is the one an awareness state carries - are implemented here
// in Go, as the awareness protocol is. Creating a position from an
// index and resolving one back to an offset go through the module:
// docs/abi.md §"Position encodings" is the contract, and this file is
// the Go side of it.

// Assoc says which side of a gap a Position sticks to. The two differ
// only when content is inserted exactly at the position, which is
// where the start and the end of an annotated span live.
type Assoc int8

const (
	// AssocAfter sticks the position to the unit after the gap, so
	// content inserted exactly at the position lands before it and
	// moves it right. It is yjs's default, assoc >= 0.
	AssocAfter Assoc = 0
	// AssocBefore sticks the position to the unit before the gap, so
	// content inserted exactly at the position lands after it and
	// leaves it where it is. It is yjs's assoc < 0.
	AssocBefore Assoc = -1
)

// String returns "after" or "before".
func (a Assoc) String() string {
	if a < 0 {
		return "before"
	}

	return "after"
}

// maxClientID is the largest client ID yjs can represent, 2^53-1. A
// position naming a larger one came from no yjs peer and would resolve
// against a client yrs masks to a different number.
const maxClientID = 1<<53 - 1

// Binary anchor tags, as yjs's writeRelativePosition numbers them.
const (
	posTagItem   = 0
	posTagRoot   = 1
	posTagNested = 2
)

// position_resolve scopes, as docs/abi.md §"Position encodings"
// numbers them.
const (
	scopeItem   = 0
	scopeRoot   = 1
	scopeNested = 2
)

// position_at anchor tags, as the same section numbers them.
const (
	anchorItem byte = 0
	anchorType byte = 1
)

// posID is a Yjs ID: the client that created a unit and the clock it
// was created at.
type posID struct {
	client uint64
	clock  uint32
}

// Position is a place in a shared sequence - a text, an array, the
// children of an XML node - that stays the same place while peers edit
// around it. Yjs calls it a relative position, yrs a sticky index.
//
// A Position is opaque. It is created from a Node or an Array at an
// index with Node.Position, Array.Position or Node.Range, decoded from
// the binary or JSON form yjs produces with DecodePosition or
// UnmarshalJSON, and resolved against a Doc back to a handle and an
// offset with Doc.Resolve. It carries no reference to the Doc it was
// created from: a position made on one Doc resolves on any Doc holding
// the same document, which is what makes it exchangeable.
//
// A Position is a place, not a lock and not a guarantee about content.
// It follows the unit it was anchored to; what lies between two
// positions may have been rewritten entirely while both still resolve,
// and a caller annotating a span it decided on earlier is annotating
// the place, not the words.
//
// The zero Position names nothing. Encode, MarshalJSON and Doc.Resolve
// return an error for it, and IsZero reports it.
type Position struct {
	// Exactly one of item, typeID or tname anchors the position;
	// when item is set, typeID or tname may also be set as the hint
	// yjs records beside an item anchor and the JSON form carries.
	item    posID
	typeID  posID
	tname   string
	hasItem bool
	hasType bool
	hasName bool

	// assoc is yjs's integer. Its sign is the association; its value
	// is kept so a decoded position re-encodes to the same bytes.
	assoc int64
}

// Assoc reports which side of the gap the position sticks to.
func (p Position) Assoc() Assoc {
	if p.assoc < 0 {
		return AssocBefore
	}

	return AssocAfter
}

// IsZero reports whether p is the zero Position, which names nothing.
func (p Position) IsZero() bool {
	return !p.hasItem && !p.hasType && !p.hasName
}

// Equal reports whether p and q are the same position, as yjs's
// compareRelativePositions decides it: the same anchor, the same type
// hint and the same association value. The hint is part of it, so a
// position that has been through the binary form - which drops the
// hint, as yjs's does - is not Equal to the original. Two positions
// that are not Equal may still resolve to the same place.
func (p Position) Equal(q Position) bool {
	return p.hasItem == q.hasItem && p.item == q.item &&
		p.hasType == q.hasType && p.typeID == q.typeID &&
		p.hasName == q.hasName && p.tname == q.tname &&
		p.assoc == q.assoc
}

// errNoAnchor is the refusal every encoder gives the zero Position.
var errNoAnchor = errors.New("goyjs: encode of a Position that names nothing")

// Encode returns the position in the binary form of yjs's
// encodeRelativePosition, byte for byte: what a yjs peer decodes with
// decodeRelativePosition, and what an update or a custom message
// carries. An item anchor is written without its type hint, as yjs
// writes it, so DecodePosition of the result is p with the hint
// dropped.
//
// The zero Position has no encoding and is an error, as it is for
// MarshalJSON; yjs throws for the same case.
func (p Position) Encode() ([]byte, error) {
	if p.IsZero() {
		return nil, errNoAnchor
	}

	var e lib0.Encoder

	switch {
	case p.hasItem:
		e.WriteVarUint(posTagItem)
		e.WriteVarUint(p.item.client)
		e.WriteVarUint(uint64(p.item.clock))
	case p.hasName:
		e.WriteVarUint(posTagRoot)
		e.WriteVarString(p.tname)
	default:
		e.WriteVarUint(posTagNested)
		e.WriteVarUint(p.typeID.client)
		e.WriteVarUint(uint64(p.typeID.clock))
	}

	e.WriteVarInt(p.assoc)

	return e.Bytes(), nil
}

// DecodePosition reads a position from the binary form of yjs's
// encodeRelativePosition. It accepts exactly what yjs 13.6.21 reads:
// an item, root or nested-type anchor followed by a signed varint
// association, which is 0 when the bytes end after the anchor, as
// yjs's reader has it. An unknown anchor tag, a truncated buffer,
// trailing bytes, a clock beyond 32 bits or a client ID beyond 53 bits
// is an error: yjs would decode some of those into a position that
// throws on resolution, and refusing here is the same outcome sooner.
func DecodePosition(b []byte) (Position, error) {
	p, err := decodePosition(b)
	if err != nil {
		return Position{}, fmt.Errorf("goyjs: decode position: %w", err)
	}

	return p, nil
}

func decodePosition(b []byte) (Position, error) {
	d := lib0.NewDecoder(b)

	tag, err := d.ReadVarUint()
	if err != nil {
		return Position{}, err
	}

	var p Position

	switch tag {
	case posTagItem:
		p.item, err = readPosID(d)
		p.hasItem = true
	case posTagRoot:
		p.tname, err = d.ReadVarString()
		p.hasName = true
	case posTagNested:
		p.typeID, err = readPosID(d)
		p.hasType = true
	default:
		return Position{}, fmt.Errorf("unknown anchor tag %d", tag)
	}

	if err != nil {
		return Position{}, err
	}

	if !d.EOF() {
		p.assoc, err = d.ReadVarInt()
		if err != nil {
			return Position{}, err
		}
	}

	if !d.EOF() {
		return Position{}, fmt.Errorf("%d trailing bytes", len(d.Remaining()))
	}

	return p, nil
}

func readPosID(d *lib0.Decoder) (posID, error) {
	client, err := d.ReadVarUint()
	if err != nil {
		return posID{}, err
	}

	clock, err := d.ReadVarUint()
	if err != nil {
		return posID{}, err
	}

	return checkedPosID(client, clock)
}

// checkedPosID holds an ID to the ranges yjs and this binding count
// in: a 53-bit client and a 32-bit clock.
func checkedPosID(client, clock uint64) (posID, error) {
	if client > maxClientID {
		return posID{}, fmt.Errorf("client id %d exceeds the 53-bit range yjs allows", client)
	}

	if clock > math.MaxUint32 {
		return posID{}, fmt.Errorf("clock %d exceeds u32", clock)
	}

	return posID{client: client, clock: uint32(clock)}, nil
}

// The JSON form. positionJSON writes what relativePositionToJSON
// emits, in its key order, with the absent anchors omitted as yjs
// omits them; positionJSONIn reads that and the JSON.stringify of a
// RelativePosition instance, where the absent anchors are null.
type positionJSON struct {
	Type  *idJSON `json:"type,omitempty"`
	Tname string  `json:"tname,omitempty"`
	Item  *idJSON `json:"item,omitempty"`
	Assoc int64   `json:"assoc"`
}

type idJSON struct {
	Client uint64 `json:"client"`
	Clock  uint32 `json:"clock"`
}

type positionJSONIn struct {
	Type  *idJSONIn `json:"type"`
	Tname *string   `json:"tname"`
	Item  *idJSONIn `json:"item"`
	Assoc *int64    `json:"assoc"`
}

type idJSONIn struct {
	Client *uint64 `json:"client"`
	Clock  *uint64 `json:"clock"`
}

// MarshalJSON returns the position in the JSON form of yjs's
// relativePositionToJSON, byte for byte as JSON.stringify emits it:
// the keys type, tname, item and assoc in that order, each anchor
// present only when set, an empty root name omitted as yjs omits it,
// and assoc always present. It is the form an awareness state carries,
// and the one a yjs peer reads with createRelativePositionFromJSON. An
// item anchor keeps its type hint here, unlike in the binary form.
//
// The zero Position has no JSON form and is an error. So is a position
// anchored to a root whose name is the empty string and to nothing
// else: yjs omits an empty tname, so the form would carry no anchor
// and no reader - this package's or yjs's - would read a position back
// out of it. The binary form carries the empty name and is the one to
// use for such a root; as an item anchor's hint the empty name is
// dropped, as yjs drops it.
func (p Position) MarshalJSON() ([]byte, error) {
	if p.IsZero() {
		return nil, errNoAnchor
	}

	if !p.hasItem && !p.hasType && p.tname == "" {
		return nil, errors.New("goyjs: encode position: a root with an empty name has no JSON form, yjs omits an empty tname")
	}

	out := positionJSON{Assoc: p.assoc}

	if p.hasType {
		out.Type = &idJSON{Client: p.typeID.client, Clock: p.typeID.clock}
	}

	if p.hasName {
		out.Tname = p.tname
	}

	if p.hasItem {
		out.Item = &idJSON{Client: p.item.client, Clock: p.item.clock}
	}

	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("goyjs: encode position: %w", err)
	}

	return b, nil
}

// UnmarshalJSON reads a position from yjs's JSON form: what
// relativePositionToJSON emits, and what JSON.stringify emits for a
// RelativePosition instance, where an absent anchor is null rather
// than missing - the spelling an editor's awareness state carries.
// Keys other than type, tname, item and assoc are ignored, as yjs's
// reader ignores them, so the envelope an application wraps a position
// in can grow without breaking it. A missing or null assoc is 0.
//
// A position with no anchor, a non-integer assoc, a negative or
// fractional ID field, a clock beyond 32 bits or a client ID beyond 53
// bits is an error.
func (p *Position) UnmarshalJSON(b []byte) error {
	q, err := unmarshalPosition(b)
	if err != nil {
		return fmt.Errorf("goyjs: decode position json: %w", err)
	}

	*p = q

	return nil
}

func unmarshalPosition(b []byte) (Position, error) {
	var in positionJSONIn

	if err := json.Unmarshal(b, &in); err != nil {
		return Position{}, fmt.Errorf("parse: %w", err)
	}

	var (
		p   Position
		err error
	)

	if in.Item != nil {
		p.item, err = posIDFromJSON("item", in.Item)
		if err != nil {
			return Position{}, err
		}

		p.hasItem = true
	}

	if in.Type != nil {
		p.typeID, err = posIDFromJSON("type", in.Type)
		if err != nil {
			return Position{}, err
		}

		p.hasType = true
	}

	if in.Tname != nil {
		p.tname = *in.Tname
		p.hasName = true
	}

	if in.Assoc != nil {
		p.assoc = *in.Assoc
	}

	if p.IsZero() {
		return Position{}, errors.New("position has no anchor: none of item, type or tname is set")
	}

	return p, nil
}

func posIDFromJSON(field string, id *idJSONIn) (posID, error) {
	if id.Client == nil || id.Clock == nil {
		return posID{}, fmt.Errorf("%s needs both client and clock", field)
	}

	return checkedPosID(*id.Client, *id.Clock)
}

// ErrPositionUnseen is the error a PositionError matches with errors.Is
// when a position names content this document has not received: the
// peer that made the position is ahead of this document. That is not
// staleness, and the response is not to re-read but to sync and
// resolve again.
var ErrPositionUnseen = errors.New("goyjs: position names content the document has not received")

// PositionError is a refused position: the module could not create or
// resolve one. errors.Is tells the outcomes a caller acts on apart -
// ErrPositionUnseen (sync and retry), ErrStaleNode (the type the
// position points into is gone; re-read the parent) and ErrOutOfRange
// (an index past the end or inside a surrogate pair; a bug in the
// arithmetic that produced it). Anything else is a caller error, such
// as a position into a map, a zero-length range or the zero Position.
// Code is the module's status code and is for logging, as
// WriteError.Code is.
type PositionError struct {
	// Code is the module's status code for the refusal. See
	// docs/abi.md §"Errors".
	Code int
	// Message says what was refused and why.
	Message string
}

func (e *PositionError) Error() string {
	return fmt.Sprintf("goyjs: position refused (%s: %s)", codeName(e.Code), e.Message)
}

// Is matches ErrPositionUnseen, ErrStaleNode and ErrOutOfRange to the
// codes that mean them.
func (e *PositionError) Is(target error) bool {
	switch target {
	case ErrPositionUnseen:
		return e.Code == codeUnseen
	case ErrStaleNode:
		return e.Code == codeStaleRef
	case ErrOutOfRange:
		return e.Code == codeOutOfRange
	}

	return false
}

// positionFailure turns the module's refusal into a PositionError and
// leaves every other error - a trap, a buffer the binding could not
// read - as it is.
func positionFailure(err error) error {
	var mErr *moduleError
	if errors.As(err, &mErr) {
		return &PositionError{Code: mErr.code, Message: mErr.message}
	}

	return err
}

// Position returns a Position at index in the node, sticking to the
// side assoc names. index counts UTF-16 code units in a text and
// children in an element or fragment, and may equal the length: with
// AssocAfter that is a position that stays at the end whatever is
// appended, with AssocBefore one that stays after the current last
// unit. It is what yjs's createRelativePositionFromTypeIndex(type,
// index, assoc) returns for the same node, and it carries the node's
// identity as the type hint yjs records.
//
// t may be nil, in which case the read goes through the Doc's open
// ReadTxn if there is one, else under a hold of its own. Under a write
// scope's ReadTxn the position is computed against the document as
// the scope opened, not counting the scope's own ops.
//
// An index past the end, or inside a surrogate pair, is ErrOutOfRange;
// a nested node that is gone is ErrStaleNode.
func (n *Node) Position(t *ReadTxn, index int, assoc Assoc) (Position, error) {
	return n.doc.positionAt(t, n.target(), index, assoc)
}

// Position returns a Position at index in the array, counting
// elements. See Node.Position.
func (a *Array) Position(t *ReadTxn, index int, assoc Assoc) (Position, error) {
	return a.doc.positionAt(t, a.target(), index, assoc)
}

// Range is an anchor and a focus: a selection, or the span an agent
// decided to annotate and wants to hold while the document moves. The
// JSON keys are the field names slate-yjs uses for the same pair; the
// envelope around them is the application's.
type Range struct {
	Anchor Position `json:"anchor"`
	Focus  Position `json:"focus"`
}

// Range returns a Range over the length units from index in the node,
// pinned so that typing at either edge does not extend it: the anchor
// sticks AssocAfter to the first unit inside the span, the focus
// sticks AssocBefore to the last unit inside it, so text a peer types
// exactly at the start or exactly at the end lands outside the span
// while text typed inside it extends it. That is the pinning a comment
// on "these words" wants; a selection a user is extending is a
// different thing, and slate-yjs anchors both ends of one AssocAfter.
//
// length must be at least 1: a zero-length range is a Position. Both
// ends are computed under one hold on the document. The errors are
// Node.Position's.
func (n *Node) Range(t *ReadTxn, index, length int) (Range, error) {
	if length < 1 {
		return Range{}, &PositionError{
			Code:    codeInvalidArgument,
			Message: fmt.Sprintf("range length %d is not at least 1; a zero-length range is a Position", length),
		}
	}

	if err := checkPositionIndex(index); err != nil {
		return Range{}, err
	}

	if uint64(index)+uint64(length) > math.MaxUint32 {
		return Range{}, &PositionError{
			Code:    codeOutOfRange,
			Message: fmt.Sprintf("range end %d+%d exceeds u32", index, length),
		}
	}

	var r Range

	err := n.doc.underRead(t, func(in *instance) error {
		var err error

		r.Anchor, err = in.positionAt(n.target(), index, AssocAfter)
		if err != nil {
			return err
		}

		r.Focus, err = in.positionAt(n.target(), index+length, AssocBefore)

		return err
	})
	if err != nil {
		return Range{}, err
	}

	return r, nil
}

// positionAt is the binding side of Node.Position and Array.Position.
func (d *Doc) positionAt(t *ReadTxn, target writeTarget, index int, assoc Assoc) (Position, error) {
	if err := checkPositionIndex(index); err != nil {
		return Position{}, err
	}

	var p Position

	err := d.underRead(t, func(in *instance) error {
		var err error

		p, err = in.positionAt(target, index, assoc)

		return err
	})
	if err != nil {
		return Position{}, err
	}

	return p, nil
}

// checkPositionIndex refuses what the module cannot be asked: a
// negative index, or one beyond u32.
func checkPositionIndex(index int) error {
	if index < 0 {
		return &PositionError{
			Code:    codeOutOfRange,
			Message: fmt.Sprintf("position index %d is negative", index),
		}
	}

	if uint64(index) > math.MaxUint32 {
		return &PositionError{
			Code:    codeOutOfRange,
			Message: fmt.Sprintf("position index %d exceeds u32", index),
		}
	}

	return nil
}

// positionAt makes one position_at call. The caller holds the
// instance.
func (in *instance) positionAt(target writeTarget, index int, assoc Assoc) (Position, error) {
	var e lib0.Encoder

	encodeTargetTo(&e, target)

	ptr, n, err := in.put(e.Bytes())
	if err != nil {
		return Position{}, err
	}

	defer in.free(ptr, n)

	buf, err := in.buffer("position_at", in.posAt,
		uint64(in.handle), uint64(ptr), uint64(n), uint64(index), api.EncodeI32(int32(assoc)))
	if err != nil {
		return Position{}, positionFailure(err)
	}

	p, err := decodeAnchor(buf)
	if err != nil {
		return Position{}, fmt.Errorf("goyjs: decode position_at result: %w", err)
	}

	p.assoc = int64(assoc)

	// The type hint yjs records beside an item anchor, and the anchor
	// itself when there is no unit to anchor to: the target's ref for
	// a nested type, its name for a root.
	if target.ref.nested {
		p.typeID = posID{client: target.ref.client, clock: target.ref.clock}
		p.hasType = true
	} else {
		p.tname = target.root.name
		p.hasName = true
	}

	return p, nil
}

// decodeAnchor reads a position_at result: an item anchor with its
// ID, or the type anchor, which carries nothing because the caller
// named the type.
func decodeAnchor(buf []byte) (Position, error) {
	d := lib0.NewDecoder(buf)

	tag, err := d.ReadN(1)
	if err != nil {
		return Position{}, err
	}

	var p Position

	switch tag[0] {
	case anchorItem:
		p.item, err = readPosID(d)
		if err != nil {
			return Position{}, err
		}

		p.hasItem = true
	case anchorType:
	default:
		return Position{}, fmt.Errorf("unknown anchor tag %d", tag[0])
	}

	if !d.EOF() {
		return Position{}, fmt.Errorf("%d trailing bytes", len(d.Remaining()))
	}

	return p, nil
}

// Resolved is a Position mapped onto the document as it is now: the
// shared type it points into and the offset in it. It is true for the
// transaction it was read under and no longer.
type Resolved struct {
	// Kind is the kind of the shared type the position points into:
	// KindText, KindXMLText, KindXMLElem, KindXMLFrag or KindArray.
	// KindUndefined for a root the document has never seen, or has
	// learned only from peers' updates without anything written
	// through it, so that its kind is not yet known.
	Kind Kind
	// Node addresses the type when Kind is a rich kind and the type is
	// a nested node or a root YText or YXmlFragment; nil otherwise. It
	// is the innermost type the position lies in - a block embedded in
	// a field, not the field - so Node.Same matches it against that
	// block and Value.Holds places it in the field. A
	// root YXmlText or YXmlElement, which yjs allows and yrs cannot
	// name, resolves with its Kind and Root and no handle, as it is not
	// addressable by name anywhere else in this package.
	Node *Node
	// Array addresses the type when Kind is KindArray; nil otherwise.
	// A nested array carries the elements it held when the position
	// was resolved, as Value.Array does.
	Array *Array
	// Offset is the position now: in UTF-16 code units for a text, in
	// elements for an array, in children for an element or fragment.
	// For a deleted unit it is where the unit was.
	Offset int
	// Deleted reports that the unit the position was anchored to has
	// been deleted. yjs then counts it as zero width and the position
	// collapses to where the unit was, under either association; it
	// does not become invalid, and this flag is how a caller learns
	// that the place it named no longer holds the content it named.
	// False for a position anchored to the type itself.
	Deleted bool

	// The identity of the type, for Span and Root: a root's name, or
	// the ref of a nested type.
	isRoot bool
	name   string
	ref    ref
}

// Root returns the name of the root type the position resolved into,
// and ok == false when it resolved into a nested type.
func (r Resolved) Root() (name string, ok bool) {
	return r.name, r.isRoot
}

// sameType reports whether r and o resolved into the same shared type.
func (r Resolved) sameType(o Resolved) bool {
	if r.isRoot != o.isRoot {
		return false
	}

	if r.isRoot {
		return r.name == o.name
	}

	return r.ref == o.ref
}

// Resolve maps p onto the document as t sees it: the shared type it
// points into and the offset in it now. It is what yjs's
// createAbsolutePositionFromRelativePosition(rpos, doc, false)
// answers, with the outcomes yjs folds into null or a plausible offset
// told apart:
//
//   - ErrPositionUnseen: the document has not received the content the
//     position names. The peer that made it is ahead; sync and resolve
//     again.
//   - ErrStaleNode: the type the position points into is deleted, or
//     the content it names has been garbage-collected with its parent.
//     A deleted block is a normal outcome of concurrent editing; the
//     response is to re-read the parent and decide again. yjs refuses
//     this too once it has collected the deleted type's content, which
//     its default garbage collection does; with collection off it
//     answers an offset into a type the document no longer holds, and
//     this package reports a deleted type as gone either way.
//   - ErrOutOfRange: the offset in a text falls inside a surrogate
//     pair, which only a position created inside one by a producer
//     without this package's check can produce.
//   - Any other *PositionError is a caller error: a position into a
//     map, or the zero Position.
//
// A position whose anchored unit has been deleted is not an error: it
// resolves to where the unit was with Resolved.Deleted set. A root the
// document has never seen resolves to KindUndefined at offset 0 and is
// not created, which is yjs's answer without the side effect.
//
// t may be nil, as for every read. Resolution is one call into the
// module per position and is not cached by the transaction; under a
// write scope's ReadTxn it sees the document as the scope opened, so
// an agent resolves before recording ops on the same node, or accounts
// for what its own earlier ops in the scope moved. Undone deletions
// are not followed: nothing on this document records them.
func (d *Doc) Resolve(t *ReadTxn, p Position) (Resolved, error) {
	var r Resolved

	err := d.underRead(t, func(in *instance) error {
		var err error

		r, err = in.resolvePosition(d, p)

		return err
	})
	if err != nil {
		return Resolved{}, err
	}

	return r, nil
}

// ResolvedRange is a Range with both ends resolved under one hold on
// the document.
type ResolvedRange struct {
	Anchor Resolved
	Focus  Resolved
}

// ResolveRange resolves both ends of r under one hold on the document,
// so that nothing lands between them. It fails when either end fails,
// with that end's error; ErrStaleNode from either is the block gone.
func (d *Doc) ResolveRange(t *ReadTxn, r Range) (ResolvedRange, error) {
	var out ResolvedRange

	err := d.underRead(t, func(in *instance) error {
		var err error

		out.Anchor, err = in.resolvePosition(d, r.Anchor)
		if err != nil {
			return err
		}

		out.Focus, err = in.resolvePosition(d, r.Focus)

		return err
	})
	if err != nil {
		return ResolvedRange{}, err
	}

	return out, nil
}

// Span returns the ordered extent of the range when both ends resolved
// into the same shared type: start is the lower offset and length the
// distance to the other, so a focus before its anchor - a backwards
// selection - spans the same units. A length of 0 means the ends have
// met: the text between them was deleted. ok is false when the ends
// are in different types, as a selection across blocks is; what that
// means for the caller's annotation is the caller's decision.
func (r ResolvedRange) Span() (start, length int, ok bool) {
	if !r.Anchor.sameType(r.Focus) {
		return 0, 0, false
	}

	a, f := r.Anchor.Offset, r.Focus.Offset
	if f < a {
		a, f = f, a
	}

	return a, f - a, true
}

// resolvePosition makes one position_resolve call and builds the
// handle. The caller holds the instance.
func (in *instance) resolvePosition(d *Doc, p Position) (Resolved, error) {
	if p.IsZero() {
		return Resolved{}, &PositionError{
			Code:    codeInvalidArgument,
			Message: "the zero Position names nothing",
		}
	}

	var (
		scope uint64
		id    posID
		name  string
	)

	switch {
	case p.hasItem:
		scope, id = scopeItem, p.item
	case p.hasName:
		scope, name = scopeRoot, p.tname
	default:
		scope, id = scopeNested, p.typeID
	}

	ptr, n, err := in.putString(name)
	if err != nil {
		return Resolved{}, err
	}

	defer in.free(ptr, n)

	buf, err := in.buffer("position_resolve", in.posResolve,
		uint64(in.handle), scope, id.client, uint64(id.clock),
		uint64(ptr), uint64(n), api.EncodeI32(int32(p.Assoc())))
	if err != nil {
		return Resolved{}, positionFailure(err)
	}

	r, err := decodeResolved(buf, d)
	if err != nil {
		return Resolved{}, fmt.Errorf("goyjs: decode position_resolve result: %w", err)
	}

	// A nested array handle carries its elements, as the one from
	// Value.Array does, so it is read here under the same hold; the
	// type was live a moment ago, so a value that says otherwise is
	// the module contradicting itself.
	if r.Kind == KindArray && !r.isRoot {
		v := in.exportNode(d, r.ref)

		r.Array = v.Array()
		if r.Array == nil {
			return Resolved{}, &PositionError{
				Code:    codeStaleRef,
				Message: "the array the position resolved into could not be read",
			}
		}
	}

	return r, nil
}

// decodeResolved reads a position_resolve result - kind, type, offset,
// deleted flag - into a Resolved with its handle, where the type is
// one the package can address by handle.
func decodeResolved(buf []byte, doc *Doc) (Resolved, error) {
	d := lib0.NewDecoder(buf)

	head, err := d.ReadN(2)
	if err != nil {
		return Resolved{}, err
	}

	kind, ok := kindOfTag(head[0])
	if !ok {
		return Resolved{}, fmt.Errorf("unknown kind tag %d", head[0])
	}

	r := Resolved{Kind: kind}

	switch head[1] {
	case refRoot:
		r.isRoot = true

		r.name, err = d.ReadVarString()
		if err != nil {
			return Resolved{}, err
		}
	case refNested:
		id, err := readPosID(d)
		if err != nil {
			return Resolved{}, err
		}

		r.ref = ref{nested: true, client: id.client, clock: id.clock}
	default:
		return Resolved{}, fmt.Errorf("unknown type marker %d", head[1])
	}

	offset, err := d.ReadVarUint()
	if err != nil {
		return Resolved{}, err
	}

	if offset > math.MaxUint32 {
		return Resolved{}, fmt.Errorf("offset %d exceeds u32", offset)
	}

	r.Offset = int(offset)

	deleted, err := d.ReadN(1)
	if err != nil {
		return Resolved{}, err
	}

	r.Deleted = deleted[0] != 0

	if !d.EOF() {
		return Resolved{}, fmt.Errorf("%d trailing bytes", len(d.Remaining()))
	}

	r.attachHandle(doc)

	return r, nil
}

// attachHandle builds the Node or Array for the type, where one can
// be built: any nested sequence, and a root the package can name.
func (r *Resolved) attachHandle(doc *Doc) {
	if !r.isRoot {
		if r.Kind.isNode() {
			r.Node = &Node{doc: doc, ref: r.ref}
		}

		// A nested array's elements are filled by the caller.
		return
	}

	switch r.Kind {
	case KindText:
		r.Node = &Node{doc: doc, root: rootRef{kind: rootText, name: r.name}}
	case KindXMLFrag:
		r.Node = &Node{doc: doc, root: rootRef{kind: rootXMLFrag, name: r.name}}
	case KindArray:
		r.Array = &Array{doc: doc, root: rootRef{kind: rootArray, name: r.name}}
	case KindUndefined, KindNull, KindBool, KindInt, KindFloat, KindString,
		KindBytes, KindJSONArray, KindJSONMap, KindMap, KindXMLElem,
		KindXMLText, KindDoc, KindWeak:
		// Not addressable by name; Kind and Root still say what it is.
	}
}

// kindOfTag maps a tree-encoding tag to the Kind it names, for the
// kinds a position can resolve into.
func kindOfTag(tag byte) (Kind, bool) {
	switch tag {
	case tagUndefined:
		return KindUndefined, true
	case tagArray:
		return KindArray, true
	case tagMap:
		return KindMap, true
	case tagText:
		return KindText, true
	case tagXMLElem:
		return KindXMLElem, true
	case tagXMLText:
		return KindXMLText, true
	case tagXMLFrag:
		return KindXMLFrag, true
	default:
		return KindUndefined, false
	}
}

// Same reports whether n and o address the same shared type of the
// same Doc: the same nested node by identity, or the same root by kind
// and name. It is how a resolved position is matched against a node
// the caller has already read, without reading either again.
//
// It is identity of one type, not containment. A position resolves
// into the innermost type it lies in, so a caret in a paragraph block
// an editor embeds in a field is Same as that block's node and not as
// the field's; whether the field holds the block is Value.Holds's
// question, asked of the field's value.
func (n *Node) Same(o *Node) bool {
	if n == nil || o == nil || n.doc != o.doc || n.ref != o.ref {
		return false
	}

	return n.ref.nested || n.root == o.root
}

// Same reports whether a and o address the same array of the same
// Doc. See Node.Same.
func (a *Array) Same(o *Array) bool {
	if a == nil || o == nil || a.doc != o.doc || a.ref != o.ref {
		return false
	}

	return a.ref.nested || a.root == o.root
}

// underRead runs fn against the instance under a hold on the
// document: the transaction given, else the one the Doc has open, else
// a hold of its own for the call. It is the read path for a call whose
// answer a ReadTxn cannot cache - a position, which depends on the
// view and not on a subtree. fn runs under the transaction's cache
// lock, so nothing inside it may read through the transaction.
func (d *Doc) underRead(t *ReadTxn, fn func(in *instance) error) error {
	if t != nil {
		if t.doc != d {
			panic("goyjs: ReadTxn belongs to another Doc")
		}

		ran, err := t.tryCall(fn)
		if !ran {
			panic("goyjs: read through a committed ReadTxn")
		}

		return err
	}

	// The transaction the Doc has open, if it has one. It can commit
	// between the load and the call, in which case the call falls back
	// to a hold of its own, as rootValue does.
	if open := d.reading.Load(); open != nil {
		if open.doc != d {
			panic("goyjs: ReadTxn belongs to another Doc")
		}

		if ran, err := open.tryCall(fn); ran {
			return err
		}
	}

	return d.locked(fn)
}

// tryCall runs fn against the instance under the transaction's cache
// lock, which is what keeps it out of the instance while a
// no-transaction reader on another goroutine is inside tryRoot, and
// reports false without running it when the transaction has ended.
func (t *ReadTxn) tryCall(fn func(in *instance) error) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.open {
		return false, nil
	}

	return true, fn(t.doc.live())
}
