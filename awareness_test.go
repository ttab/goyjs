package goyjs

import (
	"encoding/json"
	"sort"
	"testing"

	"github.com/ttab/goyjs/internal/lib0"
)

// Awareness conformance tests against y-protocols/awareness running in
// Node. Each test exchanges encoded updates between a Go Awareness and
// the Node helper's Awareness, then compares state maps.

// --- Helpers ----------------------------------------------------------

func decodeState(t *testing.T, raw json.RawMessage) any {
	t.Helper()

	if raw == nil {
		return nil
	}

	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal state: %v: %s", err, raw)
	}

	return v
}

// statesAsMap converts the goyjs Awareness state map (uint64 → raw JSON)
// to a uint64 → parsed-any map for equality comparisons against
// node-side snapshots.
func statesAsMap(t *testing.T, raw map[uint64]json.RawMessage) map[uint64]any {
	t.Helper()

	out := make(map[uint64]any, len(raw))
	for k, v := range raw {
		out[k] = decodeState(t, v)
	}

	return out
}

func sortedKeys(m map[uint64]any) []uint64 {
	out := make([]uint64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })

	return out
}

// --- Tests ------------------------------------------------------------

// TestAwarenessInitialState verifies that a fresh Awareness mirrors
// y-protocols' constructor behavior: an empty JSON object {} with
// clock 0 is set immediately so the participant registers as present.
func TestAwarenessInitialState(t *testing.T) {
	a := NewAwareness(7)

	got := a.LocalState()
	if string(got) != "{}" {
		t.Errorf("LocalState = %q, want {}", got)
	}

	if c, ok := a.MetaClock(7); !ok || c != 0 {
		t.Errorf("MetaClock(7) = (%d, %v), want (0, true)", c, ok)
	}

	if err := a.SetLocalState(map[string]any{"x": 1}); err != nil {
		t.Fatal(err)
	}

	if c, ok := a.MetaClock(7); !ok || c != 1 {
		t.Errorf("after first user set, clock = %d, want 1", c)
	}
}

// TestAwarenessGoToNodeBasic encodes Go state and applies it on the
// Node side, then verifies that y-protocols sees the same content.
func TestAwarenessGoToNodeBasic(t *testing.T) {
	h := requireHelper(t)

	a := NewAwareness(101)
	if err := a.SetLocalState(map[string]any{
		"user":  map[string]any{"name": "Alice", "color": "#f00"},
		"focus": "doc-abc",
	}); err != nil {
		t.Fatal(err)
	}

	node := h.awarenessNew(t, 999)
	defer h.awarenessDestroy(t, node)

	h.awarenessApplyUpdate(t, node, a.Encode())

	got := h.awarenessStates(t, node)

	mine, ok := got[101]
	if !ok {
		t.Fatalf("node state map missing clientID 101: keys=%v", sortedKeys(got))
	}

	want := map[string]any{
		"user":  map[string]any{"name": "Alice", "color": "#f00"},
		"focus": "doc-abc",
	}
	if !jsonEqual(want, mine) {
		t.Errorf("state mismatch:\n  want: %v\n  got:  %v", want, mine)
	}

	// Clock should be 1 after one user-level SetLocalState (constructor
	// init was clock 0).
	if c, ok := h.awarenessMetaClock(t, node, 101); !ok || c != 1 {
		t.Errorf("node-side clock for 101 = (%d, %v), want (1, true)", c, ok)
	}
}

// TestAwarenessNodeToGoBasic encodes Node state and applies it on the
// Go side.
func TestAwarenessNodeToGoBasic(t *testing.T) {
	h := requireHelper(t)

	node := h.awarenessNew(t, 202)
	defer h.awarenessDestroy(t, node)

	h.awarenessSetLocalState(t, node, map[string]any{
		"user": map[string]any{"name": "Bob", "color": "#0f0"},
		"cursor": map[string]any{
			"docId":  "abc",
			"line":   12,
			"column": 4,
		},
	})

	a := NewAwareness(303)
	if err := a.ApplyUpdate(h.awarenessEncode(t, node), "node"); err != nil {
		t.Fatal(err)
	}

	got := statesAsMap(t, a.States())

	want := map[uint64]any{
		303: map[string]any{}, // our own auto-init
		202: map[string]any{
			"user": map[string]any{"name": "Bob", "color": "#0f0"},
			"cursor": map[string]any{
				"docId": "abc", "line": float64(12), "column": float64(4),
			},
		},
	}
	if !jsonEqual(want, got) {
		t.Errorf("states mismatch:\n  want: %v\n  got:  %v", want, got)
	}
}

// TestAwarenessCursorPosition exercises the canonical collab UI use
// case: a per-client cursor object that updates with every keystroke.
// Validates that successive Go updates apply cleanly to Node and that
// the final state matches.
func TestAwarenessCursorPosition(t *testing.T) {
	h := requireHelper(t)
	a := NewAwareness(501)

	node := h.awarenessNew(t, 502)
	defer h.awarenessDestroy(t, node)

	type cursor struct {
		DocID  string `json:"docId"`
		Line   int    `json:"line"`
		Column int    `json:"column"`
	}

	type state struct {
		User   string  `json:"user"`
		Cursor *cursor `json:"cursor"`
	}

	steps := []state{
		{User: "Alice", Cursor: &cursor{DocID: "doc-1", Line: 0, Column: 0}},
		{User: "Alice", Cursor: &cursor{DocID: "doc-1", Line: 1, Column: 3}},
		{User: "Alice", Cursor: &cursor{DocID: "doc-1", Line: 1, Column: 8}},
		{User: "Alice", Cursor: &cursor{DocID: "doc-1", Line: 7, Column: 0}},
	}
	for i, s := range steps {
		if err := a.SetLocalState(s); err != nil {
			t.Fatalf("step %d set: %v", i, err)
		}

		h.awarenessApplyUpdate(t, node, a.Encode())
	}

	// Clock should equal len(steps) (constructor at 0 plus one bump
	// per SetLocalState).
	//nolint:gosec // clock value is len(steps) in a small test.
	if c, ok := h.awarenessMetaClock(t, node, 501); !ok || int(c) != len(steps) {
		t.Errorf("node clock for 501 = %d, want %d", c, len(steps))
	}

	got := h.awarenessStates(t, node)[501]

	want := map[string]any{
		"user": "Alice",
		"cursor": map[string]any{
			"docId":  "doc-1",
			"line":   float64(7),
			"column": float64(0),
		},
	}
	if !jsonEqual(want, got) {
		t.Errorf("final cursor state mismatch:\n  want: %v\n  got:  %v", want, got)
	}
}

// TestAwarenessSetLocalStateField verifies that field-level merging
// produces JSON identical to building the same state explicitly.
func TestAwarenessSetLocalStateField(t *testing.T) {
	h := requireHelper(t)

	a := NewAwareness(601)
	if err := a.SetLocalStateField("user", "Carol"); err != nil {
		t.Fatal(err)
	}

	if err := a.SetLocalStateField("color", "#abc"); err != nil {
		t.Fatal(err)
	}

	if err := a.SetLocalStateField("cursor", map[string]any{"line": 4, "column": 12}); err != nil {
		t.Fatal(err)
	}

	node := h.awarenessNew(t, 602)
	defer h.awarenessDestroy(t, node)

	h.awarenessApplyUpdate(t, node, a.Encode())

	want := map[string]any{
		"user":   "Carol",
		"color":  "#abc",
		"cursor": map[string]any{"line": float64(4), "column": float64(12)},
	}

	got := h.awarenessStates(t, node)[601]
	if !jsonEqual(want, got) {
		t.Errorf("merged state mismatch:\n  want: %v\n  got:  %v", want, got)
	}
}

// TestAwarenessRemoval verifies that nil state propagates as removal
// in both directions.
func TestAwarenessRemoval(t *testing.T) {
	h := requireHelper(t)

	a := NewAwareness(701)
	if err := a.SetLocalState(map[string]any{"user": "Dan"}); err != nil {
		t.Fatal(err)
	}

	node := h.awarenessNew(t, 702)
	defer h.awarenessDestroy(t, node)

	h.awarenessApplyUpdate(t, node, a.Encode())

	if _, ok := h.awarenessStates(t, node)[701]; !ok {
		t.Fatal("node should have 701 after first update")
	}

	// Remove our state and broadcast.
	a.RemoveStates([]uint64{701}, "local")
	h.awarenessApplyUpdate(t, node, a.EncodeUpdate([]uint64{701}))

	if _, ok := h.awarenessStates(t, node)[701]; ok {
		t.Errorf("node still has 701 after removal: %v", h.awarenessStates(t, node))
	}

	// And the opposite direction: Node removes its own state, we
	// observe the removal in Go.
	h.awarenessRemoveStates(t, node, []uint64{702})

	if err := a.ApplyUpdate(h.awarenessEncodeUpdate(t, node, []uint64{702}), "node"); err != nil {
		t.Fatal(err)
	}

	if _, ok := a.States()[702]; ok {
		t.Errorf("go still has 702 after node removal: %v", a.States())
	}
}

// TestAwarenessClockSemantics checks that an update carrying a stale
// clock is dropped and the existing state is preserved.
func TestAwarenessClockSemantics(t *testing.T) {
	h := requireHelper(t)
	a := NewAwareness(801)

	node := h.awarenessNew(t, 802)
	defer h.awarenessDestroy(t, node)

	if err := a.SetLocalState(map[string]any{"v": 1}); err != nil {
		t.Fatal(err)
	}

	if err := a.SetLocalState(map[string]any{"v": 2}); err != nil {
		t.Fatal(err)
	}

	if err := a.SetLocalState(map[string]any{"v": 3}); err != nil {
		t.Fatal(err)
	}

	if c, ok := a.MetaClock(801); !ok || c != 3 {
		t.Fatalf("local clock = %d, want 3", c)
	}

	// Latest first to node.
	h.awarenessApplyUpdate(t, node, a.Encode())

	// Craft a stale update (clock = 1, state = {v: 1}) and ship it.
	stale := encodeRawAwarenessEntry(t, 801, 1, `{"v":1}`)
	h.awarenessApplyUpdate(t, node, stale)

	got := h.awarenessStates(t, node)[801]

	want := map[string]any{"v": float64(3)}
	if !jsonEqual(want, got) {
		t.Errorf("stale update should not overwrite: got %v, want %v", got, want)
	}
}

// TestAwarenessSelfProtection mirrors y-protocols' rule that an
// incoming null state for our own clientID does not remove our local
// state — instead the clock is bumped so the next encode dominates.
func TestAwarenessSelfProtection(t *testing.T) {
	a := NewAwareness(901)
	if err := a.SetLocalState(map[string]any{"user": "Eve"}); err != nil {
		t.Fatal(err)
	}

	beforeClock, _ := a.MetaClock(901)

	// Craft a "peer just removed you" update at the current clock+1.
	removal := encodeRawAwarenessEntry(t, 901, beforeClock+1, "null")
	if err := a.ApplyUpdate(removal, "evil-peer"); err != nil {
		t.Fatal(err)
	}

	// Local state must survive...
	if string(a.LocalState()) != `{"user":"Eve"}` {
		t.Errorf("local state was removed: %s", a.LocalState())
	}
	// ...and the clock must be bumped past the incoming clock.
	afterClock, _ := a.MetaClock(901)
	if afterClock != beforeClock+2 {
		t.Errorf("clock after self-protection = %d, want %d", afterClock, beforeClock+2)
	}
}

// TestAwarenessMultiClient drives a 3-client scenario: one Go and two
// Node participants exchange updates and converge.
func TestAwarenessMultiClient(t *testing.T) {
	h := requireHelper(t)

	g := NewAwareness(1001)
	if err := g.SetLocalState(map[string]any{"user": "Alice"}); err != nil {
		t.Fatal(err)
	}

	bob := h.awarenessNew(t, 1002)
	defer h.awarenessDestroy(t, bob)

	h.awarenessSetLocalState(t, bob, map[string]any{"user": "Bob"})

	carol := h.awarenessNew(t, 1003)
	defer h.awarenessDestroy(t, carol)

	h.awarenessSetLocalState(t, carol, map[string]any{"user": "Carol"})

	// Star topology: Go is the hub. It applies Bob's and Carol's
	// updates, then ships the combined state to each Node side.
	if err := g.ApplyUpdate(h.awarenessEncode(t, bob), "bob"); err != nil {
		t.Fatal(err)
	}

	if err := g.ApplyUpdate(h.awarenessEncode(t, carol), "carol"); err != nil {
		t.Fatal(err)
	}

	h.awarenessApplyUpdate(t, bob, g.Encode())
	h.awarenessApplyUpdate(t, carol, g.Encode())

	goStates := statesAsMap(t, g.States())
	bobStates := h.awarenessStates(t, bob)
	carolStates := h.awarenessStates(t, carol)

	expectedUsers := map[uint64]string{1001: "Alice", 1002: "Bob", 1003: "Carol"}
	for cid, name := range expectedUsers {
		for label, states := range map[string]map[uint64]any{
			"go":    goStates,
			"bob":   bobStates,
			"carol": carolStates,
		} {
			s, ok := states[cid]
			if !ok {
				t.Errorf("%s missing client %d", label, cid)

				continue
			}

			m, _ := s.(map[string]any)
			if m["user"] != name {
				t.Errorf("%s state for %d = %v, want user=%q", label, cid, m, name)
			}
		}
	}
}

// TestAwarenessEncodeUpdateSubset verifies that EncodeUpdate can ship
// only the requested clients and that absent clients are signalled as
// removal (state: null).
func TestAwarenessEncodeUpdateSubset(t *testing.T) {
	h := requireHelper(t)

	g := NewAwareness(1101)
	if err := g.SetLocalState(map[string]any{"user": "Hub"}); err != nil {
		t.Fatal(err)
	}
	// Seed a fake "remote" client so we can test selective encoding.
	if err := g.ApplyUpdate(encodeRawAwarenessEntry(t, 1102, 5, `{"user":"Remote"}`), "seed"); err != nil {
		t.Fatal(err)
	}

	node := h.awarenessNew(t, 1199)
	defer h.awarenessDestroy(t, node)

	// Encode only client 1101 (skip 1102).
	h.awarenessApplyUpdate(t, node, g.EncodeUpdate([]uint64{1101}))

	got := h.awarenessStates(t, node)
	if _, ok := got[1101]; !ok {
		t.Errorf("node missing 1101: %v", got)
	}

	if _, ok := got[1102]; ok {
		t.Errorf("node unexpectedly has 1102 from partial encode: %v", got)
	}
}

// TestAwarenessPrimitiveStates checks that primitive JSON values (not
// just objects) survive the round-trip. y-protocols only requires
// JSON.stringify-able state; goyjs follows suit.
func TestAwarenessPrimitiveStates(t *testing.T) {
	h := requireHelper(t)

	cases := []any{
		"hello",
		42.0,
		true,
		[]any{1.0, 2.0, 3.0},
	}
	for _, want := range cases {
		a := NewAwareness(1201)
		if err := a.SetLocalState(want); err != nil {
			t.Fatalf("set %v: %v", want, err)
		}

		node := h.awarenessNew(t, 1299)
		h.awarenessApplyUpdate(t, node, a.Encode())

		got := h.awarenessStates(t, node)[1201]
		if !jsonEqual(want, got) {
			t.Errorf("primitive %v: got %v", want, got)
		}

		h.awarenessDestroy(t, node)
	}
}

// TestAwarenessConvergenceLoop drives many rapid back-and-forth
// updates between Go and Node and asserts that the final view agrees.
// This is the property-style "spam updates and stay consistent" check
// called out in the design.
func TestAwarenessConvergenceLoop(t *testing.T) {
	h := requireHelper(t)
	g := NewAwareness(1301)

	node := h.awarenessNew(t, 1302)
	defer h.awarenessDestroy(t, node)

	const iterations = 50
	for i := 0; i < iterations; i++ {
		if i%2 == 0 {
			if err := g.SetLocalState(map[string]any{
				"i":      i,
				"cursor": map[string]any{"line": i, "column": i * 2},
			}); err != nil {
				t.Fatal(err)
			}

			h.awarenessApplyUpdate(t, node, g.Encode())
		} else {
			h.awarenessSetLocalState(t, node, map[string]any{
				"i":      i,
				"cursor": map[string]any{"line": i + 100, "column": i * 3},
			})

			if err := g.ApplyUpdate(h.awarenessEncode(t, node), "node"); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Final state from each side must agree on each client's state.
	goStates := statesAsMap(t, g.States())

	nodeStates := h.awarenessStates(t, node)
	for _, cid := range []uint64{1301, 1302} {
		if !jsonEqual(goStates[cid], nodeStates[cid]) {
			t.Errorf("client %d diverged:\n  go:   %v\n  node: %v", cid, goStates[cid], nodeStates[cid])
		}
	}
}

// encodeRawAwarenessEntry builds a one-entry awareness update with the
// given clientID, clock and JSON state. Used by tests to craft
// specific clock scenarios that would otherwise require manipulating
// Awareness internals.
func encodeRawAwarenessEntry(t *testing.T, clientID, clock uint64, stateJSON string) []byte {
	t.Helper()

	var e lib0.Encoder
	e.WriteVarUint(1)
	e.WriteVarUint(clientID)
	e.WriteVarUint(clock)
	e.WriteVarString(stateJSON)

	return e.Bytes()
}
