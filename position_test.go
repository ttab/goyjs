package goyjs

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"unicode/utf16"
)

// Positions without node: the two codecs against bytes and strings
// recorded from the pinned yjs, and the behaviour that is the reason
// positions exist - a place held across edits made underneath it.

// utf16Slice returns the length units of s from UTF-16 unit start, so
// a resolved offset can be checked against the text it names.
func utf16Slice(s string, start, length int) string {
	u := utf16.Encode([]rune(s))

	return string(utf16.Decode(u[start : start+length]))
}

// syncInto brings to up to date with from.
func syncInto(t *testing.T, from, to *Doc) {
	t.Helper()

	if err := to.ApplyUpdateV1(from.EncodeDiffV1(to.StateVectorV1())); err != nil {
		t.Fatalf("sync: %v", err)
	}
}

// seedText seeds the root YText name with s.
func seedText(t *testing.T, d *Doc, name, s string) *Node {
	t.Helper()

	err := d.Write(func(w *WriteTxn) error {
		d.Text(name).Insert(w, 0, s)

		return nil
	})
	if err != nil {
		t.Fatalf("seed %q: %v", name, err)
	}

	return d.Text(name)
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}

	return b
}

// positionVectors are positions yjs 13.6.21 created on a document
// with client ID 7 - a root Y.Text "t" holding "Hello world" and a
// Y.XmlText holding "abc" under a map key, whose item is (7, 11) -
// with the bytes encodeRelativePosition produced for each and the
// string JSON.stringify(relativePositionToJSON(rp)) produced. The
// bytes carry no type hint; the JSON does.
var positionVectors = []struct {
	name  string
	bytes string
	json  string
	pos   Position
}{
	{
		"root text, after index 6", "00070600",
		`{"tname":"t","item":{"client":7,"clock":6},"assoc":0}`,
		Position{item: posID{7, 6}, hasItem: true, tname: "t", hasName: true},
	},
	{
		"root text, before index 6", "00070541",
		`{"tname":"t","item":{"client":7,"clock":5},"assoc":-1}`,
		Position{item: posID{7, 5}, hasItem: true, tname: "t", hasName: true, assoc: -1},
	},
	{
		"root text, before index 0", "01017441",
		`{"tname":"t","assoc":-1}`,
		Position{tname: "t", hasName: true, assoc: -1},
	},
	{
		"root text, after the end", "01017400",
		`{"tname":"t","assoc":0}`,
		Position{tname: "t", hasName: true},
	},
	{
		"nested text, after index 1", "00070d00",
		`{"type":{"client":7,"clock":11},"item":{"client":7,"clock":13},"assoc":0}`,
		Position{item: posID{7, 13}, hasItem: true, typeID: posID{7, 11}, hasType: true},
	},
	{
		"nested text, after the end", "02070b00",
		`{"type":{"client":7,"clock":11},"assoc":0}`,
		Position{typeID: posID{7, 11}, hasType: true},
	},
	{
		"nested text, before index 0", "02070b41",
		`{"type":{"client":7,"clock":11},"assoc":-1}`,
		Position{typeID: posID{7, 11}, hasType: true, assoc: -1},
	},
	{
		"assoc 300", "010174ac04",
		`{"tname":"t","assoc":300}`,
		Position{tname: "t", hasName: true, assoc: 300},
	},
	{
		"assoc -300", "010174ec04",
		`{"tname":"t","assoc":-300}`,
		Position{tname: "t", hasName: true, assoc: -300},
	},
	{
		"widest id", "00ffffffffffffff0fffffffff0f00",
		`{"item":{"client":9007199254740991,"clock":4294967295},"assoc":0}`,
		Position{item: posID{1<<53 - 1, 1<<32 - 1}, hasItem: true},
	},
}

// mustEncode is p in the binary form, for a position that has one.
func mustEncode(t *testing.T, p Position) []byte {
	t.Helper()

	b, err := p.Encode()
	if err != nil {
		t.Fatalf("encode position: %v", err)
	}

	return b
}

// withoutHint is p as the binary form carries it: an item anchor
// alone, or a type anchor unchanged.
func withoutHint(p Position) Position {
	if !p.hasItem {
		return p
	}

	return Position{item: p.item, hasItem: true, assoc: p.assoc}
}

func TestPositionBinaryFormMatchesYjs(t *testing.T) {
	for _, v := range positionVectors {
		want := mustHex(t, v.bytes)

		if got := mustEncode(t, v.pos); !bytes.Equal(got, want) {
			t.Errorf("%s: Encode = %x, want %x", v.name, got, want)
		}

		got, err := DecodePosition(want)
		if err != nil {
			t.Errorf("%s: decode: %v", v.name, err)

			continue
		}

		if !got.Equal(withoutHint(v.pos)) {
			t.Errorf("%s: decoded %+v, want %+v", v.name, got, withoutHint(v.pos))
		}

		if hinted := v.pos.hasName || v.pos.hasType; v.pos.hasItem && hinted && got.Equal(v.pos) {
			t.Errorf("%s: the binary form kept the type hint", v.name)
		}

		if re := mustEncode(t, got); !bytes.Equal(re, want) {
			t.Errorf("%s: re-encode = %x, want %x", v.name, re, want)
		}

		if got.Assoc() != v.pos.Assoc() {
			t.Errorf("%s: Assoc = %v, want %v", v.name, got.Assoc(), v.pos.Assoc())
		}
	}

	// yjs reads assoc only when bytes remain; a producer that wrote
	// none is read as 0 and re-encodes with it.
	p, err := DecodePosition(mustHex(t, "000706"))
	if err != nil {
		t.Fatalf("anchor without assoc: %v", err)
	}

	if !p.Equal(Position{item: posID{7, 6}, hasItem: true}) {
		t.Errorf("anchor without assoc decoded as %+v", p)
	}

	if got := mustEncode(t, p); !bytes.Equal(got, mustHex(t, "00070600")) {
		t.Errorf("anchor without assoc re-encodes as %x", got)
	}

	refused := map[string]string{
		"empty":                   "",
		"truncated id":            "0007",
		"unknown tag":             "03070600",
		"trailing bytes":          "0007060000",
		"client beyond 53 bits":   "00808080808080801000",
		"clock beyond 32 bits":    "0007808080801000",
		"assoc without its bytes": "00070680",
	}

	for name, h := range refused {
		if _, err := DecodePosition(mustHex(t, h)); err == nil {
			t.Errorf("%s (%s) decoded", name, h)
		}
	}
}

func TestPositionJSONFormMatchesYjs(t *testing.T) {
	for _, v := range positionVectors {
		got, err := json.Marshal(v.pos)
		if err != nil {
			t.Errorf("%s: marshal: %v", v.name, err)

			continue
		}

		if string(got) != v.json {
			t.Errorf("%s: MarshalJSON = %s, want %s", v.name, got, v.json)
		}

		var back Position
		if err := json.Unmarshal([]byte(v.json), &back); err != nil {
			t.Errorf("%s: unmarshal: %v", v.name, err)

			continue
		}

		if !back.Equal(v.pos) {
			t.Errorf("%s: unmarshalled %+v, want %+v", v.name, back, v.pos)
		}
	}

	// JSON.stringify of a RelativePosition instance spells absent
	// anchors as null: what an editor's awareness state carries.
	instance := []struct{ in, want string }{
		{
			`{"type":null,"tname":"t","item":{"client":7,"clock":6},"assoc":0}`,
			`{"tname":"t","item":{"client":7,"clock":6},"assoc":0}`,
		},
		{
			`{"type":{"client":7,"clock":11},"tname":null,"item":null,"assoc":-1}`,
			`{"type":{"client":7,"clock":11},"assoc":-1}`,
		},
		{
			`{"type":null,"tname":"t","item":null,"assoc":null}`,
			`{"tname":"t","assoc":0}`,
		},
		{
			`{"tname":"t"}`,
			`{"tname":"t","assoc":0}`,
		},
		{
			`{"item":{"client":7,"clock":6},"tname":"t","assoc":0,"editor":"x","cursor":true}`,
			`{"tname":"t","item":{"client":7,"clock":6},"assoc":0}`,
		},
	}

	for _, c := range instance {
		var p Position
		if err := json.Unmarshal([]byte(c.in), &p); err != nil {
			t.Errorf("%s: %v", c.in, err)

			continue
		}

		got, err := json.Marshal(p)
		if err != nil {
			t.Errorf("%s: marshal: %v", c.in, err)

			continue
		}

		if string(got) != c.want {
			t.Errorf("%s -> %s, want %s", c.in, got, c.want)
		}
	}

	refused := []string{
		`{"assoc":0}`,
		`{"type":null,"tname":null,"item":null,"assoc":0}`,
		`{"tname":"t","assoc":0.5}`,
		`{"tname":"t","assoc":"0"}`,
		`{"item":{"client":-1,"clock":0}}`,
		`{"item":{"client":1.5,"clock":0}}`,
		`{"item":{"client":1}}`,
		`{"item":{"client":9007199254740992,"clock":0}}`,
		`{"item":{"client":1,"clock":4294967296}}`,
		`[]`,
	}

	for _, in := range refused {
		var p Position
		if err := json.Unmarshal([]byte(in), &p); err == nil {
			t.Errorf("%s decoded as %+v", in, p)
		}
	}

	// A Range carries the field names slate-yjs uses.
	r := Range{
		Anchor: Position{tname: "t", hasName: true},
		Focus:  Position{tname: "t", hasName: true, assoc: -1},
	}

	got, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal range: %v", err)
	}

	want := `{"anchor":{"tname":"t","assoc":0},"focus":{"tname":"t","assoc":-1}}`
	if string(got) != want {
		t.Errorf("range = %s, want %s", got, want)
	}

	var back Range
	if err := json.Unmarshal(got, &back); err != nil {
		t.Fatalf("unmarshal range: %v", err)
	}

	if !back.Anchor.Equal(r.Anchor) || !back.Focus.Equal(r.Focus) {
		t.Errorf("range round trip: %+v", back)
	}
}

func TestZeroPositionNamesNothing(t *testing.T) {
	var p Position

	if !p.IsZero() {
		t.Error("zero Position is not IsZero")
	}

	if _, err := json.Marshal(p); err == nil {
		t.Error("zero Position marshalled")
	}

	if _, err := p.Encode(); err == nil {
		t.Error("zero Position encoded")
	}

	d := New()
	defer d.Close()

	_, err := d.Resolve(nil, p)

	var pErr *PositionError
	if !errors.As(err, &pErr) {
		t.Fatalf("Resolve(zero) = %v, want *PositionError", err)
	}

	for _, sentinel := range []error{ErrPositionUnseen, ErrStaleNode, ErrOutOfRange} {
		if errors.Is(err, sentinel) {
			t.Errorf("Resolve(zero) matches %v", sentinel)
		}
	}
}

// TestEmptyRootNameHasNoJSONForm: yjs omits an empty tname, so a
// position anchored to a root named "" would marshal anchorless and
// be refused by every reader. MarshalJSON refuses it where it is
// caused; the binary form carries the name and round-trips.
func TestEmptyRootNameHasNoJSONForm(t *testing.T) {
	d := New()
	defer d.Close()

	if err := d.Write(func(w *WriteTxn) error {
		d.Text("").Insert(w, 0, "x")

		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// At the end with AssocAfter the anchor is the type itself.
	typeAnchored, err := d.Text("").Position(nil, 1, AssocAfter)
	if err != nil {
		t.Fatalf("Position: %v", err)
	}

	if _, err := json.Marshal(typeAnchored); err == nil {
		t.Error("a type anchor in a root named \"\" marshalled to JSON")
	}

	back, err := DecodePosition(mustEncode(t, typeAnchored))
	if err != nil {
		t.Fatalf("DecodePosition: %v", err)
	}

	r, err := d.Resolve(nil, back)
	if err != nil || r.Offset != 1 {
		t.Errorf("the binary form resolved to %+v, %v; want offset 1", r, err)
	}

	// An item anchor in the same root marshals: the empty name is only
	// the hint, and yjs drops it the same way.
	itemAnchored, err := d.Text("").Position(nil, 0, AssocAfter)
	if err != nil {
		t.Fatalf("Position: %v", err)
	}

	b, err := json.Marshal(itemAnchored)
	if err != nil {
		t.Fatalf("an item anchor in a root named \"\" did not marshal: %v", err)
	}

	var p Position
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("unmarshal %s: %v", b, err)
	}

	if r, err := d.Resolve(nil, p); err != nil || r.Offset != 0 {
		t.Errorf("the item anchor resolved to %+v, %v; want offset 0", r, err)
	}
}

// bodyWithBlocks seeds the shape an editor stores - a Y.XmlText body
// of embedded Y.XmlText blocks - and returns the body and its blocks
// as read under a fresh transaction.
func bodyWithBlocks(t *testing.T, d *Doc, texts ...string) (*Node, []*Node) {
	t.Helper()

	delta := make(Delta, 0, len(texts))
	for i, s := range texts {
		delta = append(delta, Embed(XMLTextValue(
			Attrs{"id": String(string(rune('a' + i)))},
			Delta{Insert(s, nil)},
		), nil))
	}

	if err := d.MapSet("document", "body", XMLTextValue(nil, delta)); err != nil {
		t.Fatalf("seed body: %v", err)
	}

	return readBlocks(t, d)
}

func readBlocks(t *testing.T, d *Doc) (*Node, []*Node) {
	t.Helper()

	txn := d.NewReadTxn()
	defer txn.Commit()

	body, ok := d.Map("document").Get(txn, "body")
	if !ok {
		t.Fatal("no body")
	}

	blocks := make([]*Node, 0, len(body.Delta()))
	for _, run := range body.Delta() {
		blocks = append(blocks, run.Embed.Node())
	}

	return body.Node(), blocks
}

func blockText(t *testing.T, n *Node) string {
	t.Helper()

	v, ok := n.Value(nil)
	if !ok {
		t.Fatal("block is gone")
	}

	s, _ := v.RichString()

	return s
}

// TestPositionHoldsAcrossEdits is the point of the feature: an agent
// reads a block, decides on a span, and annotates it after a human has
// typed before the span, inside the same block and in the block before
// it, and inserted a new block in front. The span still names the same
// words.
func TestPositionHoldsAcrossEdits(t *testing.T) {
	agent := New()
	defer agent.Close()

	human := New()
	defer human.Close()

	_, blocks := bodyWithBlocks(t, agent, "Hello world", "The quick brown fox")
	syncInto(t, agent, human)

	// The agent finds its phrase and takes a range over it, then
	// spends a while thinking.
	phrase := UTF16Len("The ")

	held, err := blocks[1].Range(nil, phrase, UTF16Len("quick"))
	if err != nil {
		t.Fatalf("range: %v", err)
	}

	caret, err := blocks[1].Position(nil, phrase, AssocAfter)
	if err != nil {
		t.Fatalf("position: %v", err)
	}

	// Meanwhile the human edits: a block in front, text in the block
	// before, and text exactly at the start of the phrase.
	hBody, hBlocks := readBlocks(t, human)

	err = human.Write(func(w *WriteTxn) error {
		hBody.InsertEmbed(w, 0, XMLTextValue(nil, Delta{Insert("A new lead.", nil)}), nil)
		hBlocks[0].Insert(w, 0, "Well, ")
		hBlocks[1].Insert(w, phrase, "very ")

		return nil
	})
	if err != nil {
		t.Fatalf("human edit: %v", err)
	}

	syncInto(t, human, agent)

	// The agent annotates at the resolved span, in the scope it
	// resolves under, so nothing lands between the two.
	err = agent.Write(func(w *WriteTxn) error {
		rr, err := agent.ResolveRange(w.ReadTxn(), held)
		if err != nil {
			return err
		}

		start, length, ok := rr.Span()
		if !ok {
			t.Fatal("range ends parted")
		}

		if !rr.Anchor.Node.Same(blocks[1]) || rr.Anchor.Kind != KindXMLText {
			t.Errorf("anchor resolved into %v, not the block", rr.Anchor)
		}

		if _, isRoot := rr.Anchor.Root(); isRoot {
			t.Error("a nested block resolved as a root")
		}

		want := UTF16Len("The very ")
		if start != want || length != UTF16Len("quick") {
			t.Errorf("span = (%d, %d), want (%d, 5)", start, length, want)
		}

		if rr.Anchor.Deleted || rr.Focus.Deleted {
			t.Error("nothing was deleted")
		}

		v, ok := rr.Anchor.Node.Value(w.ReadTxn())
		if !ok {
			t.Fatal("block gone")
		}

		s, _ := v.RichString()
		if got := utf16Slice(s, start, length); got != "quick" {
			t.Errorf("span names %q", got)
		}

		rr.Anchor.Node.Format(w, start, length, Attrs{"bold": Bool(true)})

		return nil
	})
	if err != nil {
		t.Fatalf("annotate: %v", err)
	}

	// The caret position moved with the typing too.
	r, err := agent.Resolve(nil, caret)
	if err != nil {
		t.Fatalf("resolve caret: %v", err)
	}

	if r.Offset != UTF16Len("The very ") {
		t.Errorf("caret at %d, want %d", r.Offset, UTF16Len("The very "))
	}

	// What the human sees after syncing is exactly "quick" in bold.
	syncInto(t, agent, human)

	_, hBlocks = readBlocks(t, human)

	v, ok := hBlocks[2].Value(nil)
	if !ok {
		t.Fatal("block gone on the human side")
	}

	var (
		bold  []string
		plain string
	)

	for _, run := range v.Delta() {
		plain += run.Text

		if b, ok := run.Attributes["bold"]; ok && b.Bool() {
			bold = append(bold, run.Text)
		}
	}

	if len(bold) != 1 || bold[0] != "quick" {
		t.Errorf("bold runs = %q, want [quick]", bold)
	}

	if plain != "The very quick brown fox" {
		t.Errorf("text = %q", plain)
	}
}

// TestAssociationDecidesTheBoundary pins what Before and After mean at
// the exact gap, and at both edges of the text.
func TestAssociationDecidesTheBoundary(t *testing.T) {
	d := New()
	defer d.Close()

	text := seedText(t, d, "t", "ab")

	at := func(index int, assoc Assoc) Position {
		p, err := text.Position(nil, index, assoc)
		if err != nil {
			t.Fatalf("position %d %v: %v", index, assoc, err)
		}

		return p
	}

	cases := []struct {
		name string
		pos  Position
		want int
	}{
		{"after 1: the gap before b", at(1, AssocAfter), 3},
		{"before 1: the gap after a", at(1, AssocBefore), 2},
		{"before 0: the start, whatever is prepended", at(0, AssocBefore), 0},
		{"after 0: before a, moved by the prepend", at(0, AssocAfter), 1},
		{"after end: the end, whatever is appended", at(2, AssocAfter), 5},
		{"before end: after b, before the append", at(2, AssocBefore), 4},
	}

	// "ab" -> "PaXbS".
	err := d.Write(func(w *WriteTxn) error {
		text.Insert(w, 1, "X")
		text.Insert(w, 0, "P")
		text.Insert(w, 4, "S")

		return nil
	})
	if err != nil {
		t.Fatalf("edit: %v", err)
	}

	txn := d.NewReadTxn()
	defer txn.Commit()

	for _, c := range cases {
		r, err := d.Resolve(txn, c.pos)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)

			continue
		}

		if r.Offset != c.want {
			t.Errorf("%s: offset %d, want %d", c.name, r.Offset, c.want)
		}

		if r.Kind != KindText || !r.Node.Same(text) || r.Deleted {
			t.Errorf("%s: resolved %+v", c.name, r)
		}

		if name, ok := r.Root(); !ok || name != "t" {
			t.Errorf("%s: Root() = %q, %v", c.name, name, ok)
		}
	}
}

// TestRangePinsItsEdges holds a range over a phrase through typing at
// its start, at its end and inside it, and through its deletion.
func TestRangePinsItsEdges(t *testing.T) {
	base := New()
	defer base.Close()

	text := seedText(t, base, "t", "The quick brown fox")

	held, err := text.Range(nil, 4, 5)
	if err != nil {
		t.Fatalf("range: %v", err)
	}

	state := base.EncodeStateV1()

	cases := []struct {
		name       string
		edit       func(w *WriteTxn, n *Node)
		start, len int
		spans      string
		anchorGone bool
		focusGone  bool
	}{
		{"typing at the start stays outside", func(w *WriteTxn, n *Node) {
			n.Insert(w, 4, "very ")
		}, 9, 5, "quick", false, false},
		{"typing at the end stays outside", func(w *WriteTxn, n *Node) {
			n.Insert(w, 9, "ly")
		}, 4, 5, "quick", false, false},
		{"typing inside extends", func(w *WriteTxn, n *Node) {
			n.Insert(w, 6, "XX")
		}, 4, 7, "quXXick", false, false},
		{"deleting the phrase collapses", func(w *WriteTxn, n *Node) {
			n.Delete(w, 4, 5)
		}, 4, 0, "", true, true},
		{"deleting over the start shrinks", func(w *WriteTxn, n *Node) {
			n.Delete(w, 2, 4)
		}, 2, 3, "ick", true, false},
		{"replacing everything before moves", func(w *WriteTxn, n *Node) {
			n.Delete(w, 0, 4)
			n.Insert(w, 0, "A ")
		}, 2, 5, "quick", false, false},
	}

	for _, c := range cases {
		d := New()

		if err := d.ApplyUpdateV1(state); err != nil {
			t.Fatalf("%s: seed: %v", c.name, err)
		}

		err := d.Write(func(w *WriteTxn) error {
			c.edit(w, d.Text("t"))

			return nil
		})
		if err != nil {
			t.Fatalf("%s: edit: %v", c.name, err)
		}

		rr, err := d.ResolveRange(nil, held)
		if err != nil {
			t.Fatalf("%s: resolve: %v", c.name, err)
		}

		start, length, ok := rr.Span()
		if !ok || start != c.start || length != c.len {
			t.Errorf("%s: span = (%d, %d, %v), want (%d, %d, true)", c.name, start, length, ok, c.start, c.len)
		}

		if s := blockText(t, d.Text("t")); utf16Slice(s, start, length) != c.spans {
			t.Errorf("%s: span names %q in %q, want %q", c.name, utf16Slice(s, start, length), s, c.spans)
		}

		if rr.Anchor.Deleted != c.anchorGone || rr.Focus.Deleted != c.focusGone {
			t.Errorf("%s: deleted = (%v, %v), want (%v, %v)", c.name,
				rr.Anchor.Deleted, rr.Focus.Deleted, c.anchorGone, c.focusGone)
		}

		d.Close()
	}
}

// TestPositionIntoDeletedBlockIsStale: the block holding the position
// is gone, and the answer says so rather than resolving into it.
func TestPositionIntoDeletedBlockIsStale(t *testing.T) {
	d := New()
	defer d.Close()

	body, blocks := bodyWithBlocks(t, d, "first", "second")

	inside, err := blocks[1].Position(nil, 3, AssocAfter)
	if err != nil {
		t.Fatalf("position: %v", err)
	}

	edge, err := blocks[1].Position(nil, 0, AssocBefore)
	if err != nil {
		t.Fatalf("position: %v", err)
	}

	err = d.Write(func(w *WriteTxn) error {
		body.Delete(w, 1, 1)

		return nil
	})
	if err != nil {
		t.Fatalf("delete block: %v", err)
	}

	for name, p := range map[string]Position{"unit anchor": inside, "type anchor": edge} {
		_, err := d.Resolve(nil, p)
		if !errors.Is(err, ErrStaleNode) {
			t.Errorf("%s: err = %v, want ErrStaleNode", name, err)
		}

		var pErr *PositionError
		if !errors.As(err, &pErr) || pErr.Code != codeStaleRef {
			t.Errorf("%s: err = %#v, want a STALE_REF PositionError", name, err)
		}
	}

	// A range with one end in the deleted block fails with that end's
	// error.
	r, err := blocks[0].Range(nil, 1, 2)
	if err != nil {
		t.Fatalf("range: %v", err)
	}

	r.Focus = inside

	if _, err := d.ResolveRange(nil, r); !errors.Is(err, ErrStaleNode) {
		t.Errorf("range into the deleted block: %v", err)
	}
}

// TestPositionFromAheadPeerIsUnseen: a position naming content this
// document has not received is unseen, not stale, and resolves once
// the content arrives.
func TestPositionFromAheadPeerIsUnseen(t *testing.T) {
	ahead := New()
	defer ahead.Close()

	behind := New()
	defer behind.Close()

	text := seedText(t, ahead, "t", "abc")
	syncInto(t, ahead, behind)

	err := ahead.Write(func(w *WriteTxn) error {
		text.Insert(w, 3, "def")

		return nil
	})
	if err != nil {
		t.Fatalf("edit: %v", err)
	}

	p, err := text.Position(nil, 4, AssocAfter)
	if err != nil {
		t.Fatalf("position: %v", err)
	}

	_, err = behind.Resolve(nil, p)
	if !errors.Is(err, ErrPositionUnseen) {
		t.Fatalf("behind: err = %v, want ErrPositionUnseen", err)
	}

	if errors.Is(err, ErrStaleNode) {
		t.Error("unseen also matched ErrStaleNode")
	}

	syncInto(t, ahead, behind)

	// behind learned the root from the wire and has written nothing
	// through it, so the root has no kind of its own yet: the offset
	// is answered, the kind and the handle are not. The name still
	// reaches the text under the kind the caller knows it has.
	r, err := behind.Resolve(nil, p)
	if err != nil {
		t.Fatalf("after sync: %v", err)
	}

	name, isRoot := r.Root()
	if r.Offset != 4 || r.Kind != KindUndefined || r.Node != nil || !isRoot || name != "t" {
		t.Errorf("after sync: %+v", r)
	}

	if got := blockText(t, behind.Text("t")); got != "abcdef" {
		t.Errorf("behind reads %q", got)
	}

	// A write through the root gives it its kind.
	err = behind.Write(func(w *WriteTxn) error {
		behind.Text("t").Insert(w, 6, "!")

		return nil
	})
	if err != nil {
		t.Fatalf("write through the root: %v", err)
	}

	r, err = behind.Resolve(nil, p)
	if err != nil {
		t.Fatalf("after the write: %v", err)
	}

	if r.Offset != 4 || r.Kind != KindText || !r.Node.Same(behind.Text("t")) {
		t.Errorf("after the write: %+v", r)
	}
}

func TestPositionRefusals(t *testing.T) {
	d := New()
	defer d.Close()

	text := seedText(t, d, "t", "😀abc")

	if _, err := text.Position(nil, 6, AssocAfter); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("past the end: %v", err)
	}

	if _, err := text.Position(nil, -1, AssocAfter); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("negative: %v", err)
	}

	if _, err := text.Position(nil, 1, AssocBefore); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("inside the surrogate pair: %v", err)
	}

	if _, err := text.Range(nil, 0, 1); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("range ending inside the pair: %v", err)
	}

	if _, err := text.Range(nil, 3, 3); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("range past the end: %v", err)
	}

	for _, assoc := range []Assoc{AssocAfter, AssocBefore} {
		if _, err := text.Position(nil, 5, assoc); err != nil {
			t.Errorf("index == len, %v: %v", assoc, err)
		}

		if _, err := text.Position(nil, 2, assoc); err != nil {
			t.Errorf("index after the pair, %v: %v", assoc, err)
		}
	}

	notASentinel := func(name string, err error) {
		t.Helper()

		var pErr *PositionError
		if !errors.As(err, &pErr) {
			t.Errorf("%s: err = %v, want *PositionError", name, err)

			return
		}

		for _, sentinel := range []error{ErrPositionUnseen, ErrStaleNode, ErrOutOfRange} {
			if errors.Is(err, sentinel) {
				t.Errorf("%s: matches %v", name, sentinel)
			}
		}
	}

	_, err := text.Range(nil, 1, 0)
	notASentinel("zero-length range", err)

	// A position into a map, which nothing here creates but a peer's
	// JSON can name.
	if err := d.MapSetString("m", "k", "v"); err != nil {
		t.Fatalf("seed map: %v", err)
	}

	var intoMap Position
	if err := json.Unmarshal([]byte(`{"tname":"m","assoc":0}`), &intoMap); err != nil {
		t.Fatalf("decode: %v", err)
	}

	_, err = d.Resolve(nil, intoMap)
	notASentinel("position into a map", err)
}

func TestArrayAndChildPositions(t *testing.T) {
	d := New()
	defer d.Close()

	err := d.Write(func(w *WriteTxn) error {
		d.Array("a").Push(w, String("x"))
		d.Array("a").Push(w, String("y"))
		d.Array("a").Push(w, String("z"))
		d.Map("m").Set(w, "arr", ArrayValue(String("x"), String("y")))
		d.XMLFragment("f").PushChild(w, XMLElementValue("p", nil))
		d.XMLFragment("f").PushChild(w, XMLElementValue("div", nil,
			XMLElementValue("a", nil), XMLElementValue("b", nil)))

		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	txn := d.NewReadTxn()

	nested, _ := d.Map("m").Get(txn, "arr")
	frag, _ := d.XMLFragment("f").Value(txn)
	div := frag.Children()[1].Node()

	rootPos, err := d.Array("a").Position(txn, 1, AssocAfter)
	if err != nil {
		t.Fatalf("root array: %v", err)
	}

	nestedPos, err := nested.Array().Position(txn, 1, AssocAfter)
	if err != nil {
		t.Fatalf("nested array: %v", err)
	}

	fragPos, err := d.XMLFragment("f").Position(txn, 1, AssocAfter)
	if err != nil {
		t.Fatalf("fragment: %v", err)
	}

	divPos, err := div.Position(txn, 1, AssocAfter)
	if err != nil {
		t.Fatalf("element: %v", err)
	}

	txn.Commit()

	// One unit in front of each anchor.
	err = d.Write(func(w *WriteTxn) error {
		d.Array("a").Insert(w, 0, String("w"))
		nested.Array().Insert(w, 0, String("w"))
		d.XMLFragment("f").InsertChild(w, 0, XMLElementValue("h1", nil))
		div.InsertChild(w, 0, XMLElementValue("z", nil))

		return nil
	})
	if err != nil {
		t.Fatalf("edit: %v", err)
	}

	r, err := d.Resolve(nil, rootPos)
	if err != nil {
		t.Fatalf("root array: %v", err)
	}

	if r.Kind != KindArray || r.Offset != 2 || !r.Array.Same(d.Array("a")) || r.Node != nil {
		t.Errorf("root array: %+v", r)
	}

	if v, ok := r.Array.Get(nil, r.Offset); !ok || v.String() != "y" {
		t.Errorf("root array offset names %v", v)
	}

	r, err = d.Resolve(nil, nestedPos)
	if err != nil {
		t.Fatalf("nested array: %v", err)
	}

	if r.Kind != KindArray || r.Offset != 2 || !r.Array.Same(nested.Array()) {
		t.Errorf("nested array: %+v", r)
	}

	if _, isRoot := r.Root(); isRoot {
		t.Error("nested array resolved as a root")
	}

	if v, ok := r.Array.Get(nil, r.Offset); !ok || v.String() != "y" || r.Array.Len() != 3 {
		t.Errorf("nested array carries %d elements, offset names %v", r.Array.Len(), v)
	}

	r, err = d.Resolve(nil, fragPos)
	if err != nil {
		t.Fatalf("fragment: %v", err)
	}

	if r.Kind != KindXMLFrag || r.Offset != 2 || !r.Node.Same(d.XMLFragment("f")) {
		t.Errorf("fragment: %+v", r)
	}

	r, err = d.Resolve(nil, divPos)
	if err != nil {
		t.Fatalf("element: %v", err)
	}

	if r.Kind != KindXMLElem || r.Offset != 2 || !r.Node.Same(div) {
		t.Errorf("element: %+v", r)
	}

	if v, ok := r.Node.Value(nil); !ok || v.Children()[r.Offset].Tag() != "b" {
		t.Errorf("element offset names %v", v.Children()[r.Offset].Tag())
	}
}

// TestUnknownRootResolvesWithoutCreating: a root the document has
// never seen is answered, not made.
func TestUnknownRootResolvesWithoutCreating(t *testing.T) {
	d := New()
	defer d.Close()

	before := d.StateVectorV1()

	p, err := d.Text("nope").Position(nil, 0, AssocAfter)
	if err != nil {
		t.Fatalf("position: %v", err)
	}

	if _, err := d.Text("nope").Position(nil, 1, AssocAfter); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("index 1 in an absent root: %v", err)
	}

	j, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if string(j) != `{"tname":"nope","assoc":0}` {
		t.Errorf("position = %s", j)
	}

	r, err := d.Resolve(nil, p)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	name, isRoot := r.Root()
	if r.Kind != KindUndefined || r.Offset != 0 || r.Node != nil || r.Array != nil || !isRoot || name != "nope" {
		t.Errorf("absent root resolved as %+v", r)
	}

	if after := d.StateVectorV1(); !bytes.Equal(before, after) {
		t.Error("asking created the root")
	}

	// Once the root exists the same position resolves into it.
	seedText(t, d, "nope", "now")

	r, err = d.Resolve(nil, p)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	if r.Kind != KindText || r.Offset != 3 || !r.Node.Same(d.Text("nope")) {
		t.Errorf("after creation: %+v", r)
	}
}

func TestSameAddressesOneType(t *testing.T) {
	d := New()
	defer d.Close()

	other := New()
	defer other.Close()

	_, blocks := bodyWithBlocks(t, d, "one", "two")
	_, again := readBlocks(t, d)

	if !blocks[0].Same(again[0]) || blocks[0].Same(again[1]) {
		t.Error("nested identity")
	}

	if !d.Text("t").Same(d.Text("t")) || d.Text("t").Same(d.Text("u")) || d.Text("t").Same(d.XMLFragment("t")) {
		t.Error("root identity")
	}

	if d.Text("t").Same(other.Text("t")) || blocks[0].Same(nil) || (*Node)(nil).Same(blocks[0]) {
		t.Error("another Doc or nil")
	}

	if !d.Array("a").Same(d.Array("a")) || d.Array("a").Same(d.Array("b")) || d.Array("a").Same(other.Array("a")) {
		t.Error("array identity")
	}
}

// TestHoldsPlacesANodeInItsSubtree: a resolved position names the
// innermost type, and Holds is how the value that holds that type
// claims it - through every way a shared type can sit inside another.
func TestHoldsPlacesANodeInItsSubtree(t *testing.T) {
	d := New()
	defer d.Close()

	other := New()
	defer other.Close()

	// A body of two blocks under a nested map, the first block carrying
	// an inline node in its delta and a shared type as a node
	// attribute, beside a nested array holding a rich value and a
	// scalar.
	err := d.Write(func(w *WriteTxn) error {
		d.Map("document").Set(w, "fields", MapValue(map[string]Input{
			"body": XMLTextValue(nil, Delta{
				Embed(XMLTextValue(
					Attrs{"id": String("a"), "meta": TextValue(Delta{Insert("m", nil)})},
					Delta{
						Insert("Hej ", nil),
						Embed(XMLTextValue(Attrs{"type": String("link")}, Delta{Insert("där", nil)}), nil),
						Embed(JSONMap(map[string]Input{"kind": String("marker")}), nil),
					},
				), nil),
				Embed(XMLTextValue(Attrs{"id": String("b")}, Delta{Insert("slut", nil)}), nil),
			}),
		}))
		d.Map("document").Set(w, "items", ArrayValue(XMLTextValue(nil, Delta{Insert("ett", nil)})))
		d.Map("document").Set(w, "title", String("x"))

		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	txn := d.NewReadTxn()
	defer txn.Commit()

	document := d.Map("document")

	fields, ok := document.Get(txn, "fields")
	if !ok {
		t.Fatal("no fields")
	}

	body, ok := fields.Map().Get(txn, "body")
	if !ok {
		t.Fatal("no body")
	}

	items, ok := document.Get(txn, "items")
	if !ok {
		t.Fatal("no items")
	}

	title, ok := document.Get(txn, "title")
	if !ok {
		t.Fatal("no title")
	}

	blocks := body.Delta()
	blockA, blockB := *blocks[0].Embed, *blocks[1].Embed
	inline := *blockA.Delta()[1].Embed

	meta, ok := blockA.Attribute("meta")
	if !ok {
		t.Fatal("block a has no meta attribute")
	}

	item, ok := items.Array().Get(txn, 0)
	if !ok {
		t.Fatal("no item")
	}

	holds := []struct {
		name string
		v    Value
		n    *Node
	}{
		{"a value holds its own node", body, body.Node()},
		{"a field holds an embedded block", body, blockA.Node()},
		{"a field holds the second block too", body, blockB.Node()},
		{"a field holds an inline node inside a block", body, inline.Node()},
		{"a block holds its inline node", blockA, inline.Node()},
		{"a block holds a shared type in a node attribute", blockA, meta.Node()},
		{"a map holds what its entries hold", fields, inline.Node()},
		{"an array holds a rich element", items, item.Node()},
	}

	for _, c := range holds {
		if !c.v.Holds(c.n) {
			t.Errorf("%s: Holds = false", c.name)
		}
	}

	doesNot := []struct {
		name string
		v    Value
		n    *Node
	}{
		{"a block does not hold its sibling", blockA, blockB.Node()},
		{"a block does not hold the field it is embedded in", blockA, body.Node()},
		{"an inline node does not hold the block around it", inline, blockA.Node()},
		{"another Doc's node", body, other.Text("body")},
		{"nil", body, nil},
		{"a scalar holds nothing", title, blockA.Node()},
	}

	for _, c := range doesNot {
		if c.v.Holds(c.n) {
			t.Errorf("%s: Holds = true", c.name)
		}
	}

	// The case the method exists for: a caret resolved into a block is
	// not Same as the field, and the field's value Holds it.
	caret, err := blockB.Node().Position(txn, 2, AssocAfter)
	if err != nil {
		t.Fatalf("Position: %v", err)
	}

	r, err := d.Resolve(txn, caret)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if body.Node().Same(r.Node) {
		t.Error("a caret in a block resolved as Same as the field")
	}

	if !body.Holds(r.Node) || blockA.Holds(r.Node) || !blockB.Holds(r.Node) {
		t.Error("the field and the caret's block hold the caret, and the other block does not")
	}
}

// TestPositionsUnderAScopeSeeItsOpeningState: a position made or
// resolved under a write scope's view sees the document as the scope
// opened, and the scope's own ops move it for the next reader.
func TestPositionsUnderAScopeSeeItsOpeningState(t *testing.T) {
	d := New()
	defer d.Close()

	text := seedText(t, d, "t", "abc")

	var held Position

	err := d.Write(func(w *WriteTxn) error {
		p, err := text.Position(w.ReadTxn(), 1, AssocAfter)
		if err != nil {
			return err
		}

		held = p

		text.Insert(w, 0, "XY")

		// The scope's insert is not visible to its own view.
		r, err := d.Resolve(nil, p)
		if err != nil {
			return err
		}

		if r.Offset != 1 {
			t.Errorf("inside the scope: offset %d, want 1", r.Offset)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("scope: %v", err)
	}

	r, err := d.Resolve(nil, held)
	if err != nil {
		t.Fatalf("after the scope: %v", err)
	}

	if r.Offset != 3 {
		t.Errorf("after the scope: offset %d, want 3", r.Offset)
	}

	// A committed transaction is not a view to resolve under.
	txn := d.NewReadTxn()
	txn.Commit()

	func() {
		defer func() {
			if recover() == nil {
				t.Error("Resolve through a committed ReadTxn did not panic")
			}
		}()

		_, _ = d.Resolve(txn, held)
	}()
}
