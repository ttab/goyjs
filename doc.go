// Package goyjs is Yjs for Go: yrs, the Rust port of Yjs, compiled to
// WebAssembly and run under wazero, so the package is pure Go to its
// consumers. The scope is what a Yjs participant needs on the server
// side: Y.Doc lifecycle, update apply and encode in lib0 v1 and v2,
// state vectors and diffs, a walk over the document - YMap and YArray
// entries, and the rich types as deltas, attributes and children -
// writes of every one of those kinds as batches, each applied in one
// transaction, relative positions - a place in a text that stays the
// same place while peers edit around it, in both encodings yjs
// defines - and the awareness protocol.
//
// Every index and length on a text is in UTF-16 code units, the unit
// yjs counts; UTF16Len measures a Go string in it.
//
// One wasm instance serves one Doc. The instance is single-threaded,
// so every call into it goes through the Doc's mutex; goroutines may
// share a *Doc and will queue on that mutex. Close drops the instance,
// which is how its memory comes back - wasm linear memory only grows.
//
// A yrs panic is a wasm trap, which the runtime returns as an error
// rather than taking the process down. It surfaces as a *TrapError
// from the call that caused it, or as a panic carrying one from the
// methods that return no error, and the Doc is dead afterwards.
package goyjs

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/tetratelabs/wazero/api"
)

// Doc is a Yjs document (Y.Doc in Yjs terminology), backed by its own
// wasm instance.
//
// Concurrent access is serialised internally: a wasm instance is
// single-threaded, and the binding funnels every call through a mutex.
// A ReadTxn holds that mutex until it is committed, so nothing else
// can touch the document while one is open.
type Doc struct {
	// txMu serialises calls into the instance. A ReadTxn holds it for
	// its lifetime.
	txMu sync.Mutex

	// reading is the open ReadTxn, if any. Reads that take no
	// transaction argument - Array.Len - go through it when the
	// caller has one open, instead of deadlocking on txMu.
	reading atomic.Pointer[ReadTxn]

	// closeMu guards Close so it runs once and waits for any in-flight
	// call before dropping the instance. closed is set under it and is
	// atomic so ClientID can refuse a closed Doc without taking any
	// mutex.
	closeMu sync.Mutex
	closed  atomic.Bool
	inst    *instance
	cleanup runtime.Cleanup

	// clientID is read from the module once, when the document is
	// created, so ClientID needs no call into the instance and no
	// mutex: it is the one Doc method safe to call from inside a
	// ReadTxn or a WriteTxn.
	clientID uint64
}

// New creates a Y.Doc with a yrs-assigned client ID.
//
// Call Close when finished. A cleanup drops the instance if a Doc is
// collected unclosed, as a safety net; it should not be relied on,
// because until it runs the instance's memory is held.
//
// New panics if the embedded module cannot be loaded or instantiated.
// The module is a build artifact checked at load, so that is a broken
// build or an exhausted machine, not a condition to handle.
func New() *Doc {
	return newDoc(0)
}

// NewWithClientID creates a Y.Doc with the supplied client ID.
//
// IDs are 53-bit, so they survive a JavaScript number; NewWithClientID
// panics for a larger one, because yrs would silently mask it and the
// ID would read back different. Two clients sharing an ID and
// producing updates concurrently corrupt the document; choose IDs
// accordingly. An ID of 0 asks yrs to generate one, as New does.
func NewWithClientID(id uint64) *Doc {
	return newDoc(id)
}

func newDoc(clientID uint64) *Doc {
	inst, err := newInstance(clientID)
	if err != nil {
		panic(fmt.Sprintf("goyjs: create document: %v", err))
	}

	// A fixed property of the document, read once so ClientID never
	// has to take the mutex.
	id, err := inst.call("doc_client_id", inst.docClientID, uint64(inst.handle))
	if err != nil {
		inst.close()
		panic(fmt.Sprintf("goyjs: create document: %v", err))
	}

	d := &Doc{inst: inst, clientID: id}

	// The cleanup closes the module directly: it must not reach the
	// Doc, or the Doc would never become unreachable.
	d.cleanup = runtime.AddCleanup(d, func(mod api.Module) {
		_ = mod.Close(context.Background())
	}, inst.mod)

	return d
}

// Close drops the document's wasm instance and returns its memory.
// Safe to call more than once. Using the Doc, or a Map, Array or
// transaction obtained from it, after Close panics.
func (d *Doc) Close() {
	d.closeMu.Lock()
	defer d.closeMu.Unlock()

	if d.closed.Load() {
		return
	}

	d.closed.Store(true)
	d.cleanup.Stop()

	// Serialise against any in-flight call or open transaction.
	d.txMu.Lock()
	defer d.txMu.Unlock()

	d.inst.close()
	d.inst = nil
}

// ClientID returns the document's client ID. It is a fixed property of
// the document, read from the module when the Doc was created, so the
// call takes no mutex and makes no call into the instance: it is safe
// from inside a ReadTxn or a WriteTxn, where every other Doc method
// that is not a handle constructor would deadlock. Like every other
// method it panics on a closed Doc.
func (d *Doc) ClientID() uint64 {
	if d.closed.Load() {
		panic("goyjs: use of a closed Doc")
	}

	return d.clientID
}

// live returns the instance for a call made under txMu, panicking if
// the Doc has been closed. Using a closed Doc is a caller error with
// no sensible return value, so it panics with a message that says
// exactly that.
func (d *Doc) live() *instance {
	if d.inst == nil {
		panic("goyjs: use of a closed Doc")
	}

	return d.inst
}

// locked runs fn with the instance under txMu.
func (d *Doc) locked(fn func(in *instance) error) error {
	d.txMu.Lock()
	defer d.txMu.Unlock()

	return fn(d.live())
}
