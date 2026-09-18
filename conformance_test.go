package goyjs

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	h, err := startHelper()
	if err != nil {
		fmt.Fprintf(os.Stderr, "skip conformance suite: %v\n", err)
		os.Exit(m.Run())
	}

	helper = h
	code := m.Run()

	helper.stop()
	os.Exit(code)
}

// requireHelper is called by every conformance test; it skips the test
// (rather than failing) when the Node helper could not start, so that
// `go test` without `make node-deps` still runs the tests that need no
// helper.
func requireHelper(t *testing.T) *nodeHelper {
	t.Helper()

	if helper == nil {
		t.Skip("node helper unavailable; run `make node-deps` to enable")
	}

	return helper
}

// TestNodeToGoMap verifies that a map mutation made on the Node side
// becomes visible on the Go side after exchanging an update + state
// vector pair.
func TestNodeToGoMap(t *testing.T) {
	h := requireHelper(t)

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	h.mapSetString(t, nodeDoc, "root", "title", "hello yjs")
	h.mapSetString(t, nodeDoc, "root", "language", "sv")

	goDoc := New()
	defer goDoc.Close()

	update := h.encodeStateV1(t, nodeDoc, goDoc.StateVectorV1())
	if err := goDoc.ApplyUpdateV1(update); err != nil {
		t.Fatalf("ApplyUpdateV1: %v", err)
	}

	rootMap := goDoc.Map("root")

	txn := goDoc.NewReadTxn()
	defer txn.Commit()

	got := map[string]string{}

	rootMap.ForEach(txn, func(key string, v Value) bool {
		if v.Kind() != KindString {
			t.Errorf("key %q: kind = %v, want String", key, v.Kind())

			return true
		}

		got[key] = v.String()

		return true
	})

	want := map[string]string{"title": "hello yjs", "language": "sv"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("root[%q] = %q, want %q", k, got[k], v)
		}
	}
}

// TestNodeToGoNestedStructure exercises the materialization-relevant
// subset of the tree walk: nested YMap and YArray with string scalars.
func TestNodeToGoNestedStructure(t *testing.T) {
	h := requireHelper(t)

	nodeDoc := h.newDoc(t, 0)
	defer h.destroyDoc(t, nodeDoc)

	// Shape mirrors the NewsDoc-translatable subset: top-level fields,
	// a `data` map of strings, and a `content` array of nested blocks.
	h.mapSetString(t, nodeDoc, "doc", "uuid", "00000000-0000-0000-0000-000000000001")
	h.mapSetString(t, nodeDoc, "doc", "type", "core/article")
	h.mapSetJSON(t, nodeDoc, "doc", "data", map[string]any{
		"slug":     "test-article",
		"headline": "Headline",
	})
	h.mapSetJSON(t, nodeDoc, "doc", "content", []any{
		map[string]any{"type": "core/text", "data": map[string]any{"text": "Para 1"}},
		map[string]any{"type": "core/text", "data": map[string]any{"text": "Para 2"}},
	})

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.ApplyUpdateV1(h.encodeStateV1(t, nodeDoc, goDoc.StateVectorV1())); err != nil {
		t.Fatalf("ApplyUpdateV1: %v", err)
	}

	root := goDoc.Map("doc")

	txn := goDoc.NewReadTxn()
	defer txn.Commit()

	if root.Len(txn) != 4 {
		t.Errorf("doc map length = %d, want 4", root.Len(txn))
	}

	uuid, ok := root.Get(txn, "uuid")
	if !ok || uuid.Kind() != KindString || uuid.String() != "00000000-0000-0000-0000-000000000001" {
		t.Errorf("uuid: ok=%v kind=%v val=%q", ok, uuid.Kind(), uuid.String())
	}

	data, ok := root.Get(txn, "data")
	if !ok || data.Kind() != KindMap {
		t.Fatalf("data: ok=%v kind=%v, want KindMap", ok, data.Kind())
	}

	slug, _ := data.Map().Get(txn, "slug")
	if slug.String() != "test-article" {
		t.Errorf("data.slug = %q, want test-article", slug.String())
	}

	content, ok := root.Get(txn, "content")
	if !ok || content.Kind() != KindArray {
		t.Fatalf("content: ok=%v kind=%v, want KindArray", ok, content.Kind())
	}

	arr := content.Array()
	if arr.Len() != 2 {
		t.Fatalf("content len = %d, want 2", arr.Len())
	}

	first, _ := arr.Get(txn, 0)
	if first.Kind() != KindMap {
		t.Fatalf("content[0] kind = %v, want KindMap", first.Kind())
	}

	block := first.Map()

	bType, _ := block.Get(txn, "type")
	if bType.String() != "core/text" {
		t.Errorf("content[0].type = %q, want core/text", bType.String())
	}

	bData, _ := block.Get(txn, "data")

	bText, _ := bData.Map().Get(txn, "text")
	if bText.String() != "Para 1" {
		t.Errorf("content[0].data.text = %q, want Para 1", bText.String())
	}
}

// TestGoToNodeMap mutates on the Go side and verifies that yjs converges
// after receiving Go's encoded state. The Go binding does not expose
// write operations on YMap (writes are produced by clients sending
// updates), so we bootstrap Go's state by applying an update generated
// by Node and then producing it back; this exercises encode_diff_v1 on
// the Go side and apply on the Node side.
func TestGoToNodeRoundTrip(t *testing.T) {
	h := requireHelper(t)

	source := h.newDoc(t, 11)
	defer h.destroyDoc(t, source)

	mirror := h.newDoc(t, 12)
	defer h.destroyDoc(t, mirror)

	h.mapSetString(t, source, "root", "k1", "v1")
	h.arrayPushString(t, source, "items", "alpha")
	h.arrayPushString(t, source, "items", "beta")

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.ApplyUpdateV1(h.encodeStateV1(t, source, nil)); err != nil {
		t.Fatalf("Go.ApplyUpdateV1: %v", err)
	}

	// Now send Go's encoded diff (against the mirror's empty state) to
	// the mirror doc on the Node side. If wire compat is correct, the
	// mirror converges to source's content.
	mirrorSV := h.stateVectorV1(t, mirror)

	diff := goDoc.EncodeDiffV1(mirrorSV)
	if len(diff) == 0 {
		t.Fatal("Go.EncodeDiffV1 returned empty")
	}

	h.applyUpdateV1(t, mirror, diff)

	srcMap := h.snapshotMap(t, source, "root")

	mirMap := h.snapshotMap(t, mirror, "root")
	if !jsonEqual(srcMap, mirMap) {
		t.Errorf("map mismatch:\n  source: %v\n  mirror: %v", srcMap, mirMap)
	}

	srcArr := h.snapshotArray(t, source, "items")

	mirArr := h.snapshotArray(t, mirror, "items")
	if !jsonEqual(srcArr, mirArr) {
		t.Errorf("array mismatch:\n  source: %v\n  mirror: %v", srcArr, mirArr)
	}
}

// TestGoMediatedDiff exercises the most important sync pattern:
//
//	A → updates → Go → diff → B
//
// where A and B are independent yjs docs. This is the production path
// the collab service will run on every published update.
func TestGoMediatedDiff(t *testing.T) {
	h := requireHelper(t)

	a := h.newDoc(t, 21)
	defer h.destroyDoc(t, a)

	b := h.newDoc(t, 22)
	defer h.destroyDoc(t, b)

	// A mutates.
	h.mapSetString(t, a, "doc", "uuid", "uuid-A")
	h.arrayPushJSON(t, a, "doc-content", map[string]any{"type": "block-1"})

	goDoc := New()
	defer goDoc.Close()

	// A → Go (full state).
	if err := goDoc.ApplyUpdateV1(h.encodeStateV1(t, a, nil)); err != nil {
		t.Fatalf("Go apply A->Go: %v", err)
	}

	// More edits on A while Go was busy.
	h.arrayPushJSON(t, a, "doc-content", map[string]any{"type": "block-2"})

	// Sync A → Go via diff against Go's state vector.
	goSV := goDoc.StateVectorV1()

	diff := h.encodeStateV1(t, a, goSV)
	if err := goDoc.ApplyUpdateV1(diff); err != nil {
		t.Fatalf("Go apply diff A->Go: %v", err)
	}

	// Go → B via diff against B's state vector.
	bSV := h.stateVectorV1(t, b)
	goDiff := goDoc.EncodeDiffV1(bSV)
	h.applyUpdateV1(t, b, goDiff)

	// A and B should now agree.
	aDoc := h.snapshotArray(t, a, "doc-content")

	bDoc := h.snapshotArray(t, b, "doc-content")
	if !jsonEqual(aDoc, bDoc) {
		t.Errorf("arrays diverged:\n  A: %v\n  B: %v", aDoc, bDoc)
	}

	aMap := h.snapshotMap(t, a, "doc")

	bMap := h.snapshotMap(t, b, "doc")
	if !jsonEqual(aMap, bMap) {
		t.Errorf("maps diverged:\n  A: %v\n  B: %v", aMap, bMap)
	}
}

// TestV2EncodingInterop exercises the lib0 v2 path: encode on the Node
// side as v2, apply on the Go side, re-emit as v2, apply back on a fresh
// Node doc, and verify convergence.
func TestV2EncodingInterop(t *testing.T) {
	h := requireHelper(t)

	source := h.newDoc(t, 0)
	defer h.destroyDoc(t, source)

	mirror := h.newDoc(t, 0)
	defer h.destroyDoc(t, mirror)

	h.mapSetString(t, source, "doc", "title", "v2 round-trip")
	h.arrayPushString(t, source, "tags", "alpha")
	h.arrayPushString(t, source, "tags", "beta")

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.ApplyUpdateV2(h.encodeStateV2(t, source, nil)); err != nil {
		t.Fatalf("Go.ApplyUpdateV2: %v", err)
	}

	mirrorState := goDoc.EncodeStateV2()
	if len(mirrorState) == 0 {
		t.Fatal("EncodeStateV2 empty")
	}

	h.applyUpdateV2(t, mirror, mirrorState)

	srcMap := h.snapshotMap(t, source, "doc")

	mirMap := h.snapshotMap(t, mirror, "doc")
	if !jsonEqual(srcMap, mirMap) {
		t.Errorf("v2 map mismatch:\n  src: %v\n  mir: %v", srcMap, mirMap)
	}

	srcArr := h.snapshotArray(t, source, "tags")

	mirArr := h.snapshotArray(t, mirror, "tags")
	if !jsonEqual(srcArr, mirArr) {
		t.Errorf("v2 array mismatch:\n  src: %v\n  mir: %v", srcArr, mirArr)
	}
}

// TestTextOpsTransport verifies that YText updates flow through the Go
// binding without disturbing convergence: one yjs document's text
// reaches another through a Go-mediated diff against its state vector,
// and the Go document in the middle reads the text as yjs reads it.
// The copy is Swedish with an emoji and every index comes from yjs, so
// a text edit placed by code offsets lands here rather than in the
// documents that carry it.
func TestTextOpsTransport(t *testing.T) {
	h := requireHelper(t)

	a := h.newDoc(t, 31)
	defer h.destroyDoc(t, a)

	b := h.newDoc(t, 32)
	defer h.destroyDoc(t, b)

	at := textAt{"body", "", -1}

	h.textInsert(t, a, "body", 0, "Räksmörgås")
	h.textInsert(t, a, "body", h.xmlTextIndexOf(t, a, at, "gås").index, "🇸🇪 ")
	h.textInsert(t, a, "body", h.xmlTextIndexOf(t, a, at, "Räk").index, "[A] ")

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.ApplyUpdateV1(h.encodeStateV1(t, a, nil)); err != nil {
		t.Fatalf("Go apply: %v", err)
	}

	diff := goDoc.EncodeDiffV1(h.stateVectorV1(t, b))
	h.applyUpdateV1(t, b, diff)

	srcText := h.snapshotText(t, a, "body")

	mirText := h.snapshotText(t, b, "body")
	if srcText != mirText {
		t.Errorf("text mismatch:\n  src: %q\n  mir: %q", srcText, mirText)
	}

	if srcText != "[A] Räksmör🇸🇪 gås" {
		t.Errorf("text = %q, want the inserts at the yjs indices", srcText)
	}

	txn := goDoc.NewReadTxn()
	defer txn.Commit()

	body, ok := goDoc.Text("body").Value(txn)
	if !ok {
		t.Fatal("the mediating document has no body text")
	}

	if got, want := textJSON(body), h.textSnapshot(t, a, "body"); !jsonEqual(got, want) {
		t.Errorf("the mediating document reads the text differently:\n  go:  %v\n  yjs: %v", got, want)
	}
}

// TestConcurrentEditsConverge: A and B both edit, Go mediates by
// applying both updates and shipping a merged diff back to each side.
// Final convergence proves CRDT semantics survive the round trip.
func TestConcurrentEditsConverge(t *testing.T) {
	h := requireHelper(t)

	a := h.newDoc(t, 41)
	defer h.destroyDoc(t, a)

	b := h.newDoc(t, 42)
	defer h.destroyDoc(t, b)

	// Concurrent inserts on the same array.
	h.arrayPushString(t, a, "list", "from-A-1")
	h.arrayPushString(t, b, "list", "from-B-1")
	h.arrayPushString(t, a, "list", "from-A-2")

	goDoc := New()
	defer goDoc.Close()

	if err := goDoc.ApplyUpdateV1(h.encodeStateV1(t, a, nil)); err != nil {
		t.Fatalf("apply A: %v", err)
	}

	if err := goDoc.ApplyUpdateV1(h.encodeStateV1(t, b, nil)); err != nil {
		t.Fatalf("apply B: %v", err)
	}

	// Ship merged state back to both.
	h.applyUpdateV1(t, a, goDoc.EncodeDiffV1(h.stateVectorV1(t, a)))
	h.applyUpdateV1(t, b, goDoc.EncodeDiffV1(h.stateVectorV1(t, b)))

	aList := h.snapshotArray(t, a, "list")

	bList := h.snapshotArray(t, b, "list")
	if !jsonEqual(aList, bList) {
		t.Errorf("post-merge divergence:\n  A: %v\n  B: %v", aList, bList)
	}

	if len(aList) != 3 {
		t.Errorf("list length = %d, want 3", len(aList))
	}
}

// TestLargeUpdate exercises a non-trivial payload to ensure buffer
// handling on either side does not truncate or stall.
func TestLargeUpdate(t *testing.T) {
	h := requireHelper(t)

	src := h.newDoc(t, 0)
	defer h.destroyDoc(t, src)

	dst := h.newDoc(t, 0)
	defer h.destroyDoc(t, dst)

	const n = 500
	for i := 0; i < n; i++ {
		h.arrayPushString(t, src, "bulk", fmt.Sprintf("entry-%04d", i))
	}

	goDoc := New()
	defer goDoc.Close()

	state := h.encodeStateV1(t, src, nil)
	if len(state) < 1024 {
		t.Errorf("bulk state suspiciously small: %d bytes", len(state))
	}

	if err := goDoc.ApplyUpdateV1(state); err != nil {
		t.Fatalf("Go apply bulk: %v", err)
	}

	diff := goDoc.EncodeDiffV1(h.stateVectorV1(t, dst))
	h.applyUpdateV1(t, dst, diff)

	srcArr := h.snapshotArray(t, src, "bulk")

	dstArr := h.snapshotArray(t, dst, "bulk")
	if len(srcArr) != n {
		t.Errorf("source array len = %d, want %d", len(srcArr), n)
	}

	if !jsonEqual(srcArr, dstArr) {
		t.Errorf("bulk content diverged")
	}
}
