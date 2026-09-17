package goyjs

// #include <stdlib.h>
// #include "libyrs.h"
import "C"

import (
	"runtime"
	"unsafe"
)

// Write helpers.
//
// The production collab service does not produce Yjs updates — the
// design assigns that role exclusively to clients. These methods
// exist so the integration tests can generate updates locally
// without spinning up the Node helper for every assertion. They
// cover the smallest useful surface (string scalars in YMap and
// YArray) and are intentionally not exhaustive.

// WriteTxn opens a write transaction on the document. The caller
// must invoke Commit when done.
type WriteTxn struct {
	doc *Doc
	txn *C.YTransaction
}

// NewWriteTxn opens a write transaction. Commit it (or pair with
// defer) to release.
func (d *Doc) NewWriteTxn(origin []byte) *WriteTxn {
	d.txMu.Lock()
	var (
		oPtr *C.char
		oLen C.uint32_t
	)
	if len(origin) > 0 {
		oPtr = (*C.char)(unsafe.Pointer(&origin[0]))
		oLen = C.uint32_t(len(origin))
	}
	txn := C.ydoc_write_transaction(d.ptr, oLen, oPtr)
	runtime.KeepAlive(origin)
	return &WriteTxn{doc: d, txn: txn}
}

// Commit releases the transaction.
func (t *WriteTxn) Commit() {
	if t.txn == nil {
		return
	}
	C.ytransaction_commit(t.txn)
	t.txn = nil
	t.doc.txMu.Unlock()
}

// MapSetString sets a YMap key to a string value. The receiver is
// the root map's name; in production code clients perform this kind
// of mutation via yjs in the browser.
func (d *Doc) MapSetString(name, key, value string) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	d.txMu.Lock()
	m := C.ymap(d.ptr, cName)
	d.txMu.Unlock()
	if m == nil {
		return nil
	}

	cKey := C.CString(key)
	defer C.free(unsafe.Pointer(cKey))
	cValue := C.CString(value)
	defer C.free(unsafe.Pointer(cValue))

	t := d.NewWriteTxn(nil)
	defer t.Commit()

	yval := C.yinput_string(cValue)
	C.ymap_insert(m, t.txn, cKey, &yval)
	return nil
}

// MapDelete removes a key from the named root YMap. Missing keys
// are a no-op so callers don't have to special-case the "remove on
// disconnect after the entry has already been cleared elsewhere"
// race.
func (d *Doc) MapDelete(name, key string) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	d.txMu.Lock()
	m := C.ymap(d.ptr, cName)
	d.txMu.Unlock()

	if m == nil {
		return nil
	}

	cKey := C.CString(key)
	defer C.free(unsafe.Pointer(cKey))

	t := d.NewWriteTxn(nil)
	defer t.Commit()

	C.ymap_remove(m, t.txn, cKey)

	return nil
}

// ArrayPushString appends a string value to the named YArray.
func (d *Doc) ArrayPushString(name, value string) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	d.txMu.Lock()
	a := C.yarray(d.ptr, cName)
	d.txMu.Unlock()
	if a == nil {
		return nil
	}

	cValue := C.CString(value)
	defer C.free(unsafe.Pointer(cValue))

	t := d.NewWriteTxn(nil)
	defer t.Commit()

	yval := C.yinput_string(cValue)
	idx := C.yarray_len(a)
	C.yarray_insert_range(a, t.txn, idx, &yval, 1)
	return nil
}

// Input is the recursive value type accepted by MapSet and
// ArrayPush. Construct values via String, MapValue, ArrayValue.
type Input struct {
	kind inputKind
	str  string
	mapV map[string]Input
	arrV []Input
}

type inputKind int

const (
	inputString inputKind = iota
	inputMap
	inputArray
)

// String wraps a string scalar as an Input.
func String(v string) Input { return Input{kind: inputString, str: v} }

// MapValue wraps a map of nested Inputs as a YMap-valued Input.
// Keys become YMap keys in iteration order (undefined; yjs maps
// are unordered).
func MapValue(entries map[string]Input) Input {
	return Input{kind: inputMap, mapV: entries}
}

// ArrayValue wraps a slice of nested Inputs as a YArray-valued
// Input.
func ArrayValue(items ...Input) Input {
	return Input{kind: inputArray, arrV: items}
}

// MapSet sets root[key] to value, replacing any prior value at that
// key. value may be a String, MapValue or ArrayValue and is
// recursively materialized into the y-crdt tree.
func (d *Doc) MapSet(root, key string, value Input) error {
	cName := C.CString(root)
	defer C.free(unsafe.Pointer(cName))
	d.txMu.Lock()
	m := C.ymap(d.ptr, cName)
	d.txMu.Unlock()
	if m == nil {
		return nil
	}

	cKey := C.CString(key)
	defer C.free(unsafe.Pointer(cKey))

	t := d.NewWriteTxn(nil)
	defer t.Commit()

	yval, frees := buildYInput(value)
	defer runAll(frees)
	C.ymap_insert(m, t.txn, cKey, &yval)
	return nil
}

// ArrayPush appends value to the named root YArray.
func (d *Doc) ArrayPush(root string, value Input) error {
	cName := C.CString(root)
	defer C.free(unsafe.Pointer(cName))
	d.txMu.Lock()
	a := C.yarray(d.ptr, cName)
	d.txMu.Unlock()
	if a == nil {
		return nil
	}

	t := d.NewWriteTxn(nil)
	defer t.Commit()

	yval, frees := buildYInput(value)
	defer runAll(frees)
	idx := C.yarray_len(a)
	C.yarray_insert_range(a, t.txn, idx, &yval, 1)
	return nil
}

// buildYInput recursively constructs a yffi YInput from a Go Input
// tree. Returns the YInput value plus a list of cleanup callbacks
// that free the C memory it allocated; callers must invoke them
// after the consuming yffi call returns (yffi reads the YInput
// synchronously and copies its data into the y-crdt tree).
func buildYInput(in Input) (C.YInput, []func()) {
	switch in.kind {
	case inputString:
		cs := C.CString(in.str)
		return C.yinput_string(cs), []func(){func() { C.free(unsafe.Pointer(cs)) }}
	case inputMap:
		n := C.uint32_t(len(in.mapV))
		if n == 0 {
			return C.yinput_ymap(nil, nil, 0), nil
		}
		keysPtr := (**C.char)(C.malloc(C.size_t(n) * C.size_t(unsafe.Sizeof(uintptr(0)))))
		valsPtr := (*C.YInput)(C.malloc(C.size_t(n) * C.size_t(unsafe.Sizeof(C.YInput{}))))
		keys := unsafe.Slice(keysPtr, n)
		vals := unsafe.Slice(valsPtr, n)
		var frees []func()
		i := 0
		for k, child := range in.mapV {
			cs := C.CString(k)
			keys[i] = cs
			childVal, childFrees := buildYInput(child)
			vals[i] = childVal
			frees = append(frees, childFrees...)
			// Capture cs explicitly to avoid loop-variable issues
			// across Go versions.
			csCopy := cs
			frees = append(frees, func() { C.free(unsafe.Pointer(csCopy)) })
			i++
		}
		frees = append(frees, func() {
			C.free(unsafe.Pointer(keysPtr))
			C.free(unsafe.Pointer(valsPtr))
		})
		return C.yinput_ymap(keysPtr, valsPtr, n), frees
	case inputArray:
		n := C.uint32_t(len(in.arrV))
		if n == 0 {
			return C.yinput_yarray(nil, 0), nil
		}
		valsPtr := (*C.YInput)(C.malloc(C.size_t(n) * C.size_t(unsafe.Sizeof(C.YInput{}))))
		vals := unsafe.Slice(valsPtr, n)
		var frees []func()
		for i, item := range in.arrV {
			childVal, childFrees := buildYInput(item)
			vals[i] = childVal
			frees = append(frees, childFrees...)
		}
		frees = append(frees, func() { C.free(unsafe.Pointer(valsPtr)) })
		return C.yinput_yarray(valsPtr, n), frees
	default:
		// Unknown kind — return a JSON null so callers see something
		// rather than panicking inside cgo.
		return C.yinput_null(), nil
	}
}

func runAll(fns []func()) {
	for _, f := range fns {
		f()
	}
}
