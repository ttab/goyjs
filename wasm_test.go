package goyjs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/ttab/goyjs/internal/lib0"
)

// TestMalformedUpdateIsAnError is the reason for the wasm build: input
// that yrs cannot decode comes back as an error from the call, not as
// a dead process. Whether yrs reports it (ApplyError) or panics on it
// (TrapError) is yrs's business; both are errors here.
func TestMalformedUpdateIsAnError(t *testing.T) {
	garbage := [][]byte{
		{0xff},
		{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		bytes.Repeat([]byte{0x7f}, 64),
		{0x01, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00},
	}

	for _, encoding := range []string{"v1", "v2"} {
		for i, update := range garbage {
			d := New()

			var err error
			if encoding == "v1" {
				err = d.ApplyUpdateV1(update)
			} else {
				err = d.ApplyUpdateV2(update)
			}

			if err == nil {
				t.Errorf("%s garbage %d: applied without error", encoding, i)
			}

			var applyErr *ApplyError

			var trapErr *TrapError

			if !errors.As(err, &applyErr) && !errors.As(err, &trapErr) {
				t.Errorf("%s garbage %d: error %v is neither ApplyError nor TrapError", encoding, i, err)
			}

			// A refused update leaves a usable document; a trap leaves
			// one that must still close cleanly.
			if applyErr != nil {
				if sv := d.StateVectorV1(); len(sv) == 0 {
					t.Errorf("%s garbage %d: state vector empty after a refused update", encoding, i)
				}
			}

			d.Close()
		}
	}
}

// TestApplyErrorCarriesDecodeCode checks the ABI code and message
// reach the caller for an update that does not decode.
func TestApplyErrorCarriesDecodeCode(t *testing.T) {
	d := New()
	defer d.Close()

	err := d.ApplyUpdateV1([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})

	var applyErr *ApplyError
	if !errors.As(err, &applyErr) {
		t.Fatalf("error %v is not an ApplyError", err)
	}

	if applyErr.Code != codeDecode && applyErr.Code != codeApply {
		t.Errorf("Code = %d, want DECODE (%d) or APPLY (%d)", applyErr.Code, codeDecode, codeApply)
	}

	if applyErr.Message == "" {
		t.Error("Message is empty; the module's detail was lost")
	}

	if !strings.Contains(err.Error(), codeName(applyErr.Code)) {
		t.Errorf("Error() = %q does not name the code", err.Error())
	}
}

// TestAbsentRootReadsEmptyAndCreatesNothing: a root the document has
// never seen reads as an empty container, and reading it does not
// change the document.
func TestAbsentRootReadsEmptyAndCreatesNothing(t *testing.T) {
	d := New()
	defer d.Close()

	before := d.StateVectorV1()

	m := d.Map("never")
	a := d.Array("never-either")

	if got := a.Len(); got != 0 {
		t.Errorf("absent array Len() = %d, want 0", got)
	}

	txn := d.NewReadTxn()

	if got := m.Len(txn); got != 0 {
		t.Errorf("absent map Len = %d, want 0", got)
	}

	if _, ok := m.Get(txn, "x"); ok {
		t.Error("absent map Get reported a value")
	}

	if _, ok := a.Get(txn, 0); ok {
		t.Error("absent array Get reported a value")
	}

	m.ForEach(txn, func(string, Value) bool {
		t.Error("absent map ForEach visited an entry")

		return false
	})

	text, ok := d.Text("nor-this").Value(txn)
	if !ok || text.Kind() != KindText || text.Len() != 0 || len(text.Delta()) != 0 {
		t.Errorf("absent text: ok=%v kind=%s len=%d runs=%d", ok, text.Kind(), text.Len(), len(text.Delta()))
	}

	if s, ok := text.RichString(); !ok || s != "" {
		t.Errorf("absent text RichString = %q, %v; want \"\", true", s, ok)
	}

	frag, ok := d.XMLFragment("nor-that").Value(txn)
	if !ok || frag.Kind() != KindXMLFrag || len(frag.Children()) != 0 {
		t.Errorf("absent fragment: ok=%v kind=%s children=%d", ok, frag.Kind(), len(frag.Children()))
	}

	txn.Commit()

	if after := d.StateVectorV1(); !bytes.Equal(before, after) {
		t.Errorf("reading absent roots changed the state vector: %x -> %x", before, after)
	}

	if state := d.EncodeStateV1(); len(state) > 2 {
		t.Errorf("reading absent roots produced content: %x", state)
	}
}

// TestRootArrayLenInsideReadTxn: Array.Len takes no transaction, and a
// root array's Len must read through the open ReadTxn rather than
// deadlock on the document's mutex.
func TestRootArrayLenInsideReadTxn(t *testing.T) {
	d := New()
	defer d.Close()

	for _, v := range []string{"a", "b", "c"} {
		if err := d.ArrayPushString("items", v); err != nil {
			t.Fatalf("ArrayPushString: %v", err)
		}
	}

	items := d.Array("items")

	if got := items.Len(); got != 3 {
		t.Errorf("Len() outside a txn = %d, want 3", got)
	}

	txn := d.NewReadTxn()
	defer txn.Commit()

	if got := items.Len(); got != 3 {
		t.Errorf("Len() inside a txn = %d, want 3", got)
	}

	v, ok := items.Get(txn, 2)
	if !ok || v.String() != "c" {
		t.Errorf("Get(2) = %q, %v; want c, true", v.String(), ok)
	}
}

// TestNestedHandlesOutliveTransaction: a Value is a snapshot, so a
// nested Map obtained under one transaction is still readable after
// the transaction is committed, and after the Doc is closed.
func TestNestedHandlesOutliveTransaction(t *testing.T) {
	d := New()

	err := d.MapSet("doc", "data", MapValue(map[string]Input{
		"slug": String("s"),
		"tags": ArrayValue(String("x"), String("y")),
	}))
	if err != nil {
		t.Fatalf("MapSet: %v", err)
	}

	txn := d.NewReadTxn()

	data, ok := d.Map("doc").Get(txn, "data")
	if !ok || data.Kind() != KindMap {
		t.Fatalf("data: ok=%v kind=%d", ok, data.Kind())
	}

	txn.Commit()
	d.Close()

	nested := data.Map()

	slug, _ := nested.Get(nil, "slug")
	if slug.String() != "s" {
		t.Errorf("slug after close = %q, want s", slug.String())
	}

	tags, _ := nested.Get(nil, "tags")
	if tags.Array().Len() != 2 {
		t.Errorf("tags len after close = %d, want 2", tags.Array().Len())
	}
}

// TestEmptyNestedContainersAreNonNil: Value.Map and Value.Array return
// a usable handle for an empty container, not nil.
func TestEmptyNestedContainersAreNonNil(t *testing.T) {
	d := New()
	defer d.Close()

	if err := d.MapSet("doc", "m", MapValue(nil)); err != nil {
		t.Fatalf("MapSet map: %v", err)
	}

	if err := d.MapSet("doc", "a", ArrayValue()); err != nil {
		t.Fatalf("MapSet array: %v", err)
	}

	txn := d.NewReadTxn()
	defer txn.Commit()

	root := d.Map("doc")

	m, _ := root.Get(txn, "m")
	if m.Kind() != KindMap || m.Map() == nil || m.Map().Len(txn) != 0 {
		t.Errorf("empty nested map: kind=%d handle=%v", m.Kind(), m.Map())
	}

	a, _ := root.Get(txn, "a")
	if a.Kind() != KindArray || a.Array() == nil || a.Array().Len() != 0 {
		t.Errorf("empty nested array: kind=%d handle=%v", a.Kind(), a.Array())
	}

	if m.Array() != nil || a.Map() != nil {
		t.Error("kind-mismatched accessor returned a handle")
	}
}

// TestClosedDocPanicsClearly: every entry point on a closed Doc panics
// with a message naming the mistake.
func TestClosedDocPanicsClearly(t *testing.T) {
	d := New()
	d.Close()
	d.Close() // idempotent

	assertPanics := func(name string, fn func()) {
		t.Helper()

		defer func() {
			r := recover()
			if r == nil {
				t.Errorf("%s on a closed Doc did not panic", name)

				return
			}

			if !strings.Contains(strings.ToLower(errString(r)), "closed") {
				t.Errorf("%s panic = %v, does not say the Doc is closed", name, r)
			}
		}()

		fn()
	}

	assertPanics("StateVectorV1", func() { d.StateVectorV1() })
	assertPanics("ClientID", func() { d.ClientID() })
	assertPanics("NewReadTxn", func() { d.NewReadTxn() })
	assertPanics("MapSetString", func() { _ = d.MapSetString("a", "b", "c") })
	assertPanics("Map.Len", func() { d.Map("a").Len(nil) })
}

func errString(r any) string {
	switch v := r.(type) {
	case error:
		return v.Error()
	case string:
		return v
	default:
		return ""
	}
}

// TestClientIDRange: 0 generates, values up to 2^53-1 round-trip,
// larger panics rather than reading back masked.
func TestClientIDRange(t *testing.T) {
	gen := NewWithClientID(0)
	defer gen.Close()

	if gen.ClientID() == 0 {
		t.Error("NewWithClientID(0) did not generate an ID")
	}

	maxID := uint64(1<<53 - 1)

	d := NewWithClientID(maxID)
	defer d.Close()

	if got := d.ClientID(); got != maxID {
		t.Errorf("ClientID = %d, want %d", got, maxID)
	}

	defer func() {
		if recover() == nil {
			t.Error("NewWithClientID(2^53) did not panic")
		}
	}()

	NewWithClientID(1 << 53)
}

// TestGeneratedClientIDsDiffer guards the random source: wazero's
// default is deterministic and would hand every Doc the same ID.
func TestGeneratedClientIDsDiffer(t *testing.T) {
	seen := make(map[uint64]bool)

	for i := 0; i < 16; i++ {
		d := New()
		id := d.ClientID()
		d.Close()

		if seen[id] {
			t.Fatalf("two fresh Docs share client ID %d", id)
		}

		seen[id] = true
	}
}

// TestManyDocsConcurrently: one instance per Doc means independent
// documents never contend; this checks that under the race detector
// and that closing returns each instance without disturbing others.
func TestManyDocsConcurrently(t *testing.T) {
	var wg sync.WaitGroup

	for g := 0; g < 8; g++ {
		wg.Add(1)

		go func(g int) {
			defer wg.Done()

			for i := 0; i < 8; i++ {
				d := New()

				if err := d.MapSetString("doc", "k", "v"); err != nil {
					t.Errorf("goroutine %d: MapSetString: %v", g, err)
				}

				if err := d.ArrayPushString("items", "x"); err != nil {
					t.Errorf("goroutine %d: ArrayPushString: %v", g, err)
				}

				other := New()
				if err := other.ApplyUpdateV1(d.EncodeStateV1()); err != nil {
					t.Errorf("goroutine %d: apply: %v", g, err)
				}

				if other.Array("items").Len() != 1 {
					t.Errorf("goroutine %d: array did not transfer", g)
				}

				other.Close()
				d.Close()
			}
		}(g)
	}

	wg.Wait()
}

// TestSharedDocSerialises: goroutines sharing one Doc queue on its
// mutex and every write lands.
func TestSharedDocSerialises(t *testing.T) {
	d := New()
	defer d.Close()

	var wg sync.WaitGroup

	for g := 0; g < 8; g++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for i := 0; i < 16; i++ {
				if err := d.ArrayPushString("items", "x"); err != nil {
					t.Errorf("ArrayPushString: %v", err)
				}

				_ = d.StateVectorV1()
			}
		}()
	}

	wg.Wait()

	if got := d.Array("items").Len(); got != 128 {
		t.Errorf("Len = %d, want 128", got)
	}
}

// TestKindStringNamesEveryKind: a Kind added to the tree codec without
// a name here would format as an integer in a consumer's error
// message, which is what the method exists to prevent.
func TestKindStringNamesEveryKind(t *testing.T) {
	seen := make(map[string]Kind, int(KindWeak)+1)

	for k := KindUndefined; k <= KindWeak; k++ {
		name := k.String()

		if name == "" || strings.HasPrefix(name, "Kind(") {
			t.Errorf("Kind(%d) has no name, got %q", int(k), name)

			continue
		}

		if prev, dup := seen[name]; dup {
			t.Errorf("Kind(%d) and Kind(%d) both format as %q",
				int(prev), int(k), name)
		}

		seen[name] = k
	}

	if got := Kind(99).String(); got != "Kind(99)" {
		t.Errorf("unknown Kind formats as %q, want %q", got, "Kind(99)")
	}
}

// TestTreeDecoderScalars checks the Go decoder against hand-encoded
// trees for the tags the Node helper cannot produce.
func TestTreeDecoderScalars(t *testing.T) {
	var e lib0.Encoder

	// JSON_MAP with one entry per scalar tag, plus a nested JSON_ARRAY.
	e.WriteBytes([]byte{tagJSONMap})
	e.WriteVarUint(7)
	e.WriteVarString("u")
	e.WriteBytes([]byte{tagUndefined})
	e.WriteVarString("n")
	e.WriteBytes([]byte{tagNull})
	e.WriteVarString("b")
	e.WriteBytes([]byte{tagBool, 1})
	e.WriteVarString("i")
	e.WriteBytes([]byte{tagInt, 0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}) // -2
	e.WriteVarString("f")
	e.WriteBytes([]byte{tagFloat})

	var fb [8]byte

	binary.LittleEndian.PutUint64(fb[:], math.Float64bits(1.5))
	e.WriteBytes(fb[:])
	e.WriteVarString("y")
	e.WriteBytes([]byte{tagBytes, 3, 1, 2, 3})
	e.WriteVarString("l")
	e.WriteBytes([]byte{tagJSONArray, 2, tagString})
	e.WriteVarString("s")
	e.WriteBytes([]byte{tagXMLFrag, refRoot, 0})

	v, err := decodeTree(e.Bytes(), nil)
	if err != nil {
		t.Fatalf("decodeTree: %v", err)
	}

	if v.Kind() != KindJSONMap {
		t.Fatalf("kind = %d, want KindJSONMap", v.Kind())
	}

	m := v.JSONMap()
	if len(m) != 7 {
		t.Fatalf("len = %d, want 7", len(m))
	}

	checks := []struct {
		key  string
		kind Kind
		ok   func(Value) bool
	}{
		{"u", KindUndefined, func(Value) bool { return true }},
		{"n", KindNull, func(Value) bool { return true }},
		{"b", KindBool, func(v Value) bool { return v.Bool() }},
		{"i", KindInt, func(v Value) bool { return v.Int() == -2 }},
		{"f", KindFloat, func(v Value) bool { return v.Float() == 1.5 }},
		{"y", KindBytes, func(v Value) bool { return bytes.Equal(v.Bytes(), []byte{1, 2, 3}) }},
		{"l", KindJSONArray, func(v Value) bool {
			l := v.JSONArray()

			return len(l) == 2 && l[0].String() == "s" && l[1].Kind() == KindXMLFrag
		}},
	}

	for _, c := range checks {
		got := m[c.key]
		if got.Kind() != c.kind {
			t.Errorf("%s: kind = %d, want %d", c.key, got.Kind(), c.kind)

			continue
		}

		if !c.ok(got) {
			t.Errorf("%s: payload mismatch", c.key)
		}
	}

	// Kind-guarded accessors return zero values for other kinds.
	if v.String() != "" || v.Map() != nil || v.Array() != nil || v.JSONArray() != nil {
		t.Error("accessors for other kinds returned payloads")
	}
}

// TestTreeDecoderRichPayloads walks the payloads of the rich tags -
// ref, rendered string, length, attributes, delta, tag and children -
// and checks that the decoder lands at the end of each and surfaces
// every part through the Value accessors: the rendering RichString
// answers from, the refs a Node addresses by, the attributes, the
// delta and the children.
func TestTreeDecoderRichPayloads(t *testing.T) {
	var e lib0.Encoder

	// A root YXmlFragment holding one element with an attribute and
	// a text child; the text's delta has a formatted run and an
	// embedded JSON value.
	e.WriteBytes([]byte{tagXMLFrag, refRoot, 1})

	e.WriteBytes([]byte{tagXMLElem, refNested, 7, 3})
	e.WriteVarString("<p id=\"x\">hi</p>")
	e.WriteVarString("p")
	e.WriteVarUint(1)
	e.WriteVarString("id")
	e.WriteBytes([]byte{tagString})
	e.WriteVarString("x")
	e.WriteVarUint(1)

	e.WriteBytes([]byte{tagXMLText, refNested, 7, 4})
	e.WriteVarString("hi")
	e.WriteVarUint(3)
	e.WriteVarUint(0)
	e.WriteVarUint(2)
	e.WriteBytes([]byte{opText})
	e.WriteVarString("hi")
	e.WriteVarUint(1)
	e.WriteVarString("bold")
	e.WriteBytes([]byte{tagBool, 1})
	e.WriteBytes([]byte{opEmbed, tagJSONMap, 0, 0})

	v, err := decodeTree(e.Bytes(), nil)
	if err != nil {
		t.Fatalf("decodeTree: %v", err)
	}

	if v.Kind() != KindXMLFrag {
		t.Fatalf("kind = %s, want %s", v.Kind(), KindXMLFrag)
	}

	if _, ok := v.RichString(); ok {
		t.Error("RichString reported a string form for KindXMLFrag; want false")
	}

	// The structure decoded, level by level.
	if v.Node() == nil || v.Node().ref.nested {
		t.Errorf("fragment Node = %+v, want a root handle", v.Node())
	}

	if len(v.Children()) != 1 {
		t.Fatalf("fragment has %d children, want 1", len(v.Children()))
	}

	elem := v.Children()[0]
	if elem.Kind() != KindXMLElem || elem.Tag() != "p" {
		t.Fatalf("child kind=%s tag=%q, want xml_elem p", elem.Kind(), elem.Tag())
	}

	if elem.Node().ref != (ref{nested: true, client: 7, clock: 3}) {
		t.Errorf("element ref = %+v, want (7, 3)", elem.Node().ref)
	}

	if id, ok := elem.Attribute("id"); !ok || id.String() != "x" {
		t.Errorf("element id = %q, %v; want x", id.String(), ok)
	}

	if len(elem.Children()) != 1 {
		t.Fatalf("element has %d children, want 1", len(elem.Children()))
	}

	text := elem.Children()[0]
	if text.Kind() != KindXMLText || text.Len() != 3 || len(text.Attributes()) != 0 {
		t.Fatalf("text kind=%s len=%d attrs=%d", text.Kind(), text.Len(), len(text.Attributes()))
	}

	if text.Node().ref != (ref{nested: true, client: 7, clock: 4}) {
		t.Errorf("text ref = %+v, want (7, 4)", text.Node().ref)
	}

	runs := text.Delta()
	if len(runs) != 2 {
		t.Fatalf("text has %d runs, want 2", len(runs))
	}

	if runs[0].Text != "hi" || runs[0].Embed != nil || !runs[0].Attributes["bold"].Bool() {
		t.Errorf("run 0 = %+v, want bold \"hi\"", runs[0])
	}

	if runs[1].Text != "" || runs[1].Embed == nil || runs[1].Embed.Kind() != KindJSONMap ||
		len(runs[1].Attributes) != 0 {
		t.Errorf("run 1 = %+v, want an unformatted json_map embed", runs[1])
	}

	// The rich accessors are kind-guarded like the others.
	if elem.Delta() != nil || elem.Len() != 0 || text.Tag() != "" || text.Children() != nil {
		t.Error("rich accessors answered for kinds they do not belong to")
	}

	if v.Attributes() != nil || v.Delta() != nil {
		t.Error("KindXMLFrag answered Attributes or Delta")
	}

	if (Value{kind: KindMap}).Node() != nil || (Value{kind: KindString}).Node() != nil {
		t.Error("Node returned a handle for a non-rich kind")
	}

	// The same element on its own, so its rendering is observable.
	var single lib0.Encoder

	single.WriteBytes([]byte{tagText, refRoot})
	single.WriteVarString("plain")
	single.WriteVarUint(5)
	single.WriteVarUint(0)
	single.WriteVarUint(1)
	single.WriteBytes([]byte{opText})
	single.WriteVarString("plain")
	single.WriteVarUint(0)

	tv, err := decodeTree(single.Bytes(), nil)
	if err != nil {
		t.Fatalf("decodeTree(text): %v", err)
	}

	if got, ok := tv.RichString(); !ok || got != "plain" {
		t.Errorf("RichString = %q, %v; want %q, true", got, ok, "plain")
	}
}

// TestTreeDecoderRejectsCorruption: a short or trailing buffer is an
// error, and a huge count does not allocate before failing.
func TestTreeDecoderRejectsCorruption(t *testing.T) {
	cases := map[string][]byte{
		"empty":        {},
		"unknown tag":  {200},
		"short int":    {tagInt, 1, 2},
		"short string": {tagString, 5, 'a'},
		"trailing":     {tagNull, tagNull},
		"bad ref":      {tagMap, 7, 0},
		"retain in export": {
			tagText, refRoot, 0, 0, 0, 1, opRetain, 1, 0,
		},
		"huge count":    {tagArray, refRoot, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
		"huge bytes":    {tagBytes, 0xff, 0xff, 0xff, 0xff, 0x0f, 1},
		"varuint 65bit": {tagArray, refRoot, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01},
	}

	for name, buf := range cases {
		if _, err := decodeTree(buf, nil); err == nil {
			t.Errorf("%s: decoded without error", name)
		}
	}
}

// TestTreeDecoderHoldsTheDepthLimit: a tree nested to the limit the
// module encodes decodes, and one level deeper is an error rather than
// a walk down a buffer the module cannot have produced.
func TestTreeDecoderHoldsTheDepthLimit(t *testing.T) {
	// One JSON array of one element per level, then a null. The null
	// sits at level containers+1, whose depth is containers.
	nested := func(containers int) []byte {
		buf := make([]byte, 0, 2*containers+1)
		for i := 0; i < containers; i++ {
			buf = append(buf, tagJSONArray, 1)
		}

		return append(buf, tagNull)
	}

	if _, err := decodeTree(nested(maxTreeDepth), nil); err != nil {
		t.Errorf("a tree nested to the limit: %v", err)
	}

	if _, err := decodeTree(nested(maxTreeDepth+1), nil); err == nil {
		t.Error("a tree nested one past the limit decoded without error")
	}
}

// TestExportRefusesADeeperTreeAndKeepsTheDoc: a subtree nested deeper
// than the encoding carries is refused by the module as an error the
// read panics with, not a trap; the Doc stays alive, and the deep
// node's own shallow subtree still reads. A peer can build such a
// document out of nested shared types, so the refusal is what stands
// between one update and an unreadable document.
func TestExportRefusesADeeperTreeAndKeepsTheDoc(t *testing.T) {
	d := New()
	defer d.Close()

	nested := func(levels int) Input {
		v := XMLFragmentValue()
		for i := 0; i < levels; i++ {
			v = XMLFragmentValue(v)
		}

		return v
	}

	// A fragment nested to the limit is the deepest input a scope
	// takes; a second scope under the deepest node doubles it.
	err := d.Write(func(w *WriteTxn) error {
		d.XMLFragment("deep").PushChild(w, nested(maxTreeDepth-2))

		return nil
	})
	if err != nil {
		t.Fatalf("the first scope: %v", err)
	}

	root, _ := d.XMLFragment("deep").Value(nil)

	deepest := root
	for len(deepest.Children()) > 0 {
		deepest = deepest.Children()[0]
	}

	err = d.Write(func(w *WriteTxn) error {
		deepest.Node().PushChild(w, nested(8))

		return nil
	})
	if err != nil {
		t.Fatalf("the second scope: %v", err)
	}

	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Error("reading the root did not panic")

				return
			}

			if msg := fmt.Sprint(r); !strings.Contains(msg, "deeper") {
				t.Errorf("the panic is %q, want the depth refusal", msg)
			}
		}()

		d.XMLFragment("deep").Value(nil)
	}()

	// The Doc is alive: the module answered with an error, not a trap.
	if len(d.StateVectorV1()) == 0 {
		t.Error("the Doc is unusable after the refused export")
	}

	if v, ok := deepest.Node().Value(nil); !ok || len(v.Children()) != 1 {
		t.Errorf("the deepest node reads ok=%v children=%d, want its one child", ok, len(v.Children()))
	}
}

// TestRootReadsOnlyUnderItsOwnKind: a root this Doc holds as a YMap
// read as a YText panics with the module's refusal naming both kinds,
// as yjs throws for a root defined with another constructor; a root
// learned only from a peer's update has no kind of its own and reads
// under the kind asked, as in yjs.
func TestRootReadsOnlyUnderItsOwnKind(t *testing.T) {
	d := New()
	defer d.Close()

	if err := d.MapSetString("document", "title", "hello"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Error("reading a map root as a text did not panic")

				return
			}

			if msg := fmt.Sprint(r); !strings.Contains(msg, "YMap") || !strings.Contains(msg, "YText") {
				t.Errorf("the panic is %q, want both kinds named", msg)
			}
		}()

		d.Text("document").Value(nil)
	}()

	if v, ok := d.Map("document").Get(nil, "title"); !ok || v.String() != "hello" {
		t.Errorf("the map root after the refused read: ok=%v %q", ok, v.String())
	}

	peer := New()
	defer peer.Close()

	if err := peer.ApplyUpdateV1(d.EncodeStateV1()); err != nil {
		t.Fatalf("ApplyUpdateV1: %v", err)
	}

	if v, ok := peer.Map("document").Get(nil, "title"); !ok || v.String() != "hello" {
		t.Errorf("the learned root as a map: ok=%v %q", ok, v.String())
	}

	if v, ok := peer.Text("document").Value(nil); !ok || v.Kind() != KindText {
		t.Errorf("the learned root as a text: ok=%v kind=%s", ok, v.Kind())
	}
}

// TestEncodeInputMatchesSpec pins the input encoding against
// docs/abi.md by bytes, since the Rust decoder is the other half. A
// container being written carries the root ref marker, since it has
// no identity until it is integrated. The zero Input is an empty
// string, as it has always been.
func TestEncodeInputMatchesSpec(t *testing.T) {
	got := encodeInput(ArrayValue(String("ab"), MapValue(map[string]Input{"k": String("")}), Input{}))

	want := []byte{
		tagArray, refRoot, 3,
		tagString, 2, 'a', 'b',
		tagMap, refRoot, 1, 1, 'k', tagString, 0,
		tagString, 0,
	}

	if !bytes.Equal(got, want) {
		t.Errorf("encodeInput = %x, want %x", got, want)
	}
}
