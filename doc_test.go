package goyjs

import (
	"errors"
	"testing"
	"time"
)

// TestRoundTripEmpty verifies that a fresh Doc can encode and re-decode
// its (empty) state. This is the smallest possible end-to-end exercise
// of the wasm boundary: it does not depend on the Node helper.
func TestRoundTripEmpty(t *testing.T) {
	a := New()
	defer a.Close()

	sv := a.StateVectorV1()
	if len(sv) == 0 {
		t.Fatal("StateVectorV1 returned empty for new doc")
	}

	state := a.EncodeStateV1()
	if state == nil {
		t.Fatal("EncodeStateV1 returned nil for new doc")
	}

	b := New()
	defer b.Close()

	if err := b.ApplyUpdateV1(state); err != nil {
		t.Fatalf("ApplyUpdateV1 on empty state: %v", err)
	}

	if sv2 := b.StateVectorV1(); len(sv2) == 0 {
		t.Fatal("state vector of recipient is empty")
	}
}

// TestApplyEmptyUpdateRejected ensures we surface ErrEmptyUpdate rather
// than handing the module an empty buffer to refuse.
func TestApplyEmptyUpdateRejected(t *testing.T) {
	d := New()
	defer d.Close()

	if err := d.ApplyUpdateV1(nil); !errors.Is(err, ErrEmptyUpdate) {
		t.Fatalf("ApplyUpdateV1(nil) returned %v, want ErrEmptyUpdate", err)
	}

	if err := d.ApplyUpdateV2(nil); !errors.Is(err, ErrEmptyUpdate) {
		t.Fatalf("ApplyUpdateV2(nil) returned %v, want ErrEmptyUpdate", err)
	}
}

// TestClientID verifies that the explicit-ID constructor round-trips,
// and that ClientID answers from inside a write scope, since it takes
// no mutex and reads nothing from the instance.
func TestClientID(t *testing.T) {
	d := NewWithClientID(424242)
	defer d.Close()

	if got := d.ClientID(); got != 424242 {
		t.Fatalf("ClientID = %d, want 424242", got)
	}

	answered := make(chan uint64, 1)

	go func() {
		_ = d.Write(func(*WriteTxn) error {
			answered <- d.ClientID()

			return nil
		})
	}()

	select {
	case got := <-answered:
		if got != 424242 {
			t.Errorf("ClientID inside a scope = %d, want 424242", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ClientID inside a write scope did not return")
	}
}
