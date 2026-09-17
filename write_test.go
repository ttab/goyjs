package goyjs

import "testing"

// TestGoWritesConvergeOnNode is the write-path conformance test: the
// Input encoding the Go side produces is decoded by the module into
// nested YMap and YArray, and a real yjs Doc applying the resulting
// update sees the same structure it would from its own Y.Map and
// Y.Array. Until this test the write path was proven only Go-to-Go.
func TestGoWritesConvergeOnNode(t *testing.T) {
	h := requireHelper(t)

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.MapSetString("doc", "title", "written in Go"); err != nil {
		t.Fatalf("MapSetString: %v", err)
	}

	err := goDoc.MapSet("doc", "data", MapValue(map[string]Input{
		"slug": String("go-slug"),
		"tags": ArrayValue(String("a"), String("b")),
		"nested": MapValue(map[string]Input{
			"deep": String("value"),
			"list": ArrayValue(MapValue(map[string]Input{"x": String("1")})),
		}),
	}))
	if err != nil {
		t.Fatalf("MapSet: %v", err)
	}

	if err := goDoc.ArrayPushString("items", "first"); err != nil {
		t.Fatalf("ArrayPushString: %v", err)
	}

	err = goDoc.ArrayPush("items", MapValue(map[string]Input{
		"type": String("core/text"),
		"data": MapValue(map[string]Input{"text": String("Para")}),
	}))
	if err != nil {
		t.Fatalf("ArrayPush: %v", err)
	}

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	h.applyUpdateV1(t, nodeDoc, goDoc.EncodeStateV1())

	wantMap := map[string]any{
		"title": "written in Go",
		"data": map[string]any{
			"slug": "go-slug",
			"tags": []any{"a", "b"},
			"nested": map[string]any{
				"deep": "value",
				"list": []any{map[string]any{"x": "1"}},
			},
		},
	}

	if got := h.snapshotMap(t, nodeDoc, "doc"); !jsonEqual(got, wantMap) {
		t.Errorf("node map:\n  got:  %v\n  want: %v", got, wantMap)
	}

	wantArr := []any{
		"first",
		map[string]any{"type": "core/text", "data": map[string]any{"text": "Para"}},
	}

	if got := h.snapshotArray(t, nodeDoc, "items"); !jsonEqual(got, wantArr) {
		t.Errorf("node array:\n  got:  %v\n  want: %v", got, wantArr)
	}

	// The same structure through the Go walk: nested Inputs became
	// shared types, not JSON values.
	txn := goDoc.NewReadTxn()
	defer txn.Commit()

	data, ok := goDoc.Map("doc").Get(txn, "data")
	if !ok || data.Kind() != KindMap {
		t.Fatalf("data: ok=%v kind=%d, want KindMap", ok, data.Kind())
	}

	tags, _ := data.Map().Get(txn, "tags")
	if tags.Kind() != KindArray || tags.Array().Len() != 2 {
		t.Errorf("tags: kind=%d len=%d, want KindArray of 2", tags.Kind(), tags.Array().Len())
	}
}

// TestMapDeleteConvergesOnNode: a delete on the Go side removes the
// key on the Node side, and deleting what is not there is a no-op.
func TestMapDeleteConvergesOnNode(t *testing.T) {
	h := requireHelper(t)

	goDoc := New()
	defer goDoc.Close()

	for _, k := range []string{"keep", "drop"} {
		if err := goDoc.MapSetString("doc", k, k); err != nil {
			t.Fatalf("MapSetString: %v", err)
		}
	}

	if err := goDoc.MapDelete("doc", "drop"); err != nil {
		t.Fatalf("MapDelete: %v", err)
	}

	if err := goDoc.MapDelete("doc", "never-there"); err != nil {
		t.Errorf("MapDelete of a missing key: %v", err)
	}

	if err := goDoc.MapDelete("no-such-root", "x"); err != nil {
		t.Errorf("MapDelete on an absent root: %v", err)
	}

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	h.applyUpdateV1(t, nodeDoc, goDoc.EncodeStateV1())

	want := map[string]any{"keep": "keep"}
	if got := h.snapshotMap(t, nodeDoc, "doc"); !jsonEqual(got, want) {
		t.Errorf("node map after delete: got %v, want %v", got, want)
	}
}

// TestNodeScalarsReachGo checks the scalar tags the helper can
// produce: JSON numbers arrive as KindFloat (yjs has one number type),
// booleans as KindBool, null as KindNull.
func TestNodeScalarsReachGo(t *testing.T) {
	h := requireHelper(t)

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	h.mapSetJSON(t, nodeDoc, "scalars", "n", 42)
	h.mapSetJSON(t, nodeDoc, "scalars", "f", 2.5)
	h.mapSetJSON(t, nodeDoc, "scalars", "t", true)
	h.mapSetJSON(t, nodeDoc, "scalars", "z", nil)

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.ApplyUpdateV1(h.encodeStateV1(t, nodeDoc, nil)); err != nil {
		t.Fatalf("ApplyUpdateV1: %v", err)
	}

	txn := goDoc.NewReadTxn()
	defer txn.Commit()

	root := goDoc.Map("scalars")

	n, _ := root.Get(txn, "n")
	if n.Kind() != KindFloat || n.Float() != 42 {
		t.Errorf("n: kind=%d float=%v, want KindFloat 42", n.Kind(), n.Float())
	}

	f, _ := root.Get(txn, "f")
	if f.Kind() != KindFloat || f.Float() != 2.5 {
		t.Errorf("f: kind=%d float=%v, want KindFloat 2.5", f.Kind(), f.Float())
	}

	b, _ := root.Get(txn, "t")
	if b.Kind() != KindBool || !b.Bool() {
		t.Errorf("t: kind=%d bool=%v, want KindBool true", b.Kind(), b.Bool())
	}

	z, _ := root.Get(txn, "z")
	if z.Kind() != KindNull {
		t.Errorf("z: kind=%d, want KindNull", z.Kind())
	}
}
