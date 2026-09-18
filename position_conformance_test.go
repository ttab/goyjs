package goyjs

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"unicode/utf16"
)

// Positions held to the reference yjs through the Node harness, in
// both directions and in both encodings: the bytes and the JSON a
// position travels as, the offset it resolves to while peers edit
// around it, what becomes of one whose content or whose type has been
// deleted, and the UTF-16 contract at a surrogate pair. Where the two
// disagree yjs is right; nothing here is adjusted to match what Go
// does.

// The copy the conformance works on: the first block is Latin text
// with a BMP symbol, the second carries a flag emoji - two regional
// indicators, four UTF-16 code units - so that every index below is
// in code units, and a position inside a surrogate pair is a case
// that occurs rather than one that has to be contrived.
const (
	conformanceBlock0 = "Räksmörgås ★ smakar"
	conformanceBlock1 = "Hej 🇸🇪 slut"
)

// positionCase is one place in the fixture body: the embedded block it
// is in - -1 for the body itself, whose units are its two embeds - the
// index there and the association.
type positionCase struct {
	name  string
	block int
	index int
	assoc Assoc
}

// at names the case's type for the helper.
func (c positionCase) at() positionAt {
	return positionAt{root: "document", key: "body", block: c.block}
}

// node is the case's type on the Go side.
func (c positionCase) node(body *Node, blocks []*Node) *Node {
	if c.block < 0 {
		return body
	}

	return blocks[c.block]
}

// positionCases covers both associations at both edges of a text, at
// a gap inside one, at the gaps around and between the two surrogate
// pairs of the flag emoji, and in the body itself, where a unit is a
// whole block.
var positionCases = []positionCase{
	{"block 0, start, before", 0, 0, AssocBefore},
	{"block 0, start, after", 0, 0, AssocAfter},
	{"block 0, inside, before", 0, 3, AssocBefore},
	{"block 0, inside, after", 0, 3, AssocAfter},
	{"block 0, at the symbol", 0, UTF16Len("Räksmörgås "), AssocAfter},
	{"block 0, end, before", 0, UTF16Len(conformanceBlock0), AssocBefore},
	{"block 0, end, after", 0, UTF16Len(conformanceBlock0), AssocAfter},
	{"block 1, before the emoji, after", 1, UTF16Len("Hej "), AssocAfter},
	{"block 1, before the emoji, before", 1, UTF16Len("Hej "), AssocBefore},
	{"block 1, between the pairs, after", 1, UTF16Len("Hej 🇸"), AssocAfter},
	{"block 1, between the pairs, before", 1, UTF16Len("Hej 🇸"), AssocBefore},
	{"block 1, after the emoji, after", 1, UTF16Len("Hej 🇸🇪"), AssocAfter},
	{"block 1, after the emoji, before", 1, UTF16Len("Hej 🇸🇪"), AssocBefore},
	{"block 1, end, after", 1, UTF16Len(conformanceBlock1), AssocAfter},
	{"body, first block, after", -1, 0, AssocAfter},
	{"body, second block, after", -1, 1, AssocAfter},
	{"body, second block, before", -1, 1, AssocBefore},
	{"body, end, after", -1, 2, AssocAfter},
	{"body, end, before", -1, 2, AssocBefore},
}

// goPositionFixture seeds the body in Go and loads it into a yjs
// document, so that the IDs a position names were minted by yrs.
func goPositionFixture(t *testing.T, h *nodeHelper) (*Doc, int, *Node, []*Node) {
	t.Helper()

	d := New()
	t.Cleanup(d.Close)

	body, blocks := bodyWithBlocks(t, d, conformanceBlock0, conformanceBlock1)

	nodeDoc := h.newDoc(t, 0)
	t.Cleanup(func() { h.destroyDoc(t, nodeDoc) })

	h.applyUpdateV1(t, nodeDoc, d.EncodeStateV1())

	return d, nodeDoc, body, blocks
}

// yjsPositionFixture seeds the same body in yjs and loads it into a Go
// document, so that the IDs a position names were minted by yjs.
func yjsPositionFixture(t *testing.T, h *nodeHelper) (*Doc, int, *Node, []*Node) {
	t.Helper()

	nodeDoc := h.newDoc(t, 0)
	t.Cleanup(func() { h.destroyDoc(t, nodeDoc) })

	delta := make([]any, 0, 2)

	for i, s := range []string{conformanceBlock0, conformanceBlock1} {
		delta = append(delta, map[string]any{"insert": map[string]any{
			"xmltext": map[string]any{
				"attrs": map[string]any{"id": string(rune('a' + i))},
				"delta": []any{map[string]any{"insert": s}},
			},
		}})
	}

	h.xmlTextSet(t, nodeDoc, "document", "body", xmlTextSpec{"delta": delta})

	d := syncToGo(t, h, nodeDoc)
	t.Cleanup(d.Close)

	body, blocks := readBlocks(t, d)

	return d, nodeDoc, body, blocks
}

// marshalPosition is p in the JSON form, which is what an awareness
// state carries.
func marshalPosition(t *testing.T, p Position) []byte {
	t.Helper()

	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal position: %v", err)
	}

	return b
}

// utf16Boundary reports whether index falls between two UTF-16 code
// units of s rather than inside a surrogate pair, which it does when
// the unit it names is a low surrogate.
func utf16Boundary(s string, index int) bool {
	u := utf16.Encode([]rune(s))
	if index < 0 || index > len(u) {
		return false
	}

	if index == len(u) {
		return true
	}

	return u[index] < 0xdc00 || u[index] > 0xdfff
}

// TestGoPositionsAreYjsPositions: a position created in Go is the
// position yjs creates for the same type, index and association -
// byte for byte in both encodings - and both sides resolve it, in
// either encoding, to the same offset in the same type.
func TestGoPositionsAreYjsPositions(t *testing.T) {
	h := requireHelper(t)
	d, nodeDoc, body, blocks := goPositionFixture(t, h)

	for _, c := range positionCases {
		p, err := c.node(body, blocks).Position(nil, c.index, c.assoc)
		if err != nil {
			t.Errorf("%s: Position: %v", c.name, err)

			continue
		}

		want := h.positionCreate(t, nodeDoc, c.at(), c.index, c.assoc)

		if got := mustEncode(t, p); !bytes.Equal(got, want.binary) {
			t.Errorf("%s: binary form = %x, yjs encodes %x", c.name, got, want.binary)
		}

		if got := marshalPosition(t, p); string(got) != want.json {
			t.Errorf("%s: JSON form = %s, yjs emits %s", c.name, got, want.json)
		}

		expectSameOffset(t, h, d, nodeDoc, c, p, body, blocks)
	}
}

// TestYjsPositionsResolveInGo: a position yjs created - decoded from
// its bytes, and from the JSON an awareness state carries - resolves
// in Go to the offset yjs resolves it to, in the type yjs names.
func TestYjsPositionsResolveInGo(t *testing.T) {
	h := requireHelper(t)
	d, nodeDoc, body, blocks := yjsPositionFixture(t, h)

	for _, c := range positionCases {
		made := h.positionCreate(t, nodeDoc, c.at(), c.index, c.assoc)

		fromBinary, err := DecodePosition(made.binary)
		if err != nil {
			t.Errorf("%s: DecodePosition(%x): %v", c.name, made.binary, err)

			continue
		}

		var fromJSON Position
		if err := json.Unmarshal([]byte(made.json), &fromJSON); err != nil {
			t.Errorf("%s: UnmarshalJSON(%s): %v", c.name, made.json, err)

			continue
		}

		// The same position as an awareness state carries it, where
		// the anchors yjs leaves unset are null rather than missing.
		var fromAwareness Position
		if err := json.Unmarshal([]byte(made.instance), &fromAwareness); err != nil {
			t.Errorf("%s: UnmarshalJSON(%s): %v", c.name, made.instance, err)

			continue
		}

		if !fromAwareness.Equal(fromJSON) {
			t.Errorf("%s: %s decodes differently from %s", c.name, made.instance, made.json)
		}

		// Go creating the position at the same index reaches the same
		// anchor, on a document whose IDs yjs minted.
		mine, err := c.node(body, blocks).Position(nil, c.index, c.assoc)
		if err != nil {
			t.Errorf("%s: Position: %v", c.name, err)

			continue
		}

		if got := mustEncode(t, mine); !bytes.Equal(got, made.binary) {
			t.Errorf("%s: binary form = %x, yjs encodes %x", c.name, got, made.binary)
		}

		expectSameOffset(t, h, d, nodeDoc, c, fromBinary, body, blocks)
		expectSameOffset(t, h, d, nodeDoc, c, fromJSON, body, blocks)
		expectSameOffset(t, h, d, nodeDoc, c, fromAwareness, body, blocks)
	}
}

// expectSameOffset resolves p on both sides - in Go, and in yjs from
// each of the two encodings - and holds the answers to each other and
// to the type the case names.
func expectSameOffset(
	t *testing.T, h *nodeHelper, d *Doc, nodeDoc int,
	c positionCase, p Position, body *Node, blocks []*Node,
) {
	t.Helper()

	got, err := d.Resolve(nil, p)
	if err != nil {
		t.Errorf("%s: Resolve: %v", c.name, err)

		return
	}

	forms := map[string]posForm{
		"binary": binaryForm(mustEncode(t, p)),
		"json":   jsonForm(marshalPosition(t, p)),
	}

	for form, f := range forms {
		yjs := h.positionResolve(t, nodeDoc, c.at(), f)
		if !yjs.found {
			t.Errorf("%s: yjs resolves the %s form to null", c.name, form)

			continue
		}

		if yjs.index != got.Offset {
			t.Errorf("%s: Go resolves to %d, yjs resolves the %s form to %d",
				c.name, got.Offset, form, yjs.index)
		}

		if !yjs.sameAsTarget {
			t.Errorf("%s: yjs resolves the %s form into another type", c.name, form)
		}
	}

	if !got.Node.Same(c.node(body, blocks)) {
		t.Errorf("%s: Go resolves into another type", c.name)
	}

	if got.Deleted {
		t.Errorf("%s: Go reports the anchored unit deleted", c.name)
	}

	if c.block >= 0 {
		text := []string{conformanceBlock0, conformanceBlock1}[c.block]
		if !utf16Boundary(text, got.Offset) {
			t.Errorf("%s: offset %d falls inside a surrogate pair of %q",
				c.name, got.Offset, text)
		}
	}
}

// TestPositionFormsRoundTripThroughYjs: each encoding survives the
// crossing unchanged. The binary form drops the type hint on both
// sides, which is why the JSON of a decoded one is compared against
// the JSON of the position Go decoded rather than against the
// original.
func TestPositionFormsRoundTripThroughYjs(t *testing.T) {
	h := requireHelper(t)
	_, nodeDoc, body, blocks := goPositionFixture(t, h)

	for _, c := range positionCases {
		p, err := c.node(body, blocks).Position(nil, c.index, c.assoc)
		if err != nil {
			t.Errorf("%s: Position: %v", c.name, err)

			continue
		}

		encoded := mustEncode(t, p)
		marshalled := marshalPosition(t, p)

		stripped, err := DecodePosition(encoded)
		if err != nil {
			t.Errorf("%s: DecodePosition: %v", c.name, err)

			continue
		}

		// Go's bytes through yjs and back.
		back := h.positionConvert(t, binaryForm(encoded))
		if !bytes.Equal(back.binary, encoded) {
			t.Errorf("%s: yjs re-encodes Go's bytes as %x, want %x", c.name, back.binary, encoded)
		}

		if want := string(marshalPosition(t, stripped)); back.json != want {
			t.Errorf("%s: yjs reads Go's bytes as %s, want %s", c.name, back.json, want)
		}

		// Go's JSON through yjs and back.
		back = h.positionConvert(t, jsonForm(marshalled))
		if back.json != string(marshalled) {
			t.Errorf("%s: yjs re-emits Go's JSON as %s, want %s", c.name, back.json, marshalled)
		}

		if !bytes.Equal(back.binary, encoded) {
			t.Errorf("%s: yjs encodes Go's JSON as %x, want %x", c.name, back.binary, encoded)
		}

		// yjs's forms through Go and back.
		made := h.positionCreate(t, nodeDoc, c.at(), c.index, c.assoc)

		mineFromBinary, err := DecodePosition(made.binary)
		if err != nil {
			t.Errorf("%s: DecodePosition(yjs): %v", c.name, err)

			continue
		}

		if got := mustEncode(t, mineFromBinary); !bytes.Equal(got, made.binary) {
			t.Errorf("%s: Go re-encodes yjs's bytes as %x, want %x", c.name, got, made.binary)
		}

		var mineFromJSON Position
		if err := json.Unmarshal([]byte(made.json), &mineFromJSON); err != nil {
			t.Errorf("%s: UnmarshalJSON(yjs): %v", c.name, err)

			continue
		}

		if got := marshalPosition(t, mineFromJSON); string(got) != made.json {
			t.Errorf("%s: Go re-emits yjs's JSON as %s, want %s", c.name, got, made.json)
		}

		// The awareness spelling, whose unset anchors are null, is the
		// same position to both sides, and Go re-emits it in the form
		// relativePositionToJSON writes.
		viaInstance := h.positionConvert(t, jsonForm([]byte(made.instance)))
		if !bytes.Equal(viaInstance.binary, made.binary) {
			t.Errorf("%s: yjs encodes %s as %x, want %x",
				c.name, made.instance, viaInstance.binary, made.binary)
		}

		var fromInstance Position
		if err := json.Unmarshal([]byte(made.instance), &fromInstance); err != nil {
			t.Errorf("%s: UnmarshalJSON(%s): %v", c.name, made.instance, err)

			continue
		}

		if got := marshalPosition(t, fromInstance); string(got) != made.json {
			t.Errorf("%s: Go re-emits %s as %s, want %s", c.name, made.instance, got, made.json)
		}
	}
}

// TestConcurrentEditsMovePositionsAlike: positions taken before the
// editing, held while both sides edit - including exactly at a pinned
// gap, which is where the two associations part - and resolved after
// the two documents converge, land on the same offsets on both sides.
func TestConcurrentEditsMovePositionsAlike(t *testing.T) {
	h := requireHelper(t)
	d, nodeDoc, body, blocks := goPositionFixture(t, h)

	held := make(map[string]Position, len(positionCases))

	for _, c := range positionCases {
		p, err := c.node(body, blocks).Position(nil, c.index, c.assoc)
		if err != nil {
			t.Fatalf("%s: Position: %v", c.name, err)
		}

		held[c.name] = p
	}

	// A range over a phrase the agent decided on, pinned so that
	// typing at either edge stays outside it.
	phrase := UTF16Len("Räksmörgås ★ ")

	span, err := blocks[0].Range(nil, phrase, UTF16Len("smakar"))
	if err != nil {
		t.Fatalf("Range: %v", err)
	}

	// yjs types at the gap two cases are pinned to, and inside the
	// emoji block; Go types in the first block concurrently, before
	// either side has seen the other's edit.
	h.xmlTextWrite(t, nodeDoc, textAt{"document", "body", 0}, "insert", map[string]any{
		"index": 3, "value": "XY",
	})
	h.xmlTextWrite(t, nodeDoc, textAt{"document", "body", 1}, "insert", map[string]any{
		"index": UTF16Len("Hej 🇸🇪"), "value": "!",
	})

	err = d.Write(func(w *WriteTxn) error {
		blocks[0].Insert(w, phrase, "mycket ")
		blocks[1].Insert(w, 0, "Å")

		return nil
	})
	if err != nil {
		t.Fatalf("Go edit: %v", err)
	}

	syncToNode(t, h, d, nodeDoc)

	if err := d.ApplyUpdateV1(h.encodeStateV1(t, nodeDoc, d.StateVectorV1())); err != nil {
		t.Fatalf("apply yjs update: %v", err)
	}

	// What the editing does to the first block's positions, stated
	// rather than taken from whatever both sides happen to agree on:
	// text typed before a position moves it, text typed after it does
	// not, and at the gap the position is pinned to - where yjs typed
	// "XY" - the association decides which side of the new text it
	// lands on.
	wantOffsets := map[string]int{
		"block 0, start, before":  0,
		"block 0, start, after":   0,
		"block 0, inside, before": 3,
		"block 0, inside, after":  3 + UTF16Len("XY"),
		"block 0, end, before":    UTF16Len(conformanceBlock0 + "XYmycket "),
		"block 0, end, after":     UTF16Len(conformanceBlock0 + "XYmycket "),
	}

	for _, c := range positionCases {
		p := held[c.name]

		got, err := d.Resolve(nil, p)
		if err != nil {
			t.Errorf("%s: Resolve: %v", c.name, err)

			continue
		}

		if want, ok := wantOffsets[c.name]; ok && got.Offset != want {
			t.Errorf("%s: offset %d after the editing, want %d", c.name, got.Offset, want)
		}

		yjs := h.positionResolve(t, nodeDoc, c.at(), binaryForm(mustEncode(t, p)))
		if !yjs.found {
			t.Errorf("%s: yjs resolves to null", c.name)

			continue
		}

		if yjs.index != got.Offset {
			t.Errorf("%s: Go resolves to %d, yjs to %d", c.name, got.Offset, yjs.index)
		}

		if !yjs.sameAsTarget || !got.Node.Same(c.node(body, blocks)) {
			t.Errorf("%s: the two sides resolved into different types", c.name)
		}
	}

	// The held range still names the words it was taken over, and yjs
	// agrees about both of its ends.
	rr, err := d.ResolveRange(nil, span)
	if err != nil {
		t.Fatalf("ResolveRange: %v", err)
	}

	start, length, ok := rr.Span()
	if !ok {
		t.Fatal("the range's ends parted")
	}

	at := positionAt{root: "document", key: "body", block: 0}

	anchor := h.positionResolve(t, nodeDoc, at, binaryForm(mustEncode(t, span.Anchor)))
	focus := h.positionResolve(t, nodeDoc, at, binaryForm(mustEncode(t, span.Focus)))

	if !anchor.found || !focus.found {
		t.Fatal("yjs resolves an end of the range to null")
	}

	if anchor.index != rr.Anchor.Offset || focus.index != rr.Focus.Offset {
		t.Errorf("range ends: Go (%d, %d), yjs (%d, %d)",
			rr.Anchor.Offset, rr.Focus.Offset, anchor.index, focus.index)
	}

	if got := utf16Slice(blockText(t, blocks[0]), start, length); got != "smakar" {
		t.Errorf("the held range names %q in %q", got, blockText(t, blocks[0]))
	}
}

// TestDeletedContentResolvesAlike: a position whose unit was deleted
// under it collapses to where the unit was, by the same arithmetic on
// both sides, and Go says the unit is gone. A position into a block
// that was itself deleted is refused by both: yjs collects the
// block's content and answers null, this package answers ErrStaleNode.
func TestDeletedContentResolvesAlike(t *testing.T) {
	h := requireHelper(t)
	d, nodeDoc, body, blocks := goPositionFixture(t, h)

	word := UTF16Len("Räksmörgås ★ ")

	inside, err := blocks[0].Position(nil, word+3, AssocAfter)
	if err != nil {
		t.Fatalf("Position: %v", err)
	}

	inBlock1, err := blocks[1].Position(nil, UTF16Len("Hej "), AssocAfter)
	if err != nil {
		t.Fatalf("Position: %v", err)
	}

	// yjs deletes the word the position sits inside.
	h.xmlTextWrite(t, nodeDoc, textAt{"document", "body", 0}, "delete", map[string]any{
		"index": word, "length": UTF16Len("smakar"),
	})

	if err := d.ApplyUpdateV1(h.encodeStateV1(t, nodeDoc, d.StateVectorV1())); err != nil {
		t.Fatalf("apply yjs update: %v", err)
	}

	got, err := d.Resolve(nil, inside)
	if err != nil {
		t.Fatalf("Resolve into deleted content: %v", err)
	}

	at := positionAt{root: "document", key: "body", block: 0}

	yjs := h.positionResolve(t, nodeDoc, at, binaryForm(mustEncode(t, inside)))
	if !yjs.found {
		t.Fatal("yjs resolves a position into deleted content to null")
	}

	if got.Offset != yjs.index {
		t.Errorf("deleted content: Go resolves to %d, yjs to %d", got.Offset, yjs.index)
	}

	if !got.Deleted {
		t.Error("Go does not report the anchored unit as deleted")
	}

	if !got.Node.Same(blocks[0]) {
		t.Error("Go resolves into another type")
	}

	// yjs deletes the second block from the body: the type the other
	// position points into is gone.
	h.xmlTextWrite(t, nodeDoc, textAt{"document", "body", -1}, "delete", map[string]any{
		"index": 1, "length": 1,
	})

	if err := d.ApplyUpdateV1(h.encodeStateV1(t, nodeDoc, d.StateVectorV1())); err != nil {
		t.Fatalf("apply yjs update: %v", err)
	}

	if _, err := d.Resolve(nil, inBlock1); !errors.Is(err, ErrStaleNode) {
		t.Errorf("Resolve into a deleted block = %v, want ErrStaleNode", err)
	}

	gone := h.positionResolve(t, nodeDoc, positionAt{block: -1}, binaryForm(mustEncode(t, inBlock1)))
	if gone.found {
		t.Errorf("yjs resolves a position into a deleted block as %+v, want null", gone)
	}

	// The body itself still resolves, so the refusal is about the
	// deleted block and not about the document.
	atBody, err := body.Position(nil, 0, AssocAfter)
	if err != nil {
		t.Fatalf("Position in the body: %v", err)
	}

	if _, err := d.Resolve(nil, atBody); err != nil {
		t.Errorf("Resolve in the body: %v", err)
	}
}

// TestPositionIntoADeletedTypeWithoutCollection: with yjs's garbage
// collection off the block's content survives its deletion, and yjs
// then answers offset 0 in a type the document no longer shows
// anywhere. This package refuses that with ErrStaleNode instead of
// naming a place inside a deleted block, which is the one answer here
// it does not take from yjs.
func TestPositionIntoADeletedTypeWithoutCollection(t *testing.T) {
	h := requireHelper(t)

	d := New()
	defer d.Close()

	_, blocks := bodyWithBlocks(t, d, conformanceBlock0, conformanceBlock1)

	nodeDoc := h.newDocWithGC(t, 0, false)
	defer h.destroyDoc(t, nodeDoc)

	h.applyUpdateV1(t, nodeDoc, d.EncodeStateV1())

	inBlock1, err := blocks[1].Position(nil, UTF16Len("Hej "), AssocAfter)
	if err != nil {
		t.Fatalf("Position: %v", err)
	}

	h.xmlTextWrite(t, nodeDoc, textAt{"document", "body", -1}, "delete", map[string]any{
		"index": 1, "length": 1,
	})

	if err := d.ApplyUpdateV1(h.encodeStateV1(t, nodeDoc, d.StateVectorV1())); err != nil {
		t.Fatalf("apply yjs update: %v", err)
	}

	yjs := h.positionResolve(t, nodeDoc, positionAt{block: -1}, binaryForm(mustEncode(t, inBlock1)))
	if !yjs.found || !yjs.deletedType || yjs.index != 0 {
		t.Errorf("yjs resolves into the uncollected deleted block as %+v, "+
			"want offset 0 in a deleted type", yjs)
	}

	if _, err := d.Resolve(nil, inBlock1); !errors.Is(err, ErrStaleNode) {
		t.Errorf("Resolve into a deleted block = %v, want ErrStaleNode", err)
	}
}

// TestPositionFromAnAheadPeerIsRefusedOnBothSides: a position naming
// content a document has not received is refused rather than placed.
// yjs answers null, this package ErrPositionUnseen - a code of its
// own, because the answer is to sync and resolve again rather than to
// re-read anything.
func TestPositionFromAnAheadPeerIsRefusedOnBothSides(t *testing.T) {
	h := requireHelper(t)
	d, nodeDoc, _, _ := goPositionFixture(t, h)

	behind := h.newDoc(t, 0)
	defer h.destroyDoc(t, behind)

	h.applyUpdateV1(t, behind, d.EncodeStateV1())

	// The yjs peer types, takes a position inside what it typed, and
	// shares the position without the update that carries the text.
	h.xmlTextWrite(t, nodeDoc, textAt{"document", "body", 0}, "insert", map[string]any{
		"index": 0, "value": "Nytt ",
	})

	ahead := h.positionCreate(t, nodeDoc, positionAt{root: "document", key: "body", block: 0}, 2, AssocAfter)

	p, err := DecodePosition(ahead.binary)
	if err != nil {
		t.Fatalf("DecodePosition: %v", err)
	}

	if _, err := d.Resolve(nil, p); !errors.Is(err, ErrPositionUnseen) {
		t.Errorf("Resolve of an unreceived position = %v, want ErrPositionUnseen", err)
	}

	if got := h.positionResolve(t, behind, positionAt{block: -1}, binaryForm(ahead.binary)); got.found {
		t.Errorf("yjs resolves an unreceived position as %+v, want null", got)
	}
}

// TestPositionsAndSurrogatePairs: the UTF-16 contract at the emoji.
// Go refuses to make a position at an index inside a surrogate pair
// where yjs makes one happily, and refuses to resolve the one yjs
// made rather than answer an offset that splits a character.
func TestPositionsAndSurrogatePairs(t *testing.T) {
	h := requireHelper(t)
	d, nodeDoc, _, blocks := goPositionFixture(t, h)

	inside := UTF16Len("Hej ") + 1

	if _, err := blocks[1].Position(nil, inside, AssocAfter); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("Position inside a surrogate pair = %v, want ErrOutOfRange", err)
	}

	at := positionAt{root: "document", key: "body", block: 1}

	made := h.positionCreate(t, nodeDoc, at, inside, AssocAfter)

	yjs := h.positionResolve(t, nodeDoc, at, binaryForm(made.binary))
	if !yjs.found || yjs.index != inside {
		t.Fatalf("yjs resolves its own position inside a pair as %+v, want offset %d", yjs, inside)
	}

	p, err := DecodePosition(made.binary)
	if err != nil {
		t.Fatalf("DecodePosition: %v", err)
	}

	if _, err := d.Resolve(nil, p); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("Resolve of a position inside a surrogate pair = %v, want ErrOutOfRange", err)
	}
}

// TestArrayPositionsMatchYjs: positions in a Y.Array, whose units are
// elements rather than code units, are the same positions on both
// sides and move the same way when elements are inserted before them.
func TestArrayPositionsMatchYjs(t *testing.T) {
	h := requireHelper(t)

	d := New()
	defer d.Close()

	err := d.Write(func(w *WriteTxn) error {
		items := d.Array("items")
		for _, s := range []string{"ett", "två", "tre"} {
			items.Push(w, String(s))
		}

		return nil
	})
	if err != nil {
		t.Fatalf("seed array: %v", err)
	}

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	h.applyUpdateV1(t, nodeDoc, d.EncodeStateV1())

	at := positionAt{root: "items", kind: "array", block: -1}

	type arrayCase struct {
		index int
		assoc Assoc
	}

	cases := []arrayCase{
		{0, AssocBefore},
		{0, AssocAfter},
		{1, AssocBefore},
		{1, AssocAfter},
		{3, AssocBefore},
		{3, AssocAfter},
	}

	held := make([]Position, 0, len(cases))

	for _, c := range cases {
		p, err := d.Array("items").Position(nil, c.index, c.assoc)
		if err != nil {
			t.Fatalf("Position(%d, %v): %v", c.index, c.assoc, err)
		}

		want := h.positionCreate(t, nodeDoc, at, c.index, c.assoc)
		if got := mustEncode(t, p); !bytes.Equal(got, want.binary) {
			t.Errorf("array position (%d, %v): binary form = %x, yjs encodes %x",
				c.index, c.assoc, got, want.binary)
		}

		held = append(held, p)
	}

	// An element inserted at the head moves everything after it.
	err = d.Write(func(w *WriteTxn) error {
		d.Array("items").Insert(w, 0, String("noll"))

		return nil
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	syncToNode(t, h, d, nodeDoc)

	for i, p := range held {
		got, err := d.Resolve(nil, p)
		if err != nil {
			t.Errorf("array position %d: Resolve: %v", i, err)

			continue
		}

		yjs := h.positionResolve(t, nodeDoc, at, binaryForm(mustEncode(t, p)))
		if !yjs.found {
			t.Errorf("array position %d: yjs resolves to null", i)

			continue
		}

		if got.Offset != yjs.index {
			t.Errorf("array position %d: Go resolves to %d, yjs to %d", i, got.Offset, yjs.index)
		}

		if name, ok := got.Root(); !ok || name != "items" || yjs.root != "items" {
			t.Errorf("array position %d: Go resolved into %q (root=%v), yjs into %q",
				i, name, ok, yjs.root)
		}
	}
}
