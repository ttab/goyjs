package goyjs

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/ttab/goyjs/internal/lib0"
)

// The golden fixture holds yjs-authored updates whose content is rich
// text with multi-byte characters and a surrogate pair, together with
// the update, diff and state-vector bytes goyjs derived from them. The
// bytes were recorded from the module built before the document store
// was configured to count text offsets in UTF-16 code units, and this
// test asserts that the module reproduces them, which is what says the
// offset kind stayed out of the wire: the store consults it when it
// turns a caller's index into a position, and nowhere in encoding,
// diffing or state vectors.
//
// The updates are regenerated with `node testdata/node/golden.mjs`
// and the derived bytes with
//
//	go test -run TestGoldenBytesAcrossTheOffsetKind -goyjs.record-golden
//
// which is how the fixture was recorded against the older module. A
// re-recording against the current one asserts nothing, so record only
// when the fixture's input changes deliberately.
const goldenPath = "testdata/golden/utf16-offsets.json"

var recordGolden = flag.Bool("goyjs.record-golden", false,
	"rewrite the golden fixture from this module's output instead of checking against it")

// goldenFixture is the file at goldenPath.
type goldenFixture struct {
	Note         string `json:"note"`
	RecordedFrom string `json:"recordedFrom"`
	// Updates are yjs-authored, base64: the first client's initial
	// state, its later edits, and a second client's concurrent edits
	// against the state after the first update.
	Updates []string `json:"updates"`
	// AfterFirst is what goyjs derives once the first update is
	// applied, AfterAll once all three are.
	AfterFirst goldenOutputs `json:"afterFirst"`
	AfterAll   goldenOutputs `json:"afterAll"`
}

// goldenOutputs are the encodings of one document state, base64. The
// diffs are taken against AfterFirst's state vector.
type goldenOutputs struct {
	StateVector string `json:"stateVector"`
	StateV1     string `json:"stateV1"`
	StateV2     string `json:"stateV2"`
	DiffV1      string `json:"diffV1,omitempty"`
	DiffV2      string `json:"diffV2,omitempty"`
}

// TestGoldenBytesAcrossTheOffsetKind replays the fixture's updates and
// holds every byte the module derives from them to what was recorded
// before the offset kind changed.
func TestGoldenBytesAcrossTheOffsetKind(t *testing.T) {
	f := readGolden(t)

	if len(f.Updates) != 3 {
		t.Fatalf("fixture holds %d updates, want 3", len(f.Updates))
	}

	d := NewWithClientID(9999)
	defer d.Close()

	if err := d.ApplyUpdateV1(goldenBytes(t, f.Updates[0])); err != nil {
		t.Fatalf("apply the first update: %v", err)
	}

	first := goldenOutputs{
		StateVector: goldenB64(d.StateVectorV1()),
		StateV1:     goldenB64(d.EncodeStateV1()),
		StateV2:     goldenB64(d.EncodeStateV2()),
	}

	for i, u := range f.Updates[1:] {
		if err := d.ApplyUpdateV1(goldenBytes(t, u)); err != nil {
			t.Fatalf("apply update %d: %v", i+2, err)
		}
	}

	// The diffs are taken against the state vector the fixture
	// recorded rather than a freshly computed one, so the two modules
	// are asked the same question even though yrs writes a state
	// vector in map order.
	basis := f.AfterFirst.StateVector
	if basis == "" {
		basis = first.StateVector
	}

	all := goldenOutputs{
		StateVector: goldenB64(d.StateVectorV1()),
		StateV1:     goldenB64(d.EncodeStateV1()),
		StateV2:     goldenB64(d.EncodeStateV2()),
		DiffV1:      goldenB64(d.EncodeDiffV1(goldenBytes(t, basis))),
		DiffV2:      goldenB64(d.EncodeDiffV2(goldenBytes(t, basis))),
	}

	if *recordGolden {
		f.AfterFirst = first
		f.AfterAll = all

		writeGolden(t, f)

		t.Logf("recorded %s", goldenPath)

		return
	}

	expectGoldenOutputs(t, "after the first update", first, f.AfterFirst)
	expectGoldenOutputs(t, "after all three updates", all, f.AfterAll)

	// The fixture is only evidence while it carries the content it was
	// built for: text the two offset kinds count differently.
	txn := d.NewReadTxn()
	defer txn.Commit()

	title, ok := d.Map("document").Get(txn, "title")
	if !ok || title.String() != "Räksmörgås på Öland" {
		t.Errorf("document.title = %q, %v; the fixture no longer carries non-ASCII text", title.String(), ok)
	}

	language, ok := d.Map("document").Get(txn, "language")
	if !ok || language.String() != "sv" {
		t.Errorf("document.language = %q, %v; the concurrent update did not land", language.String(), ok)
	}
}

// expectGoldenOutputs compares one state's encodings with what was
// recorded. Updates and diffs are compared byte for byte, which yrs's
// client ordering makes meaningful; a state vector is compared as the
// set of (client, clock) pairs it decodes to, because yrs writes it in
// map order.
func expectGoldenOutputs(t *testing.T, state string, got, want goldenOutputs) {
	t.Helper()

	for _, c := range []struct {
		what      string
		got, want string
	}{
		{"the v1 state", got.StateV1, want.StateV1},
		{"the v2 state", got.StateV2, want.StateV2},
		{"the v1 diff", got.DiffV1, want.DiffV1},
		{"the v2 diff", got.DiffV2, want.DiffV2},
	} {
		if c.got != c.want {
			t.Errorf("%s %s differs from the recorded bytes:\n  got:  %s\n  want: %s",
				c.what, state, c.got, c.want)
		}
	}

	gotSV := decodeStateVector(t, goldenBytes(t, got.StateVector))

	wantSV := decodeStateVector(t, goldenBytes(t, want.StateVector))
	if len(gotSV) != len(wantSV) {
		t.Fatalf("the state vector %s holds %d clients, want %d", state, len(gotSV), len(wantSV))
	}

	for client, clock := range wantSV {
		if gotSV[client] != clock {
			t.Errorf("the state vector %s has client %d at clock %d, want %d",
				state, client, gotSV[client], clock)
		}
	}
}

// decodeStateVector reads a lib0 state vector as its (client, clock)
// pairs.
func decodeStateVector(t *testing.T, b []byte) map[uint64]uint64 {
	t.Helper()

	dec := lib0.NewDecoder(b)

	n, err := dec.ReadVarUint()
	if err != nil {
		t.Fatalf("read the state vector's client count: %v", err)
	}

	out := make(map[uint64]uint64, n)

	for i := uint64(0); i < n; i++ {
		client, err := dec.ReadVarUint()
		if err != nil {
			t.Fatalf("read client %d of the state vector: %v", i, err)
		}

		clock, err := dec.ReadVarUint()
		if err != nil {
			t.Fatalf("read the clock of client %d of the state vector: %v", client, err)
		}

		out[client] = clock
	}

	return out
}

func readGolden(t *testing.T) *goldenFixture {
	t.Helper()

	b, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read the golden fixture: %v", err)
	}

	var f goldenFixture

	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("decode the golden fixture: %v", err)
	}

	return &f
}

func writeGolden(t *testing.T, f *goldenFixture) {
	t.Helper()

	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatalf("encode the golden fixture: %v", err)
	}

	if err := os.WriteFile(goldenPath, append(b, '\n'), 0o600); err != nil {
		t.Fatalf("write the golden fixture: %v", err)
	}
}

func goldenBytes(t *testing.T, s string) []byte {
	t.Helper()

	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decode fixture bytes: %v", err)
	}

	if len(b) == 0 {
		t.Fatal("fixture bytes are empty")
	}

	return b
}

func goldenB64(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}
