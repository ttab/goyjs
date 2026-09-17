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
		t.Fatalf("body kind = %d, want KindText (%d)", body.Kind(), KindText)
	}

	got, ok := body.RichString(txn)
	if !ok {
		t.Fatal("RichString reported no string form for KindText")
	}

	if got != "hello rich" {
		t.Errorf("RichString = %q, want %q", got, "hello rich")
	}

	// A non-rich value reports no string form.
	title, _ := root.Get(txn, "title")
	if _, ok := title.RichString(txn); ok {
		t.Error("RichString reported a string form for KindString; want false")
	}
}
