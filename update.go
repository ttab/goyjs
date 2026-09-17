package goyjs

import (
	"errors"
	"fmt"
)

// ApplyError is returned by ApplyUpdateV1 and ApplyUpdateV2 when the
// module refuses an update: it does not decode, or it decodes but
// cannot be integrated.
type ApplyError struct {
	// Code is the module's status code for the failure: 3 (DECODE)
	// when the bytes are not an update in the requested encoding, 4
	// (APPLY) when they are but cannot be integrated, 5
	// (OUT_OF_MEMORY) when the decoder could not allocate. See
	// docs/abi.md, "Errors".
	//
	// It is there to be logged, not switched on. The numbers belong to
	// the module ABI, which is private to this package and renumbers
	// with it; Error() already names the code. Every value means the
	// same thing to a caller - this update is not going in - so branch
	// on the *ApplyError type, and on ErrEmptyUpdate.
	Code int
	// Message is yrs's account of the failure.
	Message string
}

func (e *ApplyError) Error() string {
	return fmt.Sprintf("goyjs: apply update failed (%s: %s)", codeName(e.Code), e.Message)
}

// ErrEmptyUpdate is returned when ApplyUpdate* is called with no bytes.
// An empty buffer is not an update; the binding says so before the
// module has to.
var ErrEmptyUpdate = errors.New("goyjs: empty update")

// ApplyUpdateV1 applies a lib0 v1 encoded update to the document.
//
// A malformed update is an *ApplyError. A yrs panic during decoding or
// integration is a *TrapError, after which the Doc is unusable.
func (d *Doc) ApplyUpdateV1(update []byte) error {
	if len(update) == 0 {
		return ErrEmptyUpdate
	}

	return d.apply("apply_v1", update, false)
}

// ApplyUpdateV2 applies a lib0 v2 encoded update to the document. See
// ApplyUpdateV1 for the errors.
func (d *Doc) ApplyUpdateV2(update []byte) error {
	if len(update) == 0 {
		return ErrEmptyUpdate
	}

	return d.apply("apply_v2", update, true)
}

func (d *Doc) apply(op string, update []byte, v2 bool) error {
	return d.locked(func(in *instance) error {
		ptr, n, err := in.put(update)
		if err != nil {
			return err
		}

		defer in.free(ptr, n)

		fn := in.applyV1
		if v2 {
			fn = in.applyV2
		}

		err = in.status(op, fn, uint64(in.handle), uint64(ptr), uint64(n))

		var mErr *moduleError
		if errors.As(err, &mErr) {
			return &ApplyError{Code: mErr.code, Message: mErr.message}
		}

		return err
	})
}

// StateVectorV1 returns the document's state vector encoded with lib0
// v1. There is only one state vector encoding; the v2 update format
// uses the same one.
func (d *Doc) StateVectorV1() []byte {
	return d.mustBuffer(func(in *instance) ([]byte, error) {
		return in.buffer("state_vector", in.stateVector, uint64(in.handle))
	})
}

// EncodeStateV1 returns the full document state as a lib0 v1 update.
func (d *Doc) EncodeStateV1() []byte {
	return d.mustBuffer(func(in *instance) ([]byte, error) {
		return in.buffer("encode_state_v1", in.encodeStateV1, uint64(in.handle))
	})
}

// EncodeStateV2 returns the full document state as a lib0 v2 update.
func (d *Doc) EncodeStateV2() []byte {
	return d.mustBuffer(func(in *instance) ([]byte, error) {
		return in.buffer("encode_state_v2", in.encodeStateV2, uint64(in.handle))
	})
}

// EncodeDiffV1 returns a lib0 v1 update containing every operation in
// the document not represented by the supplied state vector. Pass nil
// to get the full state.
//
// A state vector that does not decode panics with the module's error:
// the vector came from a peer's StateVectorV1 or yjs's
// encodeStateVector, and anything else is a caller bug.
func (d *Doc) EncodeDiffV1(sv []byte) []byte {
	return d.diff("diff_v1", sv, false)
}

// EncodeDiffV2 returns a lib0 v2 update containing every operation in
// the document not represented by the supplied state vector. Pass nil
// to get the full state. See EncodeDiffV1 for the state vector
// contract.
func (d *Doc) EncodeDiffV2(sv []byte) []byte {
	return d.diff("diff_v2", sv, true)
}

func (d *Doc) diff(op string, sv []byte, v2 bool) []byte {
	return d.mustBuffer(func(in *instance) ([]byte, error) {
		ptr, n, err := in.put(sv)
		if err != nil {
			return nil, err
		}

		defer in.free(ptr, n)

		fn := in.diffV1
		if v2 {
			fn = in.diffV2
		}

		return in.buffer(op, fn, uint64(in.handle), uint64(ptr), uint64(n))
	})
}

// mustBuffer runs a buffer-producing call under txMu. The methods it
// serves return no error, so a failure - a trap, or a state vector the
// module cannot read - panics with the error; both are conditions the
// cgo binding could not report at all.
func (d *Doc) mustBuffer(fn func(in *instance) ([]byte, error)) []byte {
	var out []byte

	err := d.locked(func(in *instance) error {
		var err error

		out, err = fn(in)

		return err
	})
	if err != nil {
		panic(err)
	}

	return out
}
