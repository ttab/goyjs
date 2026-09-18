package goyjs

import (
	"fmt"
	"testing"
)

// The rich read surface against the reference yjs. Every case builds
// a document in the Node helper, syncs it into a Go Doc and compares
// what the Go accessors report with what yjs reports for the same
// document, rendered to the one JSON shape the helper's
// snapshotXmlText produces, so a mismatch in delta packing, attribute
// values or UTF-16 lengths shows up as a structural diff.

// textJSON renders a KindText or KindXMLText Value the way the helper
// renders a Y.XmlText: getAttributes, length and toDelta.
func textJSON(v Value) map[string]any {
	return map[string]any{
		"attrs":  attrsJSON(v.Attributes()),
		"length": v.Len(),
		"delta":  deltaJSON(v.Delta()),
	}
}

func deltaJSON(runs []Run) []any {
	out := make([]any, 0, len(runs))

	for _, r := range runs {
		op := map[string]any{}

		switch {
		case r.Embed == nil:
			op["insert"] = r.Text
		case r.Embed.Kind() == KindXMLText:
			op["insert"] = map[string]any{"xmltext": textJSON(*r.Embed)}
		default:
			op["insert"] = map[string]any{"embed": valueJSON(*r.Embed)}
		}

		if len(r.Attributes) > 0 {
			op["attributes"] = attrsJSON(r.Attributes)
		}

		out = append(out, op)
	}

	return out
}

func attrsJSON(m map[string]Value) map[string]any {
	out := make(map[string]any, len(m))

	for k, v := range m {
		out[k] = valueJSON(v)
	}

	return out
}

// valueJSON renders a JSON-kind Value as the value encoding/json
// would decode from the helper's reply.
func valueJSON(v Value) any {
	switch v.Kind() {
	case KindNull:
		return nil
	case KindBool:
		return v.Bool()
	case KindInt:
		return v.Int()
	case KindFloat:
		return v.Float()
	case KindString:
		return v.String()
	case KindJSONArray:
		items := make([]any, 0, len(v.JSONArray()))
		for _, item := range v.JSONArray() {
			items = append(items, valueJSON(item))
		}

		return items
	case KindJSONMap:
		return attrsJSON(v.JSONMap())
	case KindUndefined, KindBytes, KindArray, KindMap, KindText,
		KindXMLElem, KindXMLText, KindXMLFrag, KindDoc, KindWeak:
		return fmt.Sprintf("<%s>", v.Kind())
	}

	return fmt.Sprintf("<%s>", v.Kind())
}

// childrenJSON renders Children, or the items of an array, the way
// the helper's snapshotRichItem renders them.
func childrenJSON(children []Value) []any {
	out := make([]any, 0, len(children))

	for _, c := range children {
		switch c.Kind() {
		case KindXMLText:
			out = append(out, map[string]any{"text": textJSON(c)})
		case KindText:
			out = append(out, map[string]any{"ytext": textJSON(c)})
		case KindXMLElem:
			s, _ := c.RichString()
			out = append(out, map[string]any{"elem": map[string]any{
				"tag":      c.Tag(),
				"attrs":    attrsJSON(c.Attributes()),
				"string":   s,
				"children": childrenJSON(c.Children()),
			}})
		case KindNull, KindBool, KindInt, KindFloat, KindString,
			KindJSONArray, KindJSONMap:
			out = append(out, valueJSON(c))
		case KindUndefined, KindBytes, KindArray, KindMap, KindXMLFrag,
			KindDoc, KindWeak:
			out = append(out, fmt.Sprintf("<%s>", c.Kind()))
		}
	}

	return out
}

// syncToGo loads a helper document's whole state into a fresh Go Doc.
func syncToGo(t *testing.T, h *nodeHelper, nodeDoc int) *Doc {
	t.Helper()

	d := New()

	if err := d.ApplyUpdateV1(h.encodeStateV1(t, nodeDoc, nil)); err != nil {
		d.Close()
		t.Fatalf("ApplyUpdateV1: %v", err)
	}

	return d
}

// bodySpec is the shape a Slate editor stores through slate-yjs, and
// the shape the Elephant collaborative editing backend's frontend
// reads with toDelta(): a Y.XmlText whose delta is a sequence of
// embedded Y.XmlText blocks, each carrying its properties as node
// attributes and its text as runs with marks, with an inline embedded
// node inside one block. The text is chosen so that every UTF-16
// subtlety is present: Swedish letters (one unit each), a BMP symbol
// and a flag emoji (two surrogate pairs, four units).
var bodySpec = xmlTextSpec{
	"delta": []any{
		map[string]any{"insert": map[string]any{"xmltext": xmlTextSpec{
			"attrs": map[string]any{
				"type": "core/heading-1", "id": "b1", "class": "block",
				"properties": map[string]any{"level": 1},
			},
			"delta": []any{
				map[string]any{"insert": "Räksmörgås "},
				map[string]any{"insert": "★ fet", "attributes": map[string]any{"bold": true}},
			},
		}}},
		map[string]any{"insert": map[string]any{"xmltext": xmlTextSpec{
			"attrs": map[string]any{"type": "core/text", "id": "b2", "class": "block"},
			"delta": []any{
				map[string]any{"insert": "Hej "},
				map[string]any{"insert": map[string]any{"xmltext": xmlTextSpec{
					"attrs": map[string]any{
						"type": "core/link", "id": "i1", "class": "inline",
						"properties": map[string]any{"url": "https://example.com/länk"},
					},
					"delta": []any{map[string]any{"insert": "länk"}},
				}}},
				map[string]any{"insert": " 🇸🇪 slut", "attributes": map[string]any{"italic": true, "size": 2}},
			},
		}}},
		map[string]any{
			"insert":     map[string]any{"embed": map[string]any{"kind": "image", "n": 3}},
			"attributes": map[string]any{"mark": "x"},
		},
	},
}

// TestXMLTextDeltaMatchesYjs: the delta, attributes and length Go
// reads for the frontend's body shape equal what yjs's toDelta(),
// getAttributes() and length report for the same Y.XmlText, block by
// block and embed by embed.
func TestXMLTextDeltaMatchesYjs(t *testing.T) {
	h := requireHelper(t)

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	h.xmlTextSet(t, nodeDoc, "collab", "body", bodySpec)

	d := syncToGo(t, h, nodeDoc)
	defer d.Close()

	txn := d.NewReadTxn()
	defer txn.Commit()

	body, ok := d.Map("collab").Get(txn, "body")
	if !ok || body.Kind() != KindXMLText {
		t.Fatalf("body: ok=%v kind=%s, want xml_text", ok, body.Kind())
	}

	want := h.xmlTextSnapshot(t, nodeDoc, "collab", "body")

	got := textJSON(body)
	if !jsonEqual(got, want) {
		t.Fatalf("delta mismatch:\n  go:  %v\n  yjs: %v", got, want)
	}

	// The same facts, stated directly: three ops at the top, so the
	// text is three units long; the blocks measure in UTF-16.
	if body.Len() != 3 {
		t.Errorf("body Len = %d, want 3", body.Len())
	}

	runs := body.Delta()
	if len(runs) != 3 {
		t.Fatalf("body has %d runs, want 3", len(runs))
	}

	heading := runs[0].Embed
	if heading == nil || heading.Kind() != KindXMLText {
		t.Fatalf("run 0 is not an embedded xml_text: %+v", runs[0])
	}

	if id, _ := heading.Attribute("id"); id.String() != "b1" {
		t.Errorf("heading id = %q, want b1", id.String())
	}

	if props, _ := heading.Attribute("properties"); props.Kind() != KindJSONMap ||
		props.JSONMap()["level"].Float() != 1 {
		t.Errorf("heading properties = %s %v, want json_map{level: 1}", props.Kind(), props.JSONMap())
	}

	if want := UTF16Len("Räksmörgås ★ fet"); heading.Len() != want {
		t.Errorf("heading Len = %d, want %d", heading.Len(), want)
	}

	if hr := heading.Delta(); len(hr) != 2 || hr[1].Text != "★ fet" || !hr[1].Attributes["bold"].Bool() {
		t.Errorf("heading runs = %+v, want plain run then bold \"★ fet\"", hr)
	}

	paragraph := runs[1].Embed
	if want := UTF16Len("Hej ") + 1 + UTF16Len(" 🇸🇪 slut"); paragraph.Len() != want {
		t.Errorf("paragraph Len = %d, want %d", paragraph.Len(), want)
	}

	if runs[2].Embed.Kind() != KindJSONMap || runs[2].Attributes["mark"].String() != "x" {
		t.Errorf("run 2 = %+v, want a json_map embed with mark=x", runs[2])
	}
}

// TestNodeReadsByIdentity: a Node obtained from an embedded value
// addresses the block by the ID of the item holding it, so it reads
// the block's current content under a later transaction after peers
// have edited around it, and reports the block gone once yjs deletes
// it.
func TestNodeReadsByIdentity(t *testing.T) {
	h := requireHelper(t)

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	h.xmlTextSet(t, nodeDoc, "collab", "body", bodySpec)

	d := syncToGo(t, h, nodeDoc)
	defer d.Close()

	txn := d.NewReadTxn()

	body, _ := d.Map("collab").Get(txn, "body")
	runs := body.Delta()
	heading := runs[0].Embed.Node()
	paragraph := runs[1].Embed.Node()

	if heading == nil || paragraph == nil {
		t.Fatal("Node() returned nil for an embedded xml_text")
	}

	// Reading through the handle under the same transaction gives the
	// same content the embed carried.
	again, ok := paragraph.Value(txn)
	if !ok || !jsonEqual(textJSON(again), textJSON(*runs[1].Embed)) {
		t.Fatalf("Node.Value under the same txn: ok=%v, %v", ok, textJSON(again))
	}

	txn.Commit()

	// yjs edits the paragraph and deletes the heading in front of it.
	h.xmlTextInsert(t, nodeDoc, "collab", "body", 1, 0, "Nytt: ")
	h.xmlTextDelete(t, nodeDoc, "collab", "body", 0, 1)

	if err := d.ApplyUpdateV1(h.encodeStateV1(t, nodeDoc, d.StateVectorV1())); err != nil {
		t.Fatalf("apply edits: %v", err)
	}

	txn = d.NewReadTxn()
	defer txn.Commit()

	got, ok := paragraph.Value(txn)
	if !ok {
		t.Fatal("paragraph reported gone after a peer edited it")
	}

	first := h.xmlTextSnapshot(t, nodeDoc, "collab", "body")["delta"].([]any)[0].(map[string]any)
	want := first["insert"].(map[string]any)["xmltext"]

	if !jsonEqual(textJSON(got), want) {
		t.Errorf("paragraph after edit:\n  go:  %v\n  yjs: %v", textJSON(got), want)
	}

	if got.Delta()[0].Text != "Nytt: Hej " {
		t.Errorf("paragraph first run = %q, want %q", got.Delta()[0].Text, "Nytt: Hej ")
	}

	if v, ok := heading.Value(txn); ok {
		t.Errorf("deleted heading still reads: %v", textJSON(v))
	}

	// A handle read without a transaction resolves the same way.
	if _, ok := heading.Value(nil); ok {
		t.Error("deleted heading reads through a transaction of its own")
	}

	if v, ok := paragraph.Value(nil); !ok || v.Len() != got.Len() {
		t.Errorf("paragraph without txn: ok=%v len=%d, want %d", ok, v.Len(), got.Len())
	}
}

// TestRootTextMatchesYjs: a root Y.Text with non-ASCII content reads
// through Doc.Text with the delta, length and rendering yjs reports,
// and the root value's Node names the root.
func TestRootTextMatchesYjs(t *testing.T) {
	h := requireHelper(t)

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	h.textInsert(t, nodeDoc, "lead", 0, "Räksmörgås")
	h.textInsert(t, nodeDoc, "lead", 4, "🇸🇪")

	d := syncToGo(t, h, nodeDoc)
	defer d.Close()

	txn := d.NewReadTxn()
	defer txn.Commit()

	v, ok := d.Text("lead").Value(txn)
	if !ok || v.Kind() != KindText {
		t.Fatalf("root text: ok=%v kind=%s", ok, v.Kind())
	}

	if want := h.textSnapshot(t, nodeDoc, "lead"); !jsonEqual(textJSON(v), want) {
		t.Errorf("root text:\n  go:  %v\n  yjs: %v", textJSON(v), want)
	}

	if s, _ := v.RichString(); s != h.snapshotText(t, nodeDoc, "lead") {
		t.Errorf("RichString = %q, want yjs toString %q", s, h.snapshotText(t, nodeDoc, "lead"))
	}

	if v.Len() != UTF16Len("Räks🇸🇪mörgås") || v.Len() != 14 {
		t.Errorf("Len = %d, want 14", v.Len())
	}

	viaNode, ok := v.Node().Value(txn)
	if !ok || !jsonEqual(textJSON(viaNode), textJSON(v)) {
		t.Errorf("root Node re-read: ok=%v %v", ok, textJSON(viaNode))
	}
}

// TestXMLFragmentMatchesYjs: a root Y.XmlFragment reads through
// Doc.XMLFragment as tag, attributes and children, recursively, equal
// to what yjs reports, and each element's RichString is yjs's
// toString() for it.
func TestXMLFragmentMatchesYjs(t *testing.T) {
	h := requireHelper(t)

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	// One attribute per element: yjs sorts attributes in toString and
	// yrs renders them in map order, so a rendering with several is
	// not comparable, while the attribute map itself is.
	h.xmlFragmentSet(t, nodeDoc, "frag", []any{
		map[string]any{"elem": map[string]any{
			"tag": "article", "attrs": map[string]any{"id": "a1"},
			"children": []any{
				map[string]any{"elem": map[string]any{
					"tag": "p", "attrs": map[string]any{"class": "lead"},
					"children": []any{
						map[string]any{"text": xmlTextSpec{"delta": []any{
							map[string]any{"insert": "Hej "},
							map[string]any{"insert": "världen", "attributes": map[string]any{"bold": true}},
						}}},
					},
				}},
				map[string]any{"elem": map[string]any{"tag": "hr"}},
			},
		}},
		map[string]any{"text": xmlTextSpec{
			"attrs": map[string]any{"role": "note"},
			"delta": []any{map[string]any{"insert": "★"}},
		}},
	})

	d := syncToGo(t, h, nodeDoc)
	defer d.Close()

	txn := d.NewReadTxn()
	defer txn.Commit()

	frag, ok := d.XMLFragment("frag").Value(txn)
	if !ok || frag.Kind() != KindXMLFrag {
		t.Fatalf("root fragment: ok=%v kind=%s", ok, frag.Kind())
	}

	want := h.xmlFragmentSnapshot(t, nodeDoc, "frag")

	got := childrenJSON(frag.Children())
	if !jsonEqual(got, want) {
		t.Fatalf("fragment:\n  go:  %v\n  yjs: %v", got, want)
	}

	article := frag.Children()[0]
	if article.Tag() != "article" || len(article.Children()) != 2 {
		t.Errorf("article: tag=%q children=%d", article.Tag(), len(article.Children()))
	}

	if id, ok := article.Attribute("id"); !ok || id.String() != "a1" {
		t.Errorf("article id = %q, %v; want a1", id.String(), ok)
	}

	lead := article.Children()[0]
	if s, _ := lead.RichString(); s != `<p class="lead">Hej <bold>världen</bold></p>` {
		t.Errorf("lead RichString = %q", s)
	}

	if _, ok := frag.RichString(); ok {
		t.Error("KindXMLFrag reported a rendering")
	}

	if frag.Attributes() != nil || frag.Delta() != nil || frag.Len() != 0 || frag.Tag() != "" {
		t.Error("KindXMLFrag answered accessors of other kinds")
	}

	// The element's Node re-reads it by identity.
	again, ok := lead.Node().Value(txn)
	if !ok || !jsonEqual(childrenJSON([]Value{again}), childrenJSON([]Value{lead})) {
		t.Errorf("element Node re-read: ok=%v", ok)
	}
}

// TestUTF16Len pins the unit every index in the package counts.
func TestUTF16Len(t *testing.T) {
	cases := map[string]int{
		"":           0,
		"abc":        3,
		"Räksmörgås": 10,
		"★":          1,
		"😀":          2,
		"🇸🇪":         4,
		"a😀b":        4,
	}

	for s, want := range cases {
		if got := UTF16Len(s); got != want {
			t.Errorf("UTF16Len(%q) = %d, want %d", s, got, want)
		}
	}
}
