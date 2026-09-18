package goyjs

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ttab/goyjs/internal/lib0"
)

// jsonNull is how an awareness update spells "this client has no
// state": the JSON literal, varstring-encoded like any other state.
// y-protocols reads it as a removal.
const jsonNull = "null"

// Awareness is a participant in the Yjs awareness protocol. It tracks
// ephemeral, per-client state (presence, cursors, selections, anything
// JSON-shaped) keyed by 64-bit client ID, with a per-client monotonic
// clock used to resolve concurrent updates.
//
// The wire format is identical to y-protocols/awareness; updates
// produced here can be applied directly by a y-protocols Awareness in
// Node and vice versa.
//
// Multiple goroutines may share an *Awareness; mutation methods are
// serialized internally.
//
// Awareness is independent of the Yjs document state managed by the
// goyjs.Doc type — y-protocols models the two protocols as separate
// concerns over the same WebSocket transport. Pair an Awareness with a
// Doc by reusing the doc's client ID.
type Awareness struct {
	mu       sync.Mutex
	clientID uint64
	states   map[uint64]json.RawMessage // present iff client is known
	metas    map[uint64]awarenessMeta

	handlers []awarenessHandlerEntry
}

type awarenessMeta struct {
	clock       uint64
	lastUpdated time.Time
}

type awarenessHandlerEntry struct {
	id uint64
	fn AwarenessHandler
}

// AwarenessChange describes the diff produced by a state mutation.
// Added / Updated / Removed lists are disjoint and contain client IDs;
// each list is nil when empty.
type AwarenessChange struct {
	Added   []uint64
	Updated []uint64
	Removed []uint64
}

// Empty reports whether the change carries no entries.
func (c AwarenessChange) Empty() bool {
	return len(c.Added) == 0 && len(c.Updated) == 0 && len(c.Removed) == 0
}

// AwarenessHandler receives change events. Origin is the caller-
// supplied tag passed to ApplyUpdate / RemoveStates; goyjs uses
// "local" for changes originating in this Awareness.
type AwarenessHandler func(change AwarenessChange, origin any)

var nextAwarenessHandlerID atomic.Uint64

// NewAwareness creates an Awareness with the given client ID. The
// client ID should match the Doc's client ID when pairing the two
// protocols on the same WebSocket connection.
//
// The local state is initialized to an empty JSON object with clock 0,
// matching y-protocols/awareness, whose constructor calls
// setLocalState({}) before returning. This makes the local participant
// "present" immediately; the first user-level SetLocalState bumps the
// clock to 1. To create an Awareness with no local presence, call
// RemoveStates([clientID], origin) after construction.
func NewAwareness(clientID uint64) *Awareness {
	a := &Awareness{
		clientID: clientID,
		states:   map[uint64]json.RawMessage{},
		metas:    map[uint64]awarenessMeta{},
	}
	a.states[clientID] = json.RawMessage("{}")
	a.metas[clientID] = awarenessMeta{clock: 0, lastUpdated: time.Now()}

	return a
}

// ClientID returns this participant's client ID.
func (a *Awareness) ClientID() uint64 { return a.clientID }

// LocalState returns this participant's current state, or nil if no
// state is set. The returned slice is a copy.
func (a *Awareness) LocalState() json.RawMessage {
	a.mu.Lock()
	defer a.mu.Unlock()

	return cloneRaw(a.states[a.clientID])
}

// States returns a snapshot of every known client's state, copying
// both the map and its values.
func (a *Awareness) States() map[uint64]json.RawMessage {
	a.mu.Lock()
	defer a.mu.Unlock()

	out := make(map[uint64]json.RawMessage, len(a.states))
	for k, v := range a.states {
		out[k] = cloneRaw(v)
	}

	return out
}

// MetaClock returns the current clock value the Awareness associates
// with clientID and whether such a record exists. This is primarily
// useful for tests asserting clock progression.
func (a *Awareness) MetaClock(clientID uint64) (uint64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	m, ok := a.metas[clientID]

	return m.clock, ok
}

// SetLocalState replaces this participant's state. Passing nil
// removes the local state. The value is JSON-marshaled; pass a
// json.RawMessage to control encoding directly.
//
// SetLocalState always bumps the local clock — call it once per
// observable change.
func (a *Awareness) SetLocalState(state any) error {
	raw, err := marshalAwarenessState(state)
	if err != nil {
		return err
	}

	a.mu.Lock()
	change := a.applyLocalLocked(raw)
	handlers := a.snapshotHandlersLocked()
	a.mu.Unlock()

	if !change.Empty() {
		emitAwareness(handlers, change, "local")
	}

	return nil
}

// SetLocalStateField merges a single field into the local state,
// initializing it to an empty JSON object if no state has been set.
//
// This deviates from y-protocols, which silently no-ops if the local
// state is null — the unconditional initialization is intentional and
// matches the way callers typically use awareness in collaborative
// editors.
//
// The local state must be a JSON object for the merge to succeed;
// SetLocalStateField returns an error if the existing state is a
// scalar or array.
func (a *Awareness) SetLocalStateField(field string, value any) error {
	a.mu.Lock()
	raw := cloneRaw(a.states[a.clientID])
	a.mu.Unlock()

	current := map[string]any{}
	if raw != nil {
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("awareness: local state is not a JSON object: %w", err)
		}
	}

	current[field] = value

	return a.SetLocalState(current)
}

// RemoveStates removes the given clients from local view and records
// the removal so subsequent Encode / EncodeUpdate calls broadcast it.
// If clientID is this participant's own, the local clock is bumped so
// peers do not reinstate stale presence.
//
// Matches y-protocols/awareness.removeAwarenessStates.
func (a *Awareness) RemoveStates(clientIDs []uint64, origin any) AwarenessChange {
	a.mu.Lock()

	var removed []uint64

	now := time.Now()

	for _, cid := range clientIDs {
		if _, ok := a.states[cid]; !ok {
			continue
		}

		delete(a.states, cid)

		m := a.metas[cid]
		if cid == a.clientID {
			m.clock++
		}

		m.lastUpdated = now
		a.metas[cid] = m
		removed = append(removed, cid)
	}

	handlers := a.snapshotHandlersLocked()
	a.mu.Unlock()

	change := AwarenessChange{Removed: removed}
	if !change.Empty() {
		emitAwareness(handlers, change, origin)
	}

	return change
}

// Encode produces an update covering every client this Awareness
// knows about. Use this to bootstrap a peer.
func (a *Awareness) Encode() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()

	cids := make([]uint64, 0, len(a.states))
	for cid := range a.states {
		cids = append(cids, cid)
	}

	return a.encodeLocked(cids)
}

// EncodeUpdate produces an update covering only the listed clients.
// Clients we have no state for are encoded as null with the clock the
// Awareness last saw for them (zero if the client is unknown), which
// peers interpret as removal.
func (a *Awareness) EncodeUpdate(clientIDs []uint64) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.encodeLocked(clientIDs)
}

// ApplyUpdate merges an update produced by another Awareness (goyjs
// or y-protocols). The acceptance rule is the y-protocols rule:
// accept an entry when the incoming clock is strictly higher than the
// recorded clock, or when the clocks are equal, the incoming state is
// null, and we still hold a state for that client (so a peer can
// override our cache of its presence).
//
// A null state for our own clientID is treated as defensive: we
// preserve the local state and bump our clock instead of removing it.
func (a *Awareness) ApplyUpdate(update []byte, origin any) error {
	d := lib0.NewDecoder(update)

	count, err := d.ReadVarUint()
	if err != nil {
		return fmt.Errorf("awareness: read count: %w", err)
	}

	now := time.Now()

	a.mu.Lock()

	var added, updated, removed []uint64

	for i := uint64(0); i < count; i++ {
		cid, err := d.ReadVarUint()
		if err != nil {
			a.mu.Unlock()

			return fmt.Errorf("awareness: entry %d clientID: %w", i, err)
		}

		clock, err := d.ReadVarUint()
		if err != nil {
			a.mu.Unlock()

			return fmt.Errorf("awareness: entry %d clock: %w", i, err)
		}

		stateStr, err := d.ReadVarString()
		if err != nil {
			a.mu.Unlock()

			return fmt.Errorf("awareness: entry %d state: %w", i, err)
		}

		// A state is stored as json.RawMessage and handed to callers
		// to unmarshal, so it has to be valid JSON before it goes in
		// the map: y-protocols parses here and rejects the update, and
		// one peer's malformed frame must not make States unusable for
		// every reader of the document.
		if stateStr != jsonNull && !json.Valid([]byte(stateStr)) {
			a.mu.Unlock()

			return fmt.Errorf("awareness: entry %d state is not valid JSON", i)
		}

		meta, hadMeta := a.metas[cid]
		_, hadState := a.states[cid]
		isNull := stateStr == jsonNull
		currClock := meta.clock

		accept := clock > currClock || (clock == currClock && isNull && hadState)
		if !accept {
			continue
		}

		switch {
		case isNull && cid == a.clientID && hadState:
			// Peer believes our local state is gone; bump our
			// clock so we eventually overwrite its view.
			clock++
		case isNull:
			delete(a.states, cid)
		default:
			a.states[cid] = json.RawMessage(stateStr)
		}

		a.metas[cid] = awarenessMeta{clock: clock, lastUpdated: now}

		switch {
		case !hadMeta && !isNull:
			added = append(added, cid)
		case hadMeta && isNull:
			removed = append(removed, cid)
		case !isNull:
			updated = append(updated, cid)
		}
	}

	handlers := a.snapshotHandlersLocked()
	a.mu.Unlock()

	change := AwarenessChange{Added: added, Updated: updated, Removed: removed}
	if !change.Empty() {
		emitAwareness(handlers, change, origin)
	}

	return nil
}

// Subscribe registers a change handler and returns an unsubscribe
// function. Handlers are invoked outside the internal mutex, so they
// may safely call back into Awareness.
func (a *Awareness) Subscribe(h AwarenessHandler) func() {
	if h == nil {
		return func() {}
	}

	id := nextAwarenessHandlerID.Add(1)

	a.mu.Lock()
	a.handlers = append(a.handlers, awarenessHandlerEntry{id: id, fn: h})
	a.mu.Unlock()

	return func() {
		a.mu.Lock()
		for i, eh := range a.handlers {
			if eh.id == id {
				a.handlers = append(a.handlers[:i], a.handlers[i+1:]...)

				break
			}
		}
		a.mu.Unlock()
	}
}

// applyLocalLocked must be called with a.mu held.
func (a *Awareness) applyLocalLocked(raw json.RawMessage) AwarenessChange {
	cid := a.clientID
	prev, hadPrev := a.states[cid]
	_ = prev

	var newClock uint64
	if m, ok := a.metas[cid]; ok {
		newClock = m.clock + 1
	}

	if raw == nil {
		delete(a.states, cid)
	} else {
		a.states[cid] = raw
	}

	a.metas[cid] = awarenessMeta{clock: newClock, lastUpdated: time.Now()}

	switch {
	case raw == nil:
		if hadPrev {
			return AwarenessChange{Removed: []uint64{cid}}
		}

		return AwarenessChange{}
	case !hadPrev:
		return AwarenessChange{Added: []uint64{cid}}
	default:
		return AwarenessChange{Updated: []uint64{cid}}
	}
}

func (a *Awareness) encodeLocked(clientIDs []uint64) []byte {
	var e lib0.Encoder
	e.WriteVarUint(uint64(len(clientIDs)))

	for _, cid := range clientIDs {
		state := a.states[cid]
		clock := a.metas[cid].clock
		e.WriteVarUint(cid)
		e.WriteVarUint(clock)

		if state == nil {
			e.WriteVarString(jsonNull)
		} else {
			e.WriteVarString(string(state))
		}
	}

	return e.Bytes()
}

func (a *Awareness) snapshotHandlersLocked() []awarenessHandlerEntry {
	out := make([]awarenessHandlerEntry, len(a.handlers))
	copy(out, a.handlers)

	return out
}

func emitAwareness(handlers []awarenessHandlerEntry, change AwarenessChange, origin any) {
	for _, h := range handlers {
		h.fn(change, origin)
	}
}

func marshalAwarenessState(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}

	if raw, ok := v.(json.RawMessage); ok {
		if len(raw) == 0 || isJSONNull(raw) {
			return nil, nil
		}

		if !json.Valid(raw) {
			return nil, errors.New("awareness: invalid JSON state")
		}

		return cloneRaw(raw), nil
	}

	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("awareness: marshal state: %w", err)
	}

	if isJSONNull(b) {
		return nil, nil
	}

	return json.RawMessage(b), nil
}

func isJSONNull(raw json.RawMessage) bool {
	return string(raw) == jsonNull
}

func cloneRaw(r json.RawMessage) json.RawMessage {
	if r == nil {
		return nil
	}

	c := make(json.RawMessage, len(r))
	copy(c, r)

	return c
}
