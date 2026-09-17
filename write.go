package goyjs

// Write helpers.
//
// A collaborative editing service does not produce Yjs updates - that
// role belongs to clients - but seeding a document and driving a test
// both need a way to. These methods cover the smallest useful surface:
// strings, nested maps and nested arrays into root types.
//
// Every write is one call into the module, which opens and commits its
// own yrs transaction around it and creates the root if the document
// has not seen it. A missing root is therefore never an error here.

// WriteTxn holds the document's mutex until Commit, so a sequence of
// reads and writes by its holder sees no interleaving from other
// goroutines. Nothing crosses to the module for it: each write method
// opens and commits its own yrs transaction, and none of them takes a
// WriteTxn, so a holder that calls one deadlocks on its own lock, as
// under the cgo binding. The origin is recorded and unused.
type WriteTxn struct {
	doc    *Doc
	origin []byte
	open   bool
}

// NewWriteTxn opens a write transaction. Commit it (or pair with
// defer) to release the document.
func (d *Doc) NewWriteTxn(origin []byte) *WriteTxn {
	d.txMu.Lock()

	if d.inst == nil {
		d.txMu.Unlock()
		panic("goyjs: use of a closed Doc")
	}

	return &WriteTxn{doc: d, origin: append([]byte(nil), origin...), open: true}
}

// Commit releases the transaction. Safe to call more than once.
func (t *WriteTxn) Commit() {
	if !t.open {
		return
	}

	t.open = false
	t.doc.txMu.Unlock()
}

// MapSetString sets a key in the named root YMap to a string value.
func (d *Doc) MapSetString(name, key, value string) error {
	return d.MapSet(name, key, String(value))
}

// MapDelete removes a key from the named root YMap. A missing key, or
// a root the document has never seen, is a no-op, so callers need not
// special-case the "remove on disconnect after the entry has already
// been cleared elsewhere" race.
func (d *Doc) MapDelete(name, key string) error {
	return d.locked(func(in *instance) error {
		root, rootLen, err := in.putString(name)
		if err != nil {
			return err
		}

		defer in.free(root, rootLen)

		k, kLen, err := in.putString(key)
		if err != nil {
			return err
		}

		defer in.free(k, kLen)

		return in.status("map_delete", in.mapDelete,
			uint64(in.handle), uint64(root), uint64(rootLen), uint64(k), uint64(kLen), 0, 0)
	})
}

// ArrayPushString appends a string value to the named root YArray.
func (d *Doc) ArrayPushString(name, value string) error {
	return d.ArrayPush(name, String(value))
}

// Input is the recursive value type accepted by MapSet and ArrayPush.
// Construct values with String, MapValue and ArrayValue.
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

// MapValue wraps a map of nested Inputs as a YMap-valued Input. The
// keys become YMap keys; yjs maps are unordered.
func MapValue(entries map[string]Input) Input {
	return Input{kind: inputMap, mapV: entries}
}

// ArrayValue wraps a slice of nested Inputs as a YArray-valued Input.
func ArrayValue(items ...Input) Input {
	return Input{kind: inputArray, arrV: items}
}

// MapSet sets root[key] to value, replacing any prior value at that
// key. value may be a String, MapValue or ArrayValue and is
// materialised recursively into the document as YMap and YArray
// shared types, which is what a yjs client sees as nested Y.Map and
// Y.Array.
func (d *Doc) MapSet(root, key string, value Input) error {
	encoded := encodeInput(value)

	return d.locked(func(in *instance) error {
		r, rLen, err := in.putString(root)
		if err != nil {
			return err
		}

		defer in.free(r, rLen)

		k, kLen, err := in.putString(key)
		if err != nil {
			return err
		}

		defer in.free(k, kLen)

		v, vLen, err := in.put(encoded)
		if err != nil {
			return err
		}

		defer in.free(v, vLen)

		return in.status("map_set", in.mapSet,
			uint64(in.handle), uint64(r), uint64(rLen), uint64(k), uint64(kLen), uint64(v), uint64(vLen), 0, 0)
	})
}

// ArrayPush appends value to the named root YArray. See MapSet for
// how value is materialised.
func (d *Doc) ArrayPush(root string, value Input) error {
	encoded := encodeInput(value)

	return d.locked(func(in *instance) error {
		r, rLen, err := in.putString(root)
		if err != nil {
			return err
		}

		defer in.free(r, rLen)

		v, vLen, err := in.put(encoded)
		if err != nil {
			return err
		}

		defer in.free(v, vLen)

		return in.status("array_push", in.arrayPush,
			uint64(in.handle), uint64(r), uint64(rLen), uint64(v), uint64(vLen), 0, 0)
	})
}
