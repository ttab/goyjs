package goyjs

import "testing"

// TestRichStringText verifies that a YText nested in a map is readable as
// its plain string via Value.RichString — the accessor the named-doc walk
// relies on to render rich types best-effort instead of failing.
func TestRichStringText(t *testing.T) {
	h := requireHelper(t)

	src := h.newDoc(t, 0)
	defer h.destroyDoc(t, src)

	h.mapSetString(t, src, "document", "title", "a title")
	h.mapSetText(t, src, "document", "body", "hello rich")

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.ApplyUpdateV2(h.encodeStateV2(t, src, nil)); err != nil {
		t.Fatalf("ApplyUpdateV2: %v", err)
	}

	root := goDoc.Map("document")
	if root == nil {
		t.Fatal("document root is nil")
	}

	txn := goDoc.NewReadTxn()
	defer txn.Commit()

	body, ok := root.Get(txn, "body")
	if !ok {
		t.Fatal("body key missing")
	}

	if body.Kind() != KindText {
		t.Fatalf("body kind = %s, want %s", body.Kind(), KindText)
	}

	got, ok := body.RichString()
	if !ok {
		t.Fatal("RichString reported no string form for KindText")
	}

	if got != "hello rich" {
		t.Errorf("RichString = %q, want %q", got, "hello rich")
	}

	// A non-rich value reports no string form.
	title, _ := root.Get(txn, "title")
	if _, ok := title.RichString(); ok {
		t.Error("RichString reported a string form for KindString; want false")
	}
}

// TestRichStringRenderingsMatchYjs pins the rendered strings the
// materialisation and named-document walks consume against yjs's
// toString() for the same nodes: a YXmlText with formatted runs
// renders its formatting as tags, and a YXmlElement renders as XML
// with its attribute and children. The comparison stays within what
// the two implementations render alike: a text without embedded
// nodes, and an element with one attribute.
func TestRichStringRenderingsMatchYjs(t *testing.T) {
	h := requireHelper(t)

	src := h.newDoc(t, 0)
	defer h.destroyDoc(t, src)

	h.xmlTextSet(t, src, "document", "lead", xmlTextSpec{
		"attrs": map[string]any{"id": "l1"},
		"delta": []any{
			map[string]any{"insert": "Hej "},
			map[string]any{"insert": "världen", "attributes": map[string]any{"bold": true}},
			map[string]any{"insert": "!", "attributes": map[string]any{"link": map[string]any{"href": "/x"}}},
		},
	})
	h.xmlFragmentSet(t, src, "frag", []any{
		map[string]any{"elem": map[string]any{
			"tag": "p", "attrs": map[string]any{"id": "p1"},
			"children": []any{
				map[string]any{"text": xmlTextSpec{"delta": []any{map[string]any{"insert": "Räksmörgås"}}}},
			},
		}},
	})

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.ApplyUpdateV1(h.encodeStateV1(t, src, nil)); err != nil {
		t.Fatalf("ApplyUpdateV1: %v", err)
	}

	txn := goDoc.NewReadTxn()
	defer txn.Commit()

	lead, ok := goDoc.Map("document").Get(txn, "lead")
	if !ok || lead.Kind() != KindXMLText {
		t.Fatalf("lead: ok=%v kind=%s, want xml_text", ok, lead.Kind())
	}

	want := h.xmlTextString(t, src, "document", "lead")

	got, ok := lead.RichString()
	if !ok || got != want {
		t.Errorf("xml_text RichString = %q, %v; want yjs toString %q", got, ok, want)
	}

	if got != `Hej <bold>världen</bold><link href="/x">!</link>` {
		t.Errorf("xml_text RichString = %q, want the tagged rendering", got)
	}

	frag, ok := goDoc.XMLFragment("frag").Value(txn)
	if !ok || len(frag.Children()) != 1 {
		t.Fatalf("frag: ok=%v children=%d", ok, len(frag.Children()))
	}

	snap := h.xmlFragmentSnapshot(t, src, "frag")
	wantElem := snap[0].(map[string]any)["elem"].(map[string]any)["string"].(string)

	elem := frag.Children()[0]

	gotElem, ok := elem.RichString()
	if !ok || gotElem != wantElem {
		t.Errorf("xml_elem RichString = %q, %v; want yjs toString %q", gotElem, ok, wantElem)
	}

	if gotElem != `<p id="p1">Räksmörgås</p>` {
		t.Errorf("xml_elem RichString = %q, want the XML rendering", gotElem)
	}
}
