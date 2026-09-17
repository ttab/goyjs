package goyjs

// #include <stdlib.h>
// #include "libyrs.h"
import "C"

import (
	"runtime"
	"sync"
	"unsafe"
)

// Doc is a y-crdt document handle (Y.Doc in Yjs terminology).
//
// Concurrent access is serialized internally: yffi requires that at most
// one transaction is active per document at any time, and the binding
// enforces that with a sync.Mutex. Multiple goroutines may share a *Doc
// safely; they will queue on the mutex around each transaction.
type Doc struct {
	// txMu guards transaction lifecycle. yffi panics (or worse) if a
	// second transaction is opened on a doc that already has one
	// outstanding, so all txn opens/commits go through this mutex.
	txMu sync.Mutex

	// closeMu guards Close so it can only run once and so it can wait
	// for any in-flight transaction to commit before destroying the
	// underlying YDoc.
	closeMu sync.Mutex
	closed  bool
	ptr     *C.YDoc
}

// New creates a new Y.Doc with a yrs-assigned client ID.
//
// The caller must invoke Close() when finished; a finalizer is set as a
// safety net but should not be relied on.
func New() *Doc {
	return newDocFromPtr(C.ydoc_new())
}

// NewWithClientID creates a new Y.Doc with the supplied client ID.
//
// Two clients sharing the same ID and producing updates concurrently will
// corrupt the document; choose IDs accordingly.
func NewWithClientID(id uint64) *Doc {
	opts := C.yoptions()
	opts.id = C.uint64_t(id)

	return newDocFromPtr(C.ydoc_new_with_options(opts))
}

func newDocFromPtr(p *C.YDoc) *Doc {
	d := &Doc{ptr: p}
	runtime.SetFinalizer(d, func(x *Doc) { x.Close() })

	return d
}

// Close releases the underlying YDoc. Safe to call more than once.
func (d *Doc) Close() {
	d.closeMu.Lock()
	defer d.closeMu.Unlock()
	if d.closed {
		return
	}
	d.closed = true
	runtime.SetFinalizer(d, nil)
	// Serialize against any in-flight transaction.
	d.txMu.Lock()
	C.ydoc_destroy(d.ptr)
	d.ptr = nil
	d.txMu.Unlock()
}

// ClientID returns the document's client ID.
func (d *Doc) ClientID() uint64 {
	return uint64(C.ydoc_id(d.ptr))
}

// Clone duplicates the document's state into a new Doc instance.
func (d *Doc) Clone() *Doc {
	return newDocFromPtr(C.ydoc_clone(d.ptr))
}

// withReadTxn runs fn inside a read transaction, committing it before
// returning. The transaction is freed even if fn panics.
func (d *Doc) withReadTxn(fn func(txn *C.YTransaction)) {
	d.txMu.Lock()
	defer d.txMu.Unlock()

	txn := C.ydoc_read_transaction(d.ptr)
	defer C.ytransaction_commit(txn)

	fn(txn)
}

// withWriteTxn runs fn inside a write transaction with the provided
// origin tag (may be nil/empty), committing it before returning.
func (d *Doc) withWriteTxn(origin []byte, fn func(txn *C.YTransaction)) {
	d.txMu.Lock()
	defer d.txMu.Unlock()

	var (
		oPtr *C.char
		oLen C.uint32_t
	)

	if len(origin) > 0 {
		oPtr = (*C.char)(unsafe.Pointer(&origin[0]))
		oLen = C.uint32_t(len(origin))
	}

	txn := C.ydoc_write_transaction(d.ptr, oLen, oPtr)
	defer C.ytransaction_commit(txn)

	fn(txn)
	// Pin origin for the lifetime of the call.
	runtime.KeepAlive(origin)
}
