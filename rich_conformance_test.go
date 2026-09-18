package goyjs

import (
	"bytes"
	"errors"
	"testing"
)

// The rich surface held to the reference yjs in both directions: the
// shape the Elephant collaborative editing backend's frontend stores
// authored from either side, formatting over adjacent and overlapping
// runs, indices yjs computed and Go writes at, plain Y.Text values,
// and rich values at array indices. Where the two disagree yjs is
// right; nothing here is adjusted to match what Go does.

// goText reads the text a textAt names in a Go document: the Y.Text
// or Y.XmlText under root.key, or the root Y.Text named root when the
// key is empty.
func goText(t *testing.T, d *Doc, txn *ReadTxn, at textAt) Value {
	t.Helper()

	if at.key == "" {
		v, _ := d.Text(at.root).Value(txn)

		return v
	}

	v, ok := d.Map(at.root).Get(txn, at.key)
	if !ok || (v.Kind() != KindXMLText && v.Kind() != KindText) {
		t.Fatalf("%s.%s: ok=%v kind=%s, want a text", at.root, at.key, ok, v.Kind())
	}

	return v
}

// expectTextsAgree compares yjs's own result, yjs's view of Go's
// result and Go's view of its own result for the text at.
func expectTextsAgree(t *testing.T, h *nodeHelper, d *Doc, native, peer int, at textAt, step string) {
	t.Helper()

	syncToNode(t, h, d, peer)

	want := h.xmlTextSnapshot(t, native, at.root, at.key)

	fromGo := h.xmlTextSnapshot(t, peer, at.root, at.key)
	if !jsonEqual(fromGo, want) {
		t.Fatalf("%s: yjs sees Go's write differently from its own:\n  from go: %v\n  native:  %v", step, fromGo, want)
	}

	txn := d.NewReadTxn()
	defer txn.Commit()

	if got := textJSON(goText(t, d, txn, at)); !jsonEqual(got, want) {
		t.Fatalf("%s: Go reads its own write differently from yjs:\n  go:  %v\n  yjs: %v", step, got, want)
	}
}

// TestBodyShapeBothDirections: the frontend's field shape - a
// Y.XmlText whose delta is embedded Y.XmlText blocks carrying their
// properties as attributes, with a nested inline node - authored in Go
// is the document yjs builds from the same shape, and the document
// yjs builds reads in Go as the one Go built. The two authorings are
// compared through yjs's own toDelta(), so neither side is graded by
// its own accessors alone.
func TestBodyShapeBothDirections(t *testing.T) {
	h := requireHelper(t)

	authored := h.newDoc(t, 0)
	defer h.destroyDoc(t, authored)

	h.xmlTextSet(t, authored, "document", "lede", bodySpec)

	want := h.xmlTextSnapshot(t, authored, "document", "lede")

	fromGo := New()
	defer fromGo.Close()

	if err := fromGo.MapSet("document", "lede", bodyInput()); err != nil {
		t.Fatalf("author the body in Go: %v", err)
	}

	// yjs loads the Go-authored body and reports the same delta,
	// attributes and length for it.
	mirror := h.newDoc(t, 0)
	defer h.destroyDoc(t, mirror)

	h.applyUpdateV1(t, mirror, fromGo.EncodeStateV1())

	if got := h.xmlTextSnapshot(t, mirror, "document", "lede"); !jsonEqual(got, want) {
		t.Fatalf("yjs reads the Go-authored body differently from its own:\n  from go: %v\n  yjs:     %v", got, want)
	}

	// And Go reads the yjs-authored body as it reads its own.
	read := syncToGo(t, h, authored)
	defer read.Close()

	txn := read.NewReadTxn()
	defer txn.Commit()

	at := textAt{"document", "lede", -1}

	if got := textJSON(goText(t, read, txn, at)); !jsonEqual(got, want) {
		t.Fatalf("Go reads the yjs-authored body differently from yjs:\n  go:  %v\n  yjs: %v", got, want)
	}

	goTxn := fromGo.NewReadTxn()
	defer goTxn.Commit()

	if got := textJSON(goText(t, fromGo, goTxn, at)); !jsonEqual(got, want) {
		t.Fatalf("Go reads its own body differently from yjs:\n  go:  %v\n  yjs: %v", got, want)
	}
}

// TestConcurrentBlockEditsConverge: an agent editing one block while a
// yjs client edits another converges - each side's update carries only
// its own edit, both integrate the other's, and a third document that
// receives the two in the opposite order lands on the same delta.
func TestConcurrentBlockEditsConverge(t *testing.T) {
	h := requireHelper(t)
	d, native, peer := seedBody(t, h)

	at := textAt{"document", "lede", -1}
	base := d.StateVectorV1()

	// Go edits the heading block and renames it.
	err := d.Write(func(w *WriteTxn) error {
		_, body := bodyNode(t, d, w.ReadTxn())
		heading := body.Delta()[0].Embed.Node()

		heading.InsertWithAttributes(w, UTF16Len("Räksmörgås "), "på Öland ", Attrs{"italic": Bool(true)})
		heading.SetAttribute(w, "id", String("b1-agent"))

		return nil
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	goUpdate := d.EncodeDiffV1(base)

	// yjs edits the paragraph block, having seen none of that.
	h.xmlTextWrite(t, native, textAt{"document", "lede", 1}, "insert", map[string]any{
		"index": 0, "value": "Du: ",
	})
	h.xmlTextWrite(t, native, textAt{"document", "lede", 1}, "setAttribute", map[string]any{
		"attr": "class", "value": "block editing",
	})

	nativeUpdate := h.encodeStateV1(t, native, base)

	if err := d.ApplyUpdateV1(nativeUpdate); err != nil {
		t.Fatalf("apply the yjs edit: %v", err)
	}

	h.applyUpdateV1(t, native, goUpdate)

	// The third document receives the two updates in the opposite
	// order.
	h.applyUpdateV1(t, peer, goUpdate)
	h.applyUpdateV1(t, peer, nativeUpdate)

	want := h.xmlTextSnapshot(t, native, "document", "lede")

	if got := h.xmlTextSnapshot(t, peer, "document", "lede"); !jsonEqual(got, want) {
		t.Fatalf("the two orders diverge:\n  peer:   %v\n  native: %v", got, want)
	}

	txn := d.NewReadTxn()
	defer txn.Commit()

	body := goText(t, d, txn, at)
	if got := textJSON(body); !jsonEqual(got, want) {
		t.Fatalf("Go and yjs diverge after the exchange:\n  go:  %v\n  yjs: %v", got, want)
	}

	// Both edits are present, each where its author put it.
	heading := body.Delta()[0].Embed
	if id, _ := heading.Attribute("id"); id.String() != "b1-agent" {
		t.Errorf("heading id = %q, want b1-agent", id.String())
	}

	if runs := heading.Delta(); len(runs) < 2 || runs[1].Text != "på Öland " || !runs[1].Attributes["italic"].Bool() {
		t.Errorf("heading runs = %+v, want the agent's italic insert as the second run", runs)
	}

	paragraph := body.Delta()[1].Embed
	if class, _ := paragraph.Attribute("class"); class.String() != "block editing" {
		t.Errorf("paragraph class = %q, want \"block editing\"", class.String())
	}

	if runs := paragraph.Delta(); len(runs) == 0 || runs[0].Text != "Du: Hej " {
		t.Errorf("paragraph runs = %+v, want the yjs insert at the front", runs)
	}
}

// TestFormatRunsMatchYjs: formatting applied from Go over adjacent and
// overlapping ranges, and removed over part of a run, packs into the
// delta stated for each step, which is also the delta yjs produces for
// the same calls and reads back from Go's update. An insert inside the
// overlap inherits every attribute in force there.
func TestFormatRunsMatchYjs(t *testing.T) {
	h := requireHelper(t)

	d := New()
	defer d.Close()

	// R ä k s m ö r g å s, one UTF-16 unit each, so the ranges below
	// are readable and every index lands inside a letter yjs and yrs
	// count alike.
	if err := d.MapSet("document", "fmt", XMLTextValue(nil, Delta{Insert("Räksmörgås", nil)})); err != nil {
		t.Fatalf("seed: %v", err)
	}

	native := h.newDoc(t, 0)
	defer h.destroyDoc(t, native)

	peer := h.newDoc(t, 0)
	defer h.destroyDoc(t, peer)

	h.applyUpdateV1(t, native, d.EncodeStateV1())
	h.applyUpdateV1(t, peer, d.EncodeStateV1())

	at := textAt{"document", "fmt", -1}

	bold := map[string]any{"bold": true}
	italic := map[string]any{"italic": true}
	link := map[string]any{"link": "/x"}
	boldLink := map[string]any{"bold": true, "link": "/x"}
	italicLink := map[string]any{"italic": true, "link": "/x"}

	steps := []struct {
		name          string
		index, length int
		attrs         Attrs
		yjsAttrs      map[string]any
		want          []any
	}{
		{
			name: "bold over the first run", index: 0, length: 3,
			attrs: Attrs{"bold": Bool(true)}, yjsAttrs: bold,
			want: []any{
				map[string]any{"insert": "Räk", "attributes": bold},
				map[string]any{"insert": "smörgås"},
			},
		},
		{
			// Adjacent to the bold run, sharing its boundary: the two
			// stay separate runs because their attributes differ.
			name: "italic adjacent to it", index: 3, length: 3,
			attrs: Attrs{"italic": Bool(true)}, yjsAttrs: italic,
			want: []any{
				map[string]any{"insert": "Räk", "attributes": bold},
				map[string]any{"insert": "smö", "attributes": italic},
				map[string]any{"insert": "rgås"},
			},
		},
		{
			// Overlapping the end of the bold run and the start of the
			// italic one, which splits both.
			name: "link overlapping both", index: 2, length: 3,
			attrs: Attrs{"link": String("/x")}, yjsAttrs: link,
			want: []any{
				map[string]any{"insert": "Rä", "attributes": bold},
				map[string]any{"insert": "k", "attributes": boldLink},
				map[string]any{"insert": "sm", "attributes": italicLink},
				map[string]any{"insert": "ö", "attributes": italic},
				map[string]any{"insert": "rgås"},
			},
		},
		{
			// Removing bold over a range that reaches past the bold
			// run leaves the rest of the formatting alone.
			name: "bold removed across the overlap", index: 0, length: 5,
			attrs: Attrs{"bold": Null()}, yjsAttrs: map[string]any{"bold": nil},
			want: []any{
				map[string]any{"insert": "Rä"},
				map[string]any{"insert": "k", "attributes": link},
				map[string]any{"insert": "sm", "attributes": italicLink},
				map[string]any{"insert": "ö", "attributes": italic},
				map[string]any{"insert": "rgås"},
			},
		},
	}

	for _, step := range steps {
		err := d.Write(func(w *WriteTxn) error {
			goText(t, d, w.ReadTxn(), at).Node().Format(w, step.index, step.length, step.attrs)

			return nil
		})
		if err != nil {
			t.Fatalf("%s: Write: %v", step.name, err)
		}

		h.xmlTextWrite(t, native, at, "format", map[string]any{
			"index": step.index, "length": step.length, "attributes": step.yjsAttrs,
		})

		expectTextsAgree(t, h, d, native, peer, at, step.name)

		txn := d.NewReadTxn()
		got := deltaJSON(goText(t, d, txn, at).Delta())
		txn.Commit()

		if !jsonEqual(got, step.want) {
			t.Fatalf("%s: delta is not the stated one:\n  got:  %v\n  want: %v", step.name, got, step.want)
		}
	}

	// An insert inside the overlap inherits italic and the link, as
	// yjs's plain insert does.
	err := d.Write(func(w *WriteTxn) error {
		goText(t, d, w.ReadTxn(), at).Node().Insert(w, 4, "ör")

		return nil
	})
	if err != nil {
		t.Fatalf("insert in the overlap: %v", err)
	}

	h.xmlTextWrite(t, native, at, "insert", map[string]any{"index": 4, "value": "ör"})

	expectTextsAgree(t, h, d, native, peer, at, "insert in the overlap")

	txn := d.NewReadTxn()
	defer txn.Commit()

	want := []any{
		map[string]any{"insert": "Rä"},
		map[string]any{"insert": "k", "attributes": link},
		map[string]any{"insert": "sörm", "attributes": italicLink},
		map[string]any{"insert": "ö", "attributes": italic},
		map[string]any{"insert": "rgås"},
	}

	if got := deltaJSON(goText(t, d, txn, at).Delta()); !jsonEqual(got, want) {
		t.Fatalf("insert in the overlap:\n  got:  %v\n  want: %v", got, want)
	}
}

// TestIndicesFromYjsLandInGo: every index in this test is computed by
// yjs from its own document and used verbatim in Go, so a Go write
// lands where an editor computing the same offset in a browser would
// put it. The text is Swedish copy with a flag emoji, where a byte or
// rune offset differs from the UTF-16 one.
func TestIndicesFromYjsLandInGo(t *testing.T) {
	h := requireHelper(t)

	native := h.newDoc(t, 0)
	defer h.destroyDoc(t, native)

	h.xmlTextSet(t, native, "document", "lede", xmlTextSpec{
		"delta": []any{
			map[string]any{"insert": "Räksmörgås på Öland "},
			map[string]any{"insert": "★ 🇸🇪 ", "attributes": map[string]any{"bold": true}},
			map[string]any{"insert": "är bäst i världen"},
		},
	})

	d := syncToGo(t, h, native)
	defer d.Close()

	peer := h.newDoc(t, 0)
	defer h.destroyDoc(t, peer)

	h.applyUpdateV1(t, peer, d.EncodeStateV1())

	at := textAt{"document", "lede", -1}

	// The length yjs reports for the whole text is the length Go
	// reports, and yjs's String.length for a needle is UTF16Len's
	// answer for the same Go string.
	oland := h.xmlTextIndexOf(t, native, at, "Öland")

	txn := d.NewReadTxn()
	if got := goText(t, d, txn, at).Len(); got != oland.textLength {
		t.Errorf("Len = %d, yjs length = %d", got, oland.textLength)
	}

	txn.Commit()

	if got := UTF16Len("Öland"); got != oland.needleLength {
		t.Errorf("UTF16Len(%q) = %d, yjs String.length = %d", "Öland", got, oland.needleLength)
	}

	if oland.index == len("Räksmörgås på ") {
		t.Fatal("the test text has no non-ASCII before the index, so it proves nothing")
	}

	// An insert at an index yjs computed.
	err := d.Write(func(w *WriteTxn) error {
		goText(t, d, w.ReadTxn(), at).Node().Insert(w, oland.index, "vackra ")

		return nil
	})
	if err != nil {
		t.Fatalf("insert at the yjs index: %v", err)
	}

	h.xmlTextWrite(t, native, at, "insert", map[string]any{"index": oland.index, "value": "vackra "})

	expectTextsAgree(t, h, d, native, peer, at, "insert at a yjs index")

	// A delete of a needle past the emoji, at yjs's index and yjs's
	// length.
	varlden := h.xmlTextIndexOf(t, native, at, " i världen")

	err = d.Write(func(w *WriteTxn) error {
		goText(t, d, w.ReadTxn(), at).Node().Delete(w, varlden.index, varlden.needleLength)

		return nil
	})
	if err != nil {
		t.Fatalf("delete at the yjs index: %v", err)
	}

	h.xmlTextWrite(t, native, at, "delete", map[string]any{
		"index": varlden.index, "length": varlden.needleLength,
	})

	expectTextsAgree(t, h, d, native, peer, at, "delete at a yjs index")

	// And a format over a run that begins after the emoji.
	best := h.xmlTextIndexOf(t, native, at, "bäst")

	err = d.Write(func(w *WriteTxn) error {
		goText(t, d, w.ReadTxn(), at).Node().Format(w, best.index, best.needleLength,
			Attrs{"italic": Bool(true)})

		return nil
	})
	if err != nil {
		t.Fatalf("format at the yjs index: %v", err)
	}

	h.xmlTextWrite(t, native, at, "format", map[string]any{
		"index": best.index, "length": best.needleLength,
		"attributes": map[string]any{"italic": true},
	})

	expectTextsAgree(t, h, d, native, peer, at, "format at a yjs index")

	txn = d.NewReadTxn()
	defer txn.Commit()

	// The formatted run is exactly the word yjs pointed at.
	var formatted string

	for _, run := range goText(t, d, txn, at).Delta() {
		if run.Attributes["italic"].Bool() {
			formatted += run.Text
		}
	}

	if formatted != "bäst" {
		t.Errorf("the italic run is %q, want %q", formatted, "bäst")
	}
}

// TestPlainTextMatchesYjs: a Y.Text - the kind a document holds where
// the value is not an XML node - created and edited from Go is the
// Y.Text yjs builds and edits the same way, both nested under a map
// key and as a root.
func TestPlainTextMatchesYjs(t *testing.T) {
	h := requireHelper(t)

	d := New()
	defer d.Close()

	err := d.MapSet("document", "note", TextValue(Delta{
		Insert("Hej ", nil),
		Insert("världen", Attrs{"bold": Bool(true)}),
	}))
	if err != nil {
		t.Fatalf("create the text: %v", err)
	}

	native := h.newDoc(t, 0)
	defer h.destroyDoc(t, native)

	peer := h.newDoc(t, 0)
	defer h.destroyDoc(t, peer)

	h.textSet(t, native, "document", "note", xmlTextSpec{"delta": []any{
		map[string]any{"insert": "Hej "},
		map[string]any{"insert": "världen", "attributes": map[string]any{"bold": true}},
	}})

	nested := textAt{"document", "note", -1}

	expectTextsAgree(t, h, d, native, peer, nested, "create a Y.Text")

	txn := d.NewReadTxn()
	if got := goText(t, d, txn, nested).Kind(); got != KindText {
		t.Errorf("note kind = %s, want %s", got, KindText)
	}

	txn.Commit()

	// The ops a Y.Text takes, applied from both sides.
	err = d.Write(func(w *WriteTxn) error {
		note := goText(t, d, w.ReadTxn(), nested).Node()

		note.ApplyDelta(w, Delta{
			Retain(UTF16Len("Hej "), nil),
			Insert("hela ", Attrs{"bold": Bool(true)}),
			Retain(UTF16Len("värld"), Attrs{"italic": Bool(true)}),
		})
		note.SetAttribute(w, "role", String("note"))

		return nil
	})
	if err != nil {
		t.Fatalf("edit the text: %v", err)
	}

	h.xmlTextWrite(t, native, nested, "applyDelta", map[string]any{"delta": []any{
		map[string]any{"retain": UTF16Len("Hej ")},
		map[string]any{"insert": "hela ", "attributes": map[string]any{"bold": true}},
		map[string]any{"retain": UTF16Len("värld"), "attributes": map[string]any{"italic": true}},
	}})
	h.xmlTextWrite(t, native, nested, "setAttribute", map[string]any{"attr": "role", "value": "note"})

	expectTextsAgree(t, h, d, native, peer, nested, "edit a Y.Text")

	// A root Y.Text, which both sides address by name.
	root := textAt{"lead", "", -1}

	err = d.Write(func(w *WriteTxn) error {
		lead := d.Text("lead")

		lead.InsertWithAttributes(w, 0, "Räksmörgås", Attrs{"bold": Bool(true)})
		lead.Insert(w, UTF16Len("Räksmörgås"), " på Öland")
		lead.Format(w, 0, 3, Attrs{"italic": Bool(true)})

		return nil
	})
	if err != nil {
		t.Fatalf("write the root text: %v", err)
	}

	h.xmlTextWrite(t, native, root, "insert", map[string]any{
		"index": 0, "value": "Räksmörgås", "attributes": map[string]any{"bold": true},
	})
	h.xmlTextWrite(t, native, root, "insert", map[string]any{
		"index": UTF16Len("Räksmörgås"), "value": " på Öland",
	})
	h.xmlTextWrite(t, native, root, "format", map[string]any{
		"index": 0, "length": 3, "attributes": map[string]any{"italic": true},
	})

	expectTextsAgree(t, h, d, native, peer, root, "write a root Y.Text")
}

// TestRichValuesAtArrayIndices: rich values created at array indices
// from Go are the values yjs creates at the same indices, and an array
// yjs filled reads back in Go the same way.
func TestRichValuesAtArrayIndices(t *testing.T) {
	h := requireHelper(t)

	d := New()
	defer d.Close()

	err := d.Write(func(w *WriteTxn) error {
		blocks := d.Array("blocks")

		blocks.Push(w, XMLTextValue(Attrs{"id": String("b2")}, Delta{
			Insert("Andra ", nil),
			Insert("stycket", Attrs{"bold": Bool(true)}),
		}))
		blocks.Insert(w, 0, XMLTextValue(Attrs{"id": String("b1")}, Delta{Insert("Räksmörgås", nil)}))
		blocks.Push(w, TextValue(Delta{Insert("Efterord", nil)}))
		blocks.Push(w, String("en sträng"))

		return nil
	})
	if err != nil {
		t.Fatalf("fill the array: %v", err)
	}

	native := h.newDoc(t, 0)
	defer h.destroyDoc(t, native)

	h.arrayPushRich(t, native, "blocks", []any{
		map[string]any{"text": xmlTextSpec{
			"attrs": map[string]any{"id": "b1"},
			"delta": []any{map[string]any{"insert": "Räksmörgås"}},
		}},
		map[string]any{"text": xmlTextSpec{
			"attrs": map[string]any{"id": "b2"},
			"delta": []any{
				map[string]any{"insert": "Andra "},
				map[string]any{"insert": "stycket", "attributes": map[string]any{"bold": true}},
			},
		}},
		map[string]any{"ytext": xmlTextSpec{"delta": []any{map[string]any{"insert": "Efterord"}}}},
	})
	h.arrayPushString(t, native, "blocks", "en sträng")

	want := h.arrayRichSnapshot(t, native, "blocks")

	peer := h.newDoc(t, 0)
	defer h.destroyDoc(t, peer)

	h.applyUpdateV1(t, peer, d.EncodeStateV1())

	if got := h.arrayRichSnapshot(t, peer, "blocks"); !jsonEqual(got, want) {
		t.Fatalf("yjs reads Go's array differently from the one it filled:\n  from go: %v\n  yjs:     %v", got, want)
	}

	// Go reads its own array, and the one yjs filled, the same way.
	read := syncToGo(t, h, native)
	defer read.Close()

	for _, c := range []struct {
		name string
		doc  *Doc
	}{{"go", d}, {"yjs", read}} {
		txn := c.doc.NewReadTxn()

		var items []Value

		c.doc.Array("blocks").ForEach(txn, func(_ int, v Value) bool {
			items = append(items, v)

			return true
		})

		got := childrenJSON(items)

		txn.Commit()

		if !jsonEqual(got, want) {
			t.Fatalf("Go reads the %s-authored array differently from yjs:\n  go:  %v\n  yjs: %v", c.name, got, want)
		}
	}
}

// TestIndicesInsideSurrogatePairsAreRefused: an index between the two
// UTF-16 units of one character is refused with ErrOutOfRange by every
// text op and every delta cursor position, and the document is
// unchanged in Go and in the yjs peer receiving Go's updates. yjs
// itself accepts such an index and stores two lone surrogates; yrs
// moves the split to the character boundary but keeps the caller's
// count, and the update it encodes describes a document a yjs peer
// reconstructs differently. Refusing is the deviation docs/abi.md
// states. The write at the boundary after the pair lands and matches
// the same yjs call.
func TestIndicesInsideSurrogatePairsAreRefused(t *testing.T) {
	h := requireHelper(t)

	d := New()
	defer d.Close()

	// 😀 is one character and two units, so index 1 is inside it.
	if err := d.MapSet("document", "emoji", XMLTextValue(nil, Delta{Insert("😀abc", nil)})); err != nil {
		t.Fatalf("seed: %v", err)
	}

	native := h.newDoc(t, 0)
	defer h.destroyDoc(t, native)

	peer := h.newDoc(t, 0)
	defer h.destroyDoc(t, peer)

	h.applyUpdateV1(t, native, d.EncodeStateV1())
	h.applyUpdateV1(t, peer, d.EncodeStateV1())

	at := textAt{"document", "emoji", -1}
	before := d.StateVectorV1()

	bold := Attrs{"bold": Bool(true)}

	cases := []struct {
		name string
		op   func(w *WriteTxn, n *Node)
	}{
		{"insert", func(w *WriteTxn, n *Node) { n.Insert(w, 1, "X") }},
		{"insert with attributes", func(w *WriteTxn, n *Node) { n.InsertWithAttributes(w, 1, "X", bold) }},
		{"embed", func(w *WriteTxn, n *Node) {
			n.InsertEmbed(w, 1, JSONMap(map[string]Input{"k": String("v")}), nil)
		}},
		{"delete starting inside", func(w *WriteTxn, n *Node) { n.Delete(w, 1, 1) }},
		{"delete ending inside", func(w *WriteTxn, n *Node) { n.Delete(w, 0, 1) }},
		{"format", func(w *WriteTxn, n *Node) { n.Format(w, 1, 2, bold) }},
		{"delta retain", func(w *WriteTxn, n *Node) {
			n.ApplyDelta(w, Delta{Retain(1, nil), Insert("X", nil)})
		}},
		{"delta retain formatting", func(w *WriteTxn, n *Node) {
			n.ApplyDelta(w, Delta{Retain(1, bold)})
		}},
		{"delta delete", func(w *WriteTxn, n *Node) {
			n.ApplyDelta(w, Delta{Delete(1)})
		}},
		// A pair the scope itself inserts: "😀" at 5 makes index 6
		// fall inside the new one.
		{"pair inserted by the scope", func(w *WriteTxn, n *Node) {
			n.Insert(w, 5, "😀")
			n.Insert(w, 6, "X")
		}},
	}

	for _, c := range cases {
		err := d.Write(func(w *WriteTxn) error {
			c.op(w, goText(t, d, w.ReadTxn(), at).Node())

			return nil
		})
		if !errors.Is(err, ErrOutOfRange) {
			t.Errorf("%s: err=%v, want ErrOutOfRange", c.name, err)
		}

		if after := d.StateVectorV1(); !bytes.Equal(before, after) {
			t.Errorf("%s changed the document: %x -> %x", c.name, before, after)
		}
	}

	// The peer has nothing to receive, and the text is the seeded one
	// on every side.
	expectTextsAgree(t, h, d, native, peer, at, "after the refusals")

	// The boundary after the pair is where yjs puts the same insert.
	err := d.Write(func(w *WriteTxn) error {
		goText(t, d, w.ReadTxn(), at).Node().Insert(w, 2, "X")

		return nil
	})
	if err != nil {
		t.Fatalf("insert after the pair: %v", err)
	}

	h.xmlTextWrite(t, native, at, "insert", map[string]any{"index": 2, "value": "X"})

	expectTextsAgree(t, h, d, native, peer, at, "insert after the pair")

	txn := d.NewReadTxn()
	defer txn.Commit()

	if got := goText(t, d, txn, at); got.Len() != 6 || got.Delta()[0].Text != "😀Xabc" {
		t.Errorf("after the insert: len %d, runs %+v; want 6 and \"😀Xabc\"", got.Len(), got.Delta())
	}
}
