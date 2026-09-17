package goyjs

// #include <stdlib.h>
// #include "libyrs.h"
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"
)

// ApplyError is returned by ApplyUpdateV1 / ApplyUpdateV2 when yffi
// reports a non-zero status decoding the update.
type ApplyError struct {
	// Code is the raw yffi ERR_CODE_* value.
	Code int
}

func (e *ApplyError) Error() string {
	return fmt.Sprintf("goyjs: apply update failed (yffi err code %d: %s)", e.Code, applyErrName(e.Code))
}

func applyErrName(code int) string {
	switch code {
	case 1:
		return "IO"
	case 2:
		return "VAR_INT"
	case 3:
		return "EOS"
	case 4:
		return "UNEXPECTED_VALUE"
	case 5:
		return "INVALID_JSON"
	case 6:
		return "OTHER"
	case 7:
		return "NOT_ENOUGH_MEMORY"
	case 8:
		return "TYPE_MISMATCH"
	case 9:
		return "CUSTOM_OR_INVALID_PARENT"
	default:
		return "unknown"
	}
}

// ErrEmptyUpdate is returned when ApplyUpdate* is called with no bytes.
// yffi rejects empty buffers; the binding makes the error explicit.
var ErrEmptyUpdate = errors.New("goyjs: empty update")

// ApplyUpdateV1 applies a lib0 v1 encoded update to the document.
func (d *Doc) ApplyUpdateV1(update []byte) error {
	if len(update) == 0 {
		return ErrEmptyUpdate
	}

	var rc C.uint8_t

	d.withWriteTxn(nil, func(txn *C.YTransaction) {
		rc = C.ytransaction_apply(
			txn,
			(*C.char)(unsafe.Pointer(&update[0])),
			C.uint32_t(len(update)),
		)
		runtime.KeepAlive(update)
	})

	if rc != 0 {
		return &ApplyError{Code: int(rc)}
	}

	return nil
}

// ApplyUpdateV2 applies a lib0 v2 encoded update to the document.
func (d *Doc) ApplyUpdateV2(update []byte) error {
	if len(update) == 0 {
		return ErrEmptyUpdate
	}

	var rc C.uint8_t

	d.withWriteTxn(nil, func(txn *C.YTransaction) {
		rc = C.ytransaction_apply_v2(
			txn,
			(*C.char)(unsafe.Pointer(&update[0])),
			C.uint32_t(len(update)),
		)
		runtime.KeepAlive(update)
	})

	if rc != 0 {
		return &ApplyError{Code: int(rc)}
	}

	return nil
}

// StateVectorV1 returns the document's state vector encoded with lib0 v1.
func (d *Doc) StateVectorV1() []byte {
	var out []byte

	d.withReadTxn(func(txn *C.YTransaction) {
		var cLen C.uint32_t
		cBuf := C.ytransaction_state_vector_v1(txn, &cLen)
		out = goBytesFromC(cBuf, cLen)
		C.ybinary_destroy(cBuf, cLen)
	})

	return out
}

// EncodeStateV1 returns the full document state as a lib0 v1 update.
func (d *Doc) EncodeStateV1() []byte {
	return d.EncodeDiffV1(nil)
}

// EncodeStateV2 returns the full document state as a lib0 v2 update.
func (d *Doc) EncodeStateV2() []byte {
	return d.EncodeDiffV2(nil)
}

// EncodeDiffV1 returns a lib0 v1 update containing every operation in the
// document not represented by the supplied state vector. Pass nil to get
// the full state.
func (d *Doc) EncodeDiffV1(sv []byte) []byte {
	return d.encodeDiff(sv, false)
}

// EncodeDiffV2 returns a lib0 v2 update containing every operation in the
// document not represented by the supplied state vector. Pass nil to get
// the full state.
func (d *Doc) EncodeDiffV2(sv []byte) []byte {
	return d.encodeDiff(sv, true)
}

func (d *Doc) encodeDiff(sv []byte, v2 bool) []byte {
	var (
		svPtr *C.char
		svLen C.uint32_t
		out   []byte
	)

	if len(sv) > 0 {
		svPtr = (*C.char)(unsafe.Pointer(&sv[0]))
		svLen = C.uint32_t(len(sv))
	}

	d.withReadTxn(func(txn *C.YTransaction) {
		var (
			cLen C.uint32_t
			cBuf *C.char
		)

		if v2 {
			cBuf = C.ytransaction_state_diff_v2(txn, svPtr, svLen, &cLen)
		} else {
			cBuf = C.ytransaction_state_diff_v1(txn, svPtr, svLen, &cLen)
		}

		runtime.KeepAlive(sv)
		out = goBytesFromC(cBuf, cLen)
		C.ybinary_destroy(cBuf, cLen)
	})

	return out
}

func goBytesFromC(buf *C.char, length C.uint32_t) []byte {
	if buf == nil || length == 0 {
		return nil
	}
	return C.GoBytes(unsafe.Pointer(buf), C.int(length))
}
