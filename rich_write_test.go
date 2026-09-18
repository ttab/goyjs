package goyjs

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/ttab/goyjs/internal/lib0"
)

// The write surface against the reference yjs. Every case makes a
// write in Go, makes the same write natively in a yjs document that
// started from the same state, syncs the Go update into a second yjs
// document, and compares the three: what yjs did itself, what yjs sees
// of what Go did, and what Go reads back of its own document.

// bodyInput is a Slate document as slate-yjs stores it, as an Input:
// a Y.XmlText whose delta is embedded Y.XmlText blocks carrying their
// properties as node attributes, with marks as format attributes and
// an inline embedded node inside one block. The text carries Swedish
// letters, a BMP symbol and a flag emoji so that every index below
// counts UTF-16 units and not bytes or runes.
func bodyInput() Input {
	return XMLTextValue(nil, Delta{
		Embed(XMLTextValue(Attrs{
			"type": String("core/heading-1"), "id": String("b1"), "class": String("block"),
			"properties": JSONMap(map[string]Input{"level": Float(1)}),
		}, Delta{
			Insert("Räksmörgås ", nil),
			Insert("★ fet", Attrs{"bold": Bool(true)}),
		}), nil),
		Embed(XMLTextValue(Attrs{
			"type": String("core/text"), "id": String("b2"), "class": String("block"),
		}, Delta{
			Insert("Hej ", nil),
			Embed(XMLTextValue(Attrs{
				"type": String("core/link"), "id": String("i1"), "class": String("inline"),
				"properties": JSONMap(map[string]Input{"url": String("https://example.com/länk")}),
			}, Delta{Insert("länk", nil)}), nil),
			Insert(" 🇸🇪 slut", Attrs{"italic": Bool(true), "size": Float(2)}),
		}), nil),
		Embed(JSONMap(map[string]Input{"kind": String("image"), "n": Float(3)}), Attrs{"mark": String("x")}),
	})
}

// seedBody writes bodyInput under document.lede in a fresh Go Doc and
// returns the Doc with two yjs documents loaded from its state: one
// for native yjs writes and one to receive the Go updates.
func seedBody(t *testing.T, h *nodeHelper) (*Doc, int, int) {
	t.Helper()

	d := New()
	t.Cleanup(d.Close)

	if err := d.MapSet("document", "lede", bodyInput()); err != nil {
		t.Fatalf("seed body: %v", err)
	}

	native := h.newDoc(t, 0)
	t.Cleanup(func() { h.destroyDoc(t, native) })

	peer := h.newDoc(t, 0)
	t.Cleanup(func() { h.destroyDoc(t, peer) })

	h.applyUpdateV1(t, native, d.EncodeStateV1())
	h.applyUpdateV1(t, peer, d.EncodeStateV1())

	return d, native, peer
}

// bodyNode reads document.lede and returns its Node and its Value.
func bodyNode(t *testing.T, d *Doc, txn *ReadTxn) (*Node, Value) {
	t.Helper()

	body, ok := d.Map("document").Get(txn, "lede")
	if !ok || body.Kind() != KindXMLText {
		t.Fatalf("collab.body: ok=%v kind=%s, want xml_text", ok, body.Kind())
	}

	return body.Node(), body
}

// syncToNode ships everything the yjs document lacks from the Go Doc.
func syncToNode(t *testing.T, h *nodeHelper, d *Doc, nodeDoc int) {
	t.Helper()

	h.applyUpdateV1(t, nodeDoc, d.EncodeDiffV1(h.stateVectorV1(t, nodeDoc)))
}

// expectBodiesAgree compares yjs's own result, yjs's view of Go's
// result and Go's view of its own result for document.lede.
func expectBodiesAgree(t *testing.T, h *nodeHelper, d *Doc, native, peer int, step string) {
	t.Helper()

	expectTextsAgree(t, h, d, native, peer, textAt{"document", "lede", -1}, step)
}

// TestGoRichWritesMatchYjs: each write op made in Go lands where and
// how the same yjs call lands it - insert inheriting and explicit,
// embed of a JSON value and of a block, delete, format setting and
// removing, node attributes set and removed, applyDelta with every op
// kind - with the indices counted in UTF-16 units through Swedish
// text and a flag emoji.
func TestGoRichWritesMatchYjs(t *testing.T) {
	h := requireHelper(t)
	d, native, peer := seedBody(t, h)

	heading := UTF16Len("Räksmörgås ")

	steps := []struct {
		name  string
		block int // -1 for the body itself
		goOp  func(w *WriteTxn, n *Node)
		yjsOp string
		args  map[string]any
	}{
		{
			// Inside the bold run: the insert inherits bold.
			name: "insert inherits", block: 0,
			goOp:  func(w *WriteTxn, n *Node) { n.Insert(w, heading+2, "mycket ") },
			yjsOp: "insert", args: map[string]any{"index": heading + 2, "value": "mycket "},
		},
		{
			// At the end of the bold run with empty attributes: bold is
			// negated and the run is plain.
			name: "insert explicit empty", block: 0,
			goOp: func(w *WriteTxn, n *Node) {
				n.InsertWithAttributes(w, UTF16Len("Räksmörgås ★ mycket fet"), " slut", nil)
			},
			yjsOp: "insert", args: map[string]any{
				"index": UTF16Len("Räksmörgås ★ mycket fet"), "value": " slut", "attributes": map[string]any{},
			},
		},
		{
			name: "insert explicit", block: 0,
			goOp: func(w *WriteTxn, n *Node) {
				n.InsertWithAttributes(w, 0, "Ny: ", Attrs{"italic": Bool(true)})
			},
			yjsOp: "insert", args: map[string]any{
				"index": 0, "value": "Ny: ", "attributes": map[string]any{"italic": true},
			},
		},
		{
			// After the flag emoji, which is four units.
			name: "insert after surrogate pairs", block: 1,
			goOp: func(w *WriteTxn, n *Node) {
				n.Insert(w, UTF16Len("Hej ")+1+UTF16Len(" 🇸🇪"), " (SE)")
			},
			yjsOp: "insert", args: map[string]any{"index": UTF16Len("Hej ") + 1 + UTF16Len(" 🇸🇪"), "value": " (SE)"},
		},
		{
			name: "embed json", block: 1,
			goOp: func(w *WriteTxn, n *Node) {
				n.InsertEmbed(w, 4, JSONMap(map[string]Input{"kind": String("icon")}), Attrs{"mark": String("m")})
			},
			yjsOp: "insertEmbed", args: map[string]any{
				"index": 4, "value": map[string]any{"embed": map[string]any{"kind": "icon"}},
				"attributes": map[string]any{"mark": "m"},
			},
		},
		{
			name: "embed block", block: -1,
			goOp: func(w *WriteTxn, n *Node) {
				n.InsertEmbed(w, 2, XMLTextValue(Attrs{
					"type": String("core/text"), "id": String("b3"),
					"properties": JSONMap(map[string]Input{"n": Float(3)}),
				}, Delta{Insert("Tredje ", nil), Insert("★", Attrs{"bold": Bool(true)})}), nil)
			},
			yjsOp: "insertEmbed", args: map[string]any{
				"index": 2, "value": map[string]any{"xmltext": xmlTextSpec{
					"attrs": map[string]any{"type": "core/text", "id": "b3", "properties": map[string]any{"n": 3}},
					"delta": []any{
						map[string]any{"insert": "Tredje "},
						map[string]any{"insert": "★", "attributes": map[string]any{"bold": true}},
					},
				}},
			},
		},
		{
			name: "delete across runs", block: 0,
			goOp: func(w *WriteTxn, n *Node) {
				n.Delete(w, UTF16Len("Ny: Räksmörg"), UTF16Len("ås ★ my"))
			},
			yjsOp: "delete", args: map[string]any{"index": UTF16Len("Ny: Räksmörg"), "length": UTF16Len("ås ★ my")},
		},
		{
			name: "format set", block: 1,
			goOp: func(w *WriteTxn, n *Node) {
				n.Format(w, 0, 3, Attrs{"bold": Bool(true), "size": Float(2)})
			},
			yjsOp: "format", args: map[string]any{
				"index": 0, "length": 3, "attributes": map[string]any{"bold": true, "size": 2},
			},
		},
		{
			name: "format null removes", block: 1,
			goOp: func(w *WriteTxn, n *Node) {
				n.Format(w, 1, 1, Attrs{"bold": Null()})
			},
			yjsOp: "format", args: map[string]any{
				"index": 1, "length": 1, "attributes": map[string]any{"bold": nil},
			},
		},
		{
			name: "set attribute string", block: 1,
			goOp: func(w *WriteTxn, n *Node) {
				n.SetAttribute(w, "id", String("b2-renamed"))
			},
			yjsOp: "setAttribute", args: map[string]any{"attr": "id", "value": "b2-renamed"},
		},
		{
			name: "set attribute object", block: 1,
			goOp: func(w *WriteTxn, n *Node) {
				n.SetAttribute(w, "properties", JSONMap(map[string]Input{
					"level": Float(2), "tags": JSONArray(String("a"), Bool(false), Null()),
				}))
			},
			yjsOp: "setAttribute", args: map[string]any{"attr": "properties", "value": map[string]any{
				"level": 2, "tags": []any{"a", false, nil},
			}},
		},
		{
			name: "remove attribute", block: 1,
			goOp: func(w *WriteTxn, n *Node) {
				n.RemoveAttribute(w, "class")
			},
			yjsOp: "removeAttribute", args: map[string]any{"attr": "class"},
		},
		{
			name: "apply delta", block: 0,
			goOp: func(w *WriteTxn, n *Node) {
				n.ApplyDelta(w, Delta{
					Retain(2, nil),
					Insert("→", Attrs{"bold": Bool(true)}),
					Delete(1),
					Retain(3, Attrs{"italic": Bool(true), "size": Float(3)}),
					Embed(JSONMap(map[string]Input{"kind": String("rule")}), nil),
					Embed(XMLTextValue(Attrs{"type": String("core/link")}, Delta{Insert("där", nil)}),
						Attrs{"mark": String("y")}),
					Retain(1, Attrs{"italic": Null()}),
					Insert("", Attrs{"bold": Bool(true)}),
					Insert(" 🇸🇪", nil),
				})
			},
			yjsOp: "applyDelta", args: map[string]any{"delta": []any{
				map[string]any{"retain": 2},
				map[string]any{"insert": "→", "attributes": map[string]any{"bold": true}},
				map[string]any{"delete": 1},
				map[string]any{"retain": 3, "attributes": map[string]any{"italic": true, "size": 3}},
				map[string]any{"insert": map[string]any{"embed": map[string]any{"kind": "rule"}}},
				map[string]any{"insert": map[string]any{"xmltext": xmlTextSpec{
					"attrs": map[string]any{"type": "core/link"},
					"delta": []any{map[string]any{"insert": "där"}},
				}}, "attributes": map[string]any{"mark": "y"}},
				map[string]any{"retain": 1, "attributes": map[string]any{"italic": nil}},
				map[string]any{"insert": "", "attributes": map[string]any{"bold": true}},
				map[string]any{"insert": " 🇸🇪"},
			}},
		},
	}

	for _, step := range steps {
		err := d.Write(func(w *WriteTxn) error {
			n, body := bodyNode(t, d, w.ReadTxn())
			if step.block >= 0 {
				n = body.Delta()[step.block].Embed.Node()
			}

			step.goOp(w, n)

			return nil
		})
		if err != nil {
			t.Fatalf("%s: Write: %v", step.name, err)
		}

		h.xmlTextWrite(t, native, textAt{"document", "lede", step.block}, step.yjsOp, step.args)

		expectBodiesAgree(t, h, d, native, peer, step.name)
	}
}

// TestApplyDeltaIsOneTransaction: a scope holding several ops on
// several nodes lands as one update that a peer applies whole, and a
// scope the module refuses lands as nothing - the state vector is
// unchanged and the diff a peer would fetch is empty. Between the two
// there is no third outcome, which is what makes an agent's edit
// atomic.
func TestApplyDeltaIsOneTransaction(t *testing.T) {
	h := requireHelper(t)
	d, native, peer := seedBody(t, h)

	before := d.StateVectorV1()

	err := d.Write(func(w *WriteTxn) error {
		body, v := bodyNode(t, d, w.ReadTxn())
		blocks := v.Delta()

		blocks[0].Embed.Node().ApplyDelta(w, Delta{
			Retain(UTF16Len("Räksmörgås "), nil),
			Insert("mycket ", Attrs{"bold": Bool(true)}),
			Retain(UTF16Len("★ "), nil),
			Delete(UTF16Len("fet")),
			Insert("god", Attrs{"bold": Bool(true), "italic": Bool(true)}),
		})
		blocks[1].Embed.Node().Delete(w, 0, UTF16Len("Hej "))
		blocks[1].Embed.Node().SetAttribute(w, "id", String("b2b"))
		body.Delete(w, 2, 1)
		body.InsertEmbed(w, 0, XMLTextValue(Attrs{"type": String("core/lede")}, Delta{Insert("Ingress", nil)}), nil)

		return nil
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	// The same edit natively, in one yjs transaction per call; the
	// end state is what matters.
	h.xmlTextWrite(t, native, textAt{"document", "lede", 0}, "applyDelta", map[string]any{"delta": []any{
		map[string]any{"retain": UTF16Len("Räksmörgås ")},
		map[string]any{"insert": "mycket ", "attributes": map[string]any{"bold": true}},
		map[string]any{"retain": UTF16Len("★ ")},
		map[string]any{"delete": UTF16Len("fet")},
		map[string]any{"insert": "god", "attributes": map[string]any{"bold": true, "italic": true}},
	}})
	h.xmlTextWrite(t, native, textAt{"document", "lede", 1}, "delete", map[string]any{
		"index": 0, "length": UTF16Len("Hej "),
	})
	h.xmlTextWrite(t, native, textAt{"document", "lede", 1}, "setAttribute", map[string]any{"attr": "id", "value": "b2b"})
	h.xmlTextWrite(t, native, textAt{"document", "lede", -1}, "delete", map[string]any{"index": 2, "length": 1})
	h.xmlTextWrite(t, native, textAt{"document", "lede", -1}, "insertEmbed", map[string]any{
		"index": 0, "value": map[string]any{"xmltext": xmlTextSpec{
			"attrs": map[string]any{"type": "core/lede"},
			"delta": []any{map[string]any{"insert": "Ingress"}},
		}},
	})

	// The peer receives the scope as one update and sees all of it.
	update := d.EncodeDiffV1(before)
	h.applyUpdateV1(t, peer, update)

	want := h.xmlTextSnapshot(t, native, "document", "lede")
	if got := h.xmlTextSnapshot(t, peer, "document", "lede"); !jsonEqual(got, want) {
		t.Fatalf("peer after one update:\n  got:  %v\n  want: %v", got, want)
	}

	// A refused scope: valid ops followed by one the module refuses.
	// Nothing lands, including the valid ops before it. A diff carries
	// the whole delete set whatever the state vector, so "nothing" is
	// the diff being what it was.
	before = d.StateVectorV1()
	baseline := d.EncodeDiffV1(before)

	err = d.Write(func(w *WriteTxn) error {
		body, v := bodyNode(t, d, w.ReadTxn())
		block := v.Delta()[1].Embed.Node()

		block.Insert(w, 0, "never ")
		body.SetAttribute(w, "never", String("x"))
		block.Delete(w, 1000, 1)

		return nil
	})

	var werr *WriteError
	if !errors.As(err, &werr) || !errors.Is(err, ErrOutOfRange) || werr.Index != 2 {
		t.Fatalf("refused scope: err=%v, want *WriteError ErrOutOfRange at op 2", err)
	}

	if after := d.StateVectorV1(); !bytes.Equal(before, after) {
		t.Errorf("a refused scope changed the state vector: %x -> %x", before, after)
	}

	if diff := d.EncodeDiffV1(before); !bytes.Equal(diff, baseline) {
		t.Errorf("a refused scope produced an update: %x, was %x", diff, baseline)
	}

	if got := h.xmlTextSnapshot(t, peer, "document", "lede"); !jsonEqual(got, want) {
		t.Errorf("peer changed after a refused scope:\n  got:  %v\n  want: %v", got, want)
	}

	txn := d.NewReadTxn()
	defer txn.Commit()

	if _, body := bodyNode(t, d, txn); !jsonEqual(textJSON(body), want) {
		t.Errorf("Go document changed after a refused scope: %v", textJSON(body))
	}
}

// TestWriteScopeIsAtomicToReaders: a reader on another goroutine
// cannot see a scope half-applied. It blocks on the document until the
// scope commits and then sees every op the scope recorded, and a
// scope's own read view sees none of them.
func TestWriteScopeIsAtomicToReaders(t *testing.T) {
	d := New()
	defer d.Close()

	err := d.MapSet("document", "lede", XMLTextValue(nil, Delta{Insert("abc", nil)}))
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	w := d.NewWriteTxn()

	body, v := bodyNode(t, d, w.ReadTxn())
	body.Insert(w, 3, "def")
	body.Format(w, 0, 3, Attrs{"bold": Bool(true)})
	body.SetAttribute(w, "id", String("x"))

	// The scope's own view is the document as it was when the scope
	// opened.
	if again, _ := body.Value(w.ReadTxn()); again.Len() != 3 || v.Len() != 3 {
		t.Errorf("scope view changed under its own writes: %d", again.Len())
	}

	seen := make(chan Value, 1)

	var wg sync.WaitGroup

	wg.Add(1)

	go func() {
		defer wg.Done()

		txn := d.NewReadTxn()
		defer txn.Commit()

		got, _ := d.Map("document").Get(txn, "lede")
		seen <- got
	}()

	if err := w.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	wg.Wait()

	got := <-seen
	if got.Len() != 6 {
		t.Fatalf("reader saw Len %d, want 6", got.Len())
	}

	runs := got.Delta()
	if len(runs) != 2 || runs[0].Text != "abc" || !runs[0].Attributes["bold"].Bool() || runs[1].Text != "def" {
		t.Errorf("reader saw runs %+v, want bold abc then plain def", runs)
	}

	if id, ok := got.Attribute("id"); !ok || id.String() != "x" {
		t.Errorf("reader saw id %q, %v; want x", id.String(), ok)
	}
}

// TestRichRoundTrip: a yjs-authored body read in Go, rebuilt as an
// Input from the Value and written into a fresh Go document, reads in
// a fresh yjs document as the original toDelta() - and the fresh Go
// document reads its own write the same way. Reading, creating whole
// and writing are one shape.
func TestRichRoundTrip(t *testing.T) {
	h := requireHelper(t)

	origin := h.newDoc(t, 0)
	defer h.destroyDoc(t, origin)

	h.xmlTextSet(t, origin, "document", "lede", bodySpec)

	want := h.xmlTextSnapshot(t, origin, "document", "lede")

	read := syncToGo(t, h, origin)
	defer read.Close()

	txn := read.NewReadTxn()
	_, body := bodyNode(t, read, txn)
	rebuilt := inputFromValue(body)

	txn.Commit()

	fresh := New()
	defer fresh.Close()

	if err := fresh.MapSet("document", "lede", rebuilt); err != nil {
		t.Fatalf("MapSet rebuilt body: %v", err)
	}

	dest := h.newDoc(t, 0)
	defer h.destroyDoc(t, dest)

	h.applyUpdateV1(t, dest, fresh.EncodeStateV1())

	if got := h.xmlTextSnapshot(t, dest, "document", "lede"); !jsonEqual(got, want) {
		t.Errorf("yjs reads the rebuilt body differently:\n  got:  %v\n  want: %v", got, want)
	}

	txn = fresh.NewReadTxn()
	defer txn.Commit()

	if _, again := bodyNode(t, fresh, txn); !jsonEqual(textJSON(again), want) {
		t.Errorf("Go reads the rebuilt body differently:\n  got:  %v\n  want: %v", textJSON(again), want)
	}
}

// inputFromValue rebuilds a Value as the Input that creates it: the
// test's stand-in for an agent composing a rich value from what it
// read.
func inputFromValue(v Value) Input {
	switch v.Kind() {
	case KindNull:
		return Null()
	case KindBool:
		return Bool(v.Bool())
	case KindInt:
		return Int(v.Int())
	case KindFloat:
		return Float(v.Float())
	case KindString:
		return String(v.String())
	case KindBytes:
		return Bytes(v.Bytes())
	case KindJSONArray:
		return JSONArray(inputsFromValues(v.JSONArray())...)
	case KindJSONMap:
		return JSONMap(attrsFromValues(v.JSONMap()))
	case KindArray:
		items := make([]Value, 0, v.Array().Len())
		v.Array().ForEach(nil, func(_ int, item Value) bool {
			items = append(items, item)

			return true
		})

		return ArrayValue(inputsFromValues(items)...)
	case KindMap:
		entries := map[string]Value{}

		v.Map().ForEach(nil, func(k string, item Value) bool {
			entries[k] = item

			return true
		})

		return MapValue(attrsFromValues(entries))
	case KindText:
		return TextValue(deltaFromRuns(v.Delta()))
	case KindXMLText:
		return XMLTextValue(attrsFromValues(v.Attributes()), deltaFromRuns(v.Delta()))
	case KindXMLElem:
		return XMLElementValue(v.Tag(), attrsFromValues(v.Attributes()), inputsFromValues(v.Children())...)
	case KindXMLFrag:
		return XMLFragmentValue(inputsFromValues(v.Children())...)
	case KindUndefined, KindDoc, KindWeak:
		panic(fmt.Sprintf("inputFromValue: %s cannot be written", v.Kind()))
	}

	panic(fmt.Sprintf("inputFromValue: unknown kind %s", v.Kind()))
}

func inputsFromValues(vs []Value) []Input {
	out := make([]Input, 0, len(vs))
	for _, v := range vs {
		out = append(out, inputFromValue(v))
	}

	return out
}

func attrsFromValues(m map[string]Value) Attrs {
	out := make(Attrs, len(m))
	for k, v := range m {
		out[k] = inputFromValue(v)
	}

	return out
}

func deltaFromRuns(runs []Run) Delta {
	out := make(Delta, 0, len(runs))

	for _, r := range runs {
		if r.Embed != nil {
			out = append(out, Embed(inputFromValue(*r.Embed), attrsFromValues(r.Attributes)))
		} else {
			out = append(out, Insert(r.Text, attrsFromValues(r.Attributes)))
		}
	}

	return out
}

// TestXMLFragmentWritesMatchYjs: children pushed, inserted and deleted
// on a root fragment and on an element inside it, and attributes set
// and removed on the element, read in yjs as the same fragment yjs
// builds natively.
func TestXMLFragmentWritesMatchYjs(t *testing.T) {
	h := requireHelper(t)

	d := New()
	defer d.Close()

	native := h.newDoc(t, 0)
	defer h.destroyDoc(t, native)

	peer := h.newDoc(t, 0)
	defer h.destroyDoc(t, peer)

	frag := d.XMLFragment("article")

	err := d.Write(func(w *WriteTxn) error {
		frag.PushChild(w, XMLElementValue("article", Attrs{"id": String("a1")},
			XMLElementValue("p", Attrs{"class": String("lead")},
				XMLTextValue(nil, Delta{Insert("Hej ", nil), Insert("världen", Attrs{"bold": Bool(true)})})),
			XMLElementValue("hr", nil)))
		frag.InsertChild(w, 0, XMLTextValue(Attrs{"role": String("note")}, Delta{Insert("★", nil)}))

		return nil
	})
	if err != nil {
		t.Fatalf("build fragment: %v", err)
	}

	article := map[string]any{"elem": map[string]any{
		"tag": "article", "attrs": map[string]any{"id": "a1"},
		"children": []any{
			map[string]any{"elem": map[string]any{
				"tag": "p", "attrs": map[string]any{"class": "lead"},
				"children": []any{map[string]any{"text": xmlTextSpec{"delta": []any{
					map[string]any{"insert": "Hej "},
					map[string]any{"insert": "världen", "attributes": map[string]any{"bold": true}},
				}}}},
			}},
			map[string]any{"elem": map[string]any{"tag": "hr"}},
		},
	}}
	note := map[string]any{"text": xmlTextSpec{
		"attrs": map[string]any{"role": "note"},
		"delta": []any{map[string]any{"insert": "★"}},
	}}

	root := fragmentAt{root: "article"}

	h.xmlFragmentWrite(t, native, root, "insert", map[string]any{"index": 0, "children": []any{article}})
	h.xmlFragmentWrite(t, native, root, "insert", map[string]any{"index": 0, "children": []any{note}})

	expectFragmentsAgree(t, h, d, native, peer, "build")

	// Then edit the article by identity: a child pushed, a child
	// removed, an attribute set and one removed.
	err = d.Write(func(w *WriteTxn) error {
		v, _ := frag.Value(w.ReadTxn())
		art := v.Children()[1].Node()

		art.PushChild(w, XMLElementValue("footer", Attrs{"role": String("contentinfo")}))
		art.DeleteChildren(w, 1, 1)
		art.SetAttribute(w, "lang", String("sv"))
		art.RemoveAttribute(w, "id")
		frag.DeleteChildren(w, 0, 1)

		return nil
	})
	if err != nil {
		t.Fatalf("edit fragment: %v", err)
	}

	art := fragmentAt{"article", []int{1}}

	h.xmlFragmentWrite(t, native, art, "insert", map[string]any{
		"index": 2, "children": []any{map[string]any{"elem": map[string]any{
			"tag": "footer", "attrs": map[string]any{"role": "contentinfo"},
		}}},
	})
	h.xmlFragmentWrite(t, native, art, "delete", map[string]any{"index": 1, "length": 1})
	h.xmlFragmentWrite(t, native, art, "setAttribute", map[string]any{"attr": "lang", "value": "sv"})
	h.xmlFragmentWrite(t, native, art, "removeAttribute", map[string]any{"attr": "id"})
	h.xmlFragmentWrite(t, native, root, "delete", map[string]any{"index": 0, "length": 1})

	expectFragmentsAgree(t, h, d, native, peer, "edit")
}

func expectFragmentsAgree(t *testing.T, h *nodeHelper, d *Doc, native, peer int, step string) {
	t.Helper()

	syncToNode(t, h, d, peer)

	want := h.xmlFragmentSnapshot(t, native, "article")
	if got := h.xmlFragmentSnapshot(t, peer, "article"); !jsonEqual(got, want) {
		t.Fatalf("%s: yjs sees Go's fragment differently from its own:\n  from go: %v\n  native:  %v", step, got, want)
	}

	txn := d.NewReadTxn()
	defer txn.Commit()

	v, _ := d.XMLFragment("article").Value(txn)
	if got := childrenJSON(v.Children()); !jsonEqual(got, want) {
		t.Fatalf("%s: Go reads its own fragment differently from yjs:\n  go:  %v\n  yjs: %v", step, got, want)
	}
}

// TestCreateIfAbsentUnderScope: the read and the conditional create
// share one scope, so a second writer on the same Doc sees the first
// writer's value and leaves it alone, where an unconditional Set would
// replace it and delete everything typed into it.
func TestCreateIfAbsentUnderScope(t *testing.T) {
	d := New()
	defer d.Close()

	createIfAbsent := func(seed string) error {
		return d.Write(func(w *WriteTxn) error {
			r := w.ReadTxn()

			app, ok := d.Map("collab").Get(r, "app")
			if !ok || app.Kind() != KindMap {
				d.Map("collab").Set(w, "app", MapValue(map[string]Input{
					"field": XMLTextValue(nil, Delta{Insert(seed, nil)}),
				}))

				return nil
			}

			if _, exists := app.Map().Get(r, "field"); !exists {
				app.Map().Set(w, "field", XMLTextValue(nil, Delta{Insert(seed, nil)}))
			}

			return nil
		})
	}

	var wg sync.WaitGroup

	for g := 0; g < 8; g++ {
		wg.Add(1)

		go func(g int) {
			defer wg.Done()

			if err := createIfAbsent(fmt.Sprintf("seed-%d", g)); err != nil {
				t.Errorf("writer %d: %v", g, err)
			}
		}(g)
	}

	wg.Wait()

	txn := d.NewReadTxn()

	app, _ := d.Map("collab").Get(txn, "app")
	field, _ := app.Map().Get(txn, "field")
	first := field.Delta()[0].Text
	fieldNode := field.Node()

	txn.Commit()

	if len(first) == 0 {
		t.Fatalf("field is empty after eight creates: %v", textJSON(field))
	}

	// A ninth writer changes nothing, and the node the first writer
	// created is the one that still answers.
	if err := createIfAbsent("seed-late"); err != nil {
		t.Fatalf("late writer: %v", err)
	}

	if again, ok := fieldNode.Value(nil); !ok || again.Delta()[0].Text != first {
		t.Errorf("field after a late writer: ok=%v %v, want %q intact", ok, textJSON(again), first)
	}

	// Writing through the nested map handle the read produced
	// addresses the same map by identity, while the handle's own
	// reads stay the snapshot they were.
	err := d.Write(func(w *WriteTxn) error {
		app.Map().Set(w, "other", String("x"))

		return nil
	})
	if err != nil {
		t.Fatalf("write through nested handle: %v", err)
	}

	if v, ok := app.Map().Get(nil, "other"); ok || v.Kind() != KindUndefined {
		t.Error("snapshot handle read shows a later write")
	}

	txn = d.NewReadTxn()
	defer txn.Commit()

	app, _ = d.Map("collab").Get(txn, "app")
	if v, ok := app.Map().Get(txn, "other"); !ok || v.String() != "x" {
		t.Errorf("write through nested handle did not land: ok=%v %v", ok, v.Kind())
	}
}

// TestWriteRefusals: each way a write can be refused answers with the
// error the design promises, and leaves the document unchanged.
func TestWriteRefusals(t *testing.T) {
	h := requireHelper(t)
	d, native, _ := seedBody(t, h)

	before := d.StateVectorV1()

	unchanged := func(name string) {
		t.Helper()

		if after := d.StateVectorV1(); !bytes.Equal(before, after) {
			t.Errorf("%s changed the document: %x -> %x", name, before, after)
		}
	}

	txn := d.NewReadTxn()
	_, v := bodyNode(t, d, txn)
	heading := v.Delta()[0].Embed.Node()
	paragraph := v.Delta()[1].Embed.Node()

	txn.Commit()

	// yjs deletes the heading; the Node Go holds for it is stale.
	h.xmlTextDelete(t, native, "document", "lede", 0, 1)

	if err := d.ApplyUpdateV1(h.encodeStateV1(t, native, d.StateVectorV1())); err != nil {
		t.Fatalf("apply deletion: %v", err)
	}

	before = d.StateVectorV1()

	err := d.Write(func(w *WriteTxn) error {
		paragraph.Insert(w, 0, "fine ")
		heading.Insert(w, 0, "gone ")

		return nil
	})

	var werr *WriteError
	if !errors.As(err, &werr) || !errors.Is(err, ErrStaleNode) || werr.Index != 1 {
		t.Errorf("stale node: err=%v, want ErrStaleNode at op 1", err)
	}

	unchanged("a stale node")

	err = d.Write(func(w *WriteTxn) error {
		paragraph.Insert(w, 1000, "x")

		return nil
	})
	if !errors.Is(err, ErrOutOfRange) {
		t.Errorf("index past the end: err=%v, want ErrOutOfRange", err)
	}

	unchanged("an index past the end")

	err = d.Write(func(w *WriteTxn) error {
		paragraph.Delete(w, 2, 1000)

		return nil
	})
	if !errors.Is(err, ErrOutOfRange) {
		t.Errorf("length past the end: err=%v, want ErrOutOfRange", err)
	}

	unchanged("a length past the end")

	err = d.Write(func(w *WriteTxn) error {
		paragraph.ApplyDelta(w, Delta{Retain(1000, nil)})

		return nil
	})
	if !errors.Is(err, ErrOutOfRange) {
		t.Errorf("retain past the end: err=%v, want ErrOutOfRange", err)
	}

	unchanged("a retain past the end")

	// A text op on a fragment: a caller bug, so neither sentinel.
	err = d.Write(func(w *WriteTxn) error {
		d.XMLFragment("article").Insert(w, 0, "x")

		return nil
	})
	if !errors.As(err, &werr) || werr.Code != codeInvalidArgument ||
		errors.Is(err, ErrStaleNode) || errors.Is(err, ErrOutOfRange) {
		t.Errorf("text op on a fragment: err=%v, want INVALID_ARGUMENT", err)
	}

	unchanged("a text op on a fragment")

	// Refused when recorded: nothing is sent, including the valid op
	// after it.
	recordTime := []struct {
		name string
		op   func(w *WriteTxn)
		is   error
	}{
		{"shared type in a format attribute", func(w *WriteTxn) {
			paragraph.Format(w, 0, 1, Attrs{"x": MapValue(nil)})
		}, nil},
		{"shared type in a delta format attribute", func(w *WriteTxn) {
			paragraph.ApplyDelta(w, Delta{Insert("x", Attrs{"x": XMLTextValue(nil, nil)})})
		}, nil},
		{"non-XML child", func(w *WriteTxn) {
			d.XMLFragment("article").PushChild(w, String("x"))
		}, nil},
		{"non-XML child inside an element", func(w *WriteTxn) {
			d.XMLFragment("article").PushChild(w, XMLElementValue("p", nil, MapValue(nil)))
		}, nil},
		{"shared type in a JSON map", func(w *WriteTxn) {
			paragraph.SetAttribute(w, "p", JSONMap(map[string]Input{"m": MapValue(nil)}))
		}, nil},
		{"negative index", func(w *WriteTxn) {
			paragraph.Insert(w, -1, "x")
		}, ErrOutOfRange},
		{"negative count", func(w *WriteTxn) {
			paragraph.ApplyDelta(w, Delta{Delete(-1)})
		}, nil},
		{"handle from another Doc", func(w *WriteTxn) {
			other := New()
			defer other.Close()

			other.Map("collab").Set(w, "k", String("v"))
		}, nil},
	}

	for _, c := range recordTime {
		err := d.Write(func(w *WriteTxn) error {
			c.op(w)
			paragraph.Insert(w, 0, "valid")

			return nil
		})

		if !errors.As(err, &werr) || werr.Index != 0 {
			t.Errorf("%s: err=%v, want *WriteError at op 0", c.name, err)
		}

		if c.is != nil && !errors.Is(err, c.is) {
			t.Errorf("%s: err=%v, want %v", c.name, err, c.is)
		}

		unchanged(c.name)
	}

	// An empty scope commits nothing and succeeds; an error from fn
	// discards; a scope written to after Commit panics.
	if err := d.Write(func(*WriteTxn) error { return nil }); err != nil {
		t.Errorf("empty scope: %v", err)
	}

	sentinel := errors.New("caller error")

	err = d.Write(func(w *WriteTxn) error {
		paragraph.Insert(w, 0, "discarded")

		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Errorf("fn error: err=%v, want the caller's error", err)
	}

	unchanged("a discarded scope")

	w := d.NewWriteTxn()
	if err := w.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Error("write through a committed WriteTxn did not panic")
			}
		}()

		paragraph.Insert(w, 0, "late")
	}()

	// The document is still usable and the read view of a scope still
	// commits as a no-op.
	w = d.NewWriteTxn()
	w.ReadTxn().Commit()
	paragraph.Insert(w, 0, "Ny ")

	if err := w.Commit(); err != nil {
		t.Fatalf("Commit after refusals: %v", err)
	}

	txn = d.NewReadTxn()
	defer txn.Commit()

	if got, ok := paragraph.Value(txn); !ok || got.Delta()[0].Text != "Ny Hej " {
		t.Errorf("paragraph after the refusals: ok=%v %v", ok, textJSON(got))
	}
}

// TestWriteEncodingMatchesSpec pins the bytes the Go side produces for
// the rich input tags and for a batch, against docs/abi.md.
func TestWriteEncodingMatchesSpec(t *testing.T) {
	got := encodeInput(XMLTextValue(Attrs{"id": String("b")}, Delta{
		Insert("a", nil),
		Embed(JSONMap(map[string]Input{"k": Bool(true)}), Attrs{"m": Null()}),
		Retain(2, Attrs{"b": Float(1)}),
		Delete(3),
		Insert("", Attrs{"dropped": Bool(true)}),
	}))

	var f lib0.Encoder

	f.WriteBytes([]byte{tagXMLText, refRoot})
	f.WriteVarString("") // rendered string, empty in input
	f.WriteVarUint(0)    // length, zero in input
	f.WriteVarUint(1)    // node attributes
	f.WriteVarString("id")
	f.WriteBytes([]byte{tagString, 1, 'b'})
	f.WriteVarUint(4) // delta ops; the empty insert is dropped
	f.WriteBytes([]byte{opText, 1, 'a', 0})
	f.WriteBytes([]byte{opEmbed, tagJSONMap, 1, 1, 'k', tagBool, 1, 1, 1, 'm', tagNull})
	f.WriteBytes([]byte{opRetain, 2, 1, 1, 'b', tagFloat})
	f.WriteBytes([]byte{0, 0, 0, 0, 0, 0, 0xf0, 0x3f}) // 1.0 little-endian
	f.WriteBytes([]byte{opDelete, 3})

	if !bytes.Equal(got, f.Bytes()) {
		t.Errorf("XMLTextValue encoding:\n  got:  %x\n  want: %x", got, f.Bytes())
	}

	got = encodeInput(XMLElementValue("p", nil, XMLFragmentValue(), TextValue(nil)))
	want := []byte{
		tagXMLElem, refRoot, 0, 1, 'p', 0, 2,
		tagXMLFrag, refRoot, 0,
		tagText, refRoot, 0, 0, 0, 0,
	}

	if !bytes.Equal(got, want) {
		t.Errorf("XMLElementValue encoding:\n  got:  %x\n  want: %x", got, want)
	}

	got = encodeInput(JSONArray(Int(-1), Bytes([]byte{9})))
	want = []byte{
		tagJSONArray, 2,
		tagInt, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		tagBytes, 1, 9,
	}

	if !bytes.Equal(got, want) {
		t.Errorf("JSONArray encoding:\n  got:  %x\n  want: %x", got, want)
	}

	// A batch: one op on a root, one on a ref.
	d := New()
	defer d.Close()

	w := d.NewWriteTxn()
	defer w.Discard()

	d.Map("doc").Set(w, "k", String("v"))

	nested := &Node{doc: d, ref: ref{nested: true, client: 300, clock: 2}}
	nested.Delete(w, 1, 2)

	want = []byte{
		wopMapSet, targetRoot, byte(rootMap), 3, 'd', 'o', 'c', 1, 'k', tagString, 1, 'v',
		wopTextDelete, targetRef, 0xac, 0x02, 2, 1, 2,
	}

	if got := w.ops.Bytes(); !bytes.Equal(got, want) || w.n != 2 {
		t.Errorf("batch encoding (%d ops):\n  got:  %x\n  want: %x", w.n, got, want)
	}
}

// TestNoTransactionReadsQueueBehindCommit: a read that takes no
// transaction on another goroutine - Array.Len here - during a scope's
// Commit reaches the instance only after the scope releases, never
// beside the batch being applied. The reader reads a root the scope
// never touches, so every scope's view is a cache miss for it and the
// read has to go to the instance; under -race this is the check that
// the instance is entered by one goroutine at a time.
func TestNoTransactionReadsQueueBehindCommit(t *testing.T) {
	d := New()
	defer d.Close()

	if err := d.ArrayPushString("other", "seed"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	stop := make(chan struct{})

	var wg sync.WaitGroup

	wg.Add(1)

	go func() {
		defer wg.Done()

		for {
			select {
			case <-stop:
				return
			default:
			}

			if n := d.Array("other").Len(); n != 1 {
				t.Errorf("Len = %d, want the seed alone", n)

				return
			}
		}
	}()

	const scopes = 500

	for i := 0; i < scopes; i++ {
		err := d.Write(func(w *WriteTxn) error {
			d.Array("items").Push(w, String("x"))

			return nil
		})
		if err != nil {
			t.Fatalf("scope %d: %v", i, err)
		}
	}

	close(stop)
	wg.Wait()

	if got := d.Array("items").Len(); got != scopes {
		t.Errorf("Len = %d, want %d", got, scopes)
	}
}

// TestRemovalEarlierInScopeIsStale: a node that an earlier op of the
// same scope takes out of the document - the value of a key the scope
// re-sets or deletes, an embed inside a range it deletes, anything
// nested under either - is ErrStaleNode for a later op, and the scope
// changes nothing. The refs a scope writes through resolve against the
// document as it was when the scope opened, so this is the case a
// peer's deletion cannot cover. The order the ops are recorded in
// decides: writing into the node and then replacing its key is applied.
func TestRemovalEarlierInScopeIsStale(t *testing.T) {
	h := requireHelper(t)
	d, _, peer := seedBody(t, h)

	before := d.StateVectorV1()

	txn := d.NewReadTxn()
	body, v := bodyNode(t, d, txn)
	heading := v.Delta()[0].Embed.Node()
	paragraph := v.Delta()[1].Embed.Node()
	link := v.Delta()[1].Embed.Delta()[1].Embed.Node()

	txn.Commit()

	lede := d.Map("document")

	cases := []struct {
		name string
		op   func(w *WriteTxn)
	}{
		{"replace the key, then write into its old value", func(w *WriteTxn) {
			lede.Set(w, "lede", String("plain"))
			heading.Insert(w, 0, "x")
		}},
		{"delete the key, then delete from its old value", func(w *WriteTxn) {
			lede.Delete(w, "lede")
			heading.Delete(w, 0, 3)
		}},
		{"delete the embed, then write into it", func(w *WriteTxn) {
			body.Delete(w, 1, 1)
			paragraph.SetAttribute(w, "id", String("x"))
		}},
		{"delete the embed, then write into a node nested in it", func(w *WriteTxn) {
			body.Delete(w, 1, 1)
			link.Insert(w, 0, "x")
		}},
		{"delete through a delta, then write into the embed", func(w *WriteTxn) {
			body.ApplyDelta(w, Delta{Retain(1, nil), Delete(1)})
			paragraph.Insert(w, 0, "x")
		}},
	}

	for _, c := range cases {
		err := d.Write(func(w *WriteTxn) error {
			c.op(w)

			return nil
		})

		var werr *WriteError
		if !errors.As(err, &werr) || !errors.Is(err, ErrStaleNode) || werr.Index != 1 {
			t.Errorf("%s: err=%v, want ErrStaleNode at op 1", c.name, err)
		}

		// The Doc is alive and unchanged.
		if after := d.StateVectorV1(); !bytes.Equal(before, after) {
			t.Errorf("%s changed the document: %x -> %x", c.name, before, after)
		}
	}

	err := d.Write(func(w *WriteTxn) error {
		heading.Insert(w, 0, "x")
		lede.Set(w, "lede", String("plain"))

		return nil
	})
	if err != nil {
		t.Fatalf("write then replace: %v", err)
	}

	syncToNode(t, h, d, peer)

	if got := h.snapshotMap(t, peer, "document")["lede"]; got != "plain" {
		t.Errorf("peer reads lede = %v, want the replacement string", got)
	}

	txn = d.NewReadTxn()
	defer txn.Commit()

	if got, ok := lede.Get(txn, "lede"); !ok || got.String() != "plain" {
		t.Errorf("Go reads lede = %v %v, want the replacement string", got.Kind(), got.String())
	}

	if _, ok := heading.Value(txn); ok {
		t.Error("the heading still reads after its key was replaced")
	}
}
