# goyjs

Yjs for Go. [yrs](https://github.com/y-crdt/y-crdt), the Rust port of
[Yjs](https://github.com/yjs/yjs), compiled to WebAssembly and run
under [wazero](https://github.com/tetratelabs/wazero), so the module is
pure Go to its consumers: no cgo, no C toolchain, `go build`
cross-compiles it like anything else. The scope is what a Yjs
participant needs on the server side:

- Y.Doc lifecycle.
- Apply and encode updates in lib0 v1 and v2; state vectors and diffs
  for delta sync.
- A read-only walk over the document: `YMap` and `YArray` entries,
  and the rich types in full - a `YText` or `YXmlText` as the delta
  yjs's `toDelta()` yields, embedded nodes and attributes included, a
  `YXmlElement` or `YXmlFragment` as tag, attributes and children -
  alongside the rendered string of each.
- Writes of every kind the walk reads, as batches: a `WriteTxn`
  records text inserts, deletes, formats and deltas, node attributes,
  children, map and array entries and the creation of rich values
  whole, and applies them in one yrs transaction or not at all.
- The Yjs awareness protocol, in pure Go, wire-compatible with
  [`y-protocols/awareness`](https://github.com/yjs/y-protocols).

## Status

Early. The version is `v0.x` and the Go API may still change; the wire
formats cannot, because they are Yjs's. What backs correctness is the
Node conformance harness in `testdata/node/`, which drives this package
through its Go API and checks the bytes against the reference `yjs` and
`y-protocols` — a document written here loads there and the reverse.

Things worth knowing before you build on it:

- **A write lands whole or not at all.** A `WriteTxn` records ops and
  `Commit` applies them in one call and one yrs transaction; the
  module validates every op first, against the document and against
  the scope's own earlier ops, and refuses the whole batch if any
  cannot apply. A peer never sees a half-applied edit, and an
  `ApplyDelta` is atomic. See "Writing".
- **Every index and length on a text is in UTF-16 code units**, the
  unit yjs counts: an embedded node is one unit, a character outside
  the Basic Multilingual Plane is two. `Value.Len` reports it and
  `UTF16Len` measures a Go string in it. An index computed from
  `len(s)` on a Go string is wrong as soon as the text holds a
  non-ASCII character.
- **An index past the end is refused, not accommodated.** yjs appends,
  truncates or pads; a write here fails with `ErrOutOfRange` and
  changes nothing, because an index the document no longer matches
  is a stale view and placing the edit somewhere else is the failure
  to avoid. An index between the two units of a surrogate pair - one
  inside an emoji - is refused the same way: yjs would split the
  character into two lone surrogates, and yrs would write an update no
  yjs peer reconstructs to the same text. A write into a node a peer
  has deleted fails with `ErrStaleNode`. Both errors are matched with
  `errors.Is`.
- **There is no transaction origin.** The module's write export takes
  one; no Go-side API sets it, and nothing observes one. See
  [`docs/abi.md`](docs/abi.md), "Notes on the write export".
- **`Value.String` is an accessor, not a `fmt.Stringer`.** It returns
  the payload for `KindString` and `""` for every other kind, so a
  `Value` printed with `%v` shows nothing unless it holds a string.
  `Kind` does print its own name, so `xml_elem` rather than `12`.
- **`ApplyError.Code` is for logging, not for switching on.** The
  numbers are the module ABI's and private to this package. Every value
  means the same thing to a caller: this update is not going in.
- **A yrs panic is an error, not a dead process.** See "Errors and
  traps".

## How it is built

```
rust/                    the crate: yrs behind a flat ABI, see docs/abi.md
yrs.wasm                 the crate compiled to wasm32-wasip1 (committed)
scripts/build-wasm.sh    rebuilds yrs.wasm in the pinned Docker image
docs/abi.md              the export set, the tree encoding, the error path
*.go                     the goyjs package; wasm.go is the wazero plumbing
internal/lib0/           lib0 varuint/varstring primitives, shared by the awareness
                         codec and the tree codec
testdata/node/           the yjs + y-protocols conformance helper
testdata/golden/         update bytes recorded across a module change
```

The crate exports a couple of dozen functions, shaped for a Go caller:
buffers in and out of linear memory, integer handles for documents, one
tagged binary tree format in which document content crosses in both
directions, and a batch format for writes. Transactions never cross;
each call opens and commits its own, and a batch of writes is one call
and one transaction. One wasm instance serves one `Doc` — an instance
is single-threaded, which is why calls queue on the document's mutex —
and dropping the instance in `Close` is how memory comes back. A yrs
panic is a trap, which wazero reports as an error from the call that
caused it.

[`docs/abi.md`](docs/abi.md) specifies all of it. The module and the
binding are one contract: a change to either side lands with the other
in the same commit, with a rebuilt `yrs.wasm`.

### yrs.wasm is a build artifact

`yrs.wasm` is committed, like generated code, and **it comes from the
`yrs.wasm` workflow, not from a developer's machine**: the workflow's
`publish` job rebuilds the module in the pinned image and commits the
result, and its `check` job rebuilds whenever the crate, the build
script or the module itself changes, and fails if the committed module
differs from what the committed source produces. The build is
reproducible - compiler pinned by `rust/rust-toolchain.toml`,
dependencies by `rust/Cargo.lock`, fixed paths inside the container -
which is what makes that check meaningful.

To iterate on the crate locally:

```sh
make wasm        # runs scripts/build-wasm.sh; needs Docker, nothing else
```

It produces the same bytes the workflow does, because it runs the same
image. The host needs no Rust toolchain. `wasm-opt` is deliberately not
part of the build: it would take some size off the module at the cost
of another pinned tool, and the Cargo profile (`opt-level = "s"`, LTO,
stripped) already lands it a little over 400 KB.

## Tests

```sh
make node-deps   # installs the yjs helper under testdata/node
make test
```

`conformance_test.go` spawns a long-running Node helper
(`testdata/node/helper.mjs`, node 20 or later) and drives it over
newline-delimited JSON. Each test exchanges updates and state vectors
between a real `yjs` Doc and a Go `Doc` and checks that content
converges - maps, arrays, nested structures, v1 and v2 encoding, the
transport of a `Y.Text` whose copy is Swedish and whose indices come
from yjs, concurrent edits, bulk updates. `rich_read_test.go` holds
the rich read surface to yjs: the delta, attributes and UTF-16 length
Go reports for a `Y.XmlText` of embedded blocks with attributes,
marks and an inline node equal what `toDelta()`, `getAttributes()`
and `length` report, a `Node` handle re-reads a block by identity
after peers have edited around it and reports it gone after they
delete it, and the rendered strings of a formatted `Y.XmlText` and a
`Y.XmlElement` equal yjs's `toString()`. `write_test.go` and
`rich_write_test.go` cover the other direction: nested `Input` values
written in Go read back on the Node side as the same `Y.Map` and
`Y.Array` structure, and every rich write
op - insert inheriting and explicit, embed of a value and of a block,
delete, format setting and removing, node attributes, `ApplyDelta`
with every op kind, children of a fragment and an element - made in Go
lands as the same yjs call lands it natively, with indices counted
through Swedish text and a flag emoji. A scope of several ops reaches a
peer as one update it applies whole, a refused scope leaves the state
vector and the diff untouched, a yjs-authored body rebuilt from its Go
`Value` reads back in yjs as the original `toDelta()`, and each
refusal answers with its error and changes nothing.

`rich_conformance_test.go` holds the two implementations to each other
where an offset or a run boundary is easiest to get subtly wrong: the
field shape an editor stores - a `Y.XmlText` of embedded `Y.XmlText`
blocks carrying their properties as attributes - authored on either
side and read on both, an agent's edit of one block converging with a
yjs client's edit of another and landing the same way whichever order
a third document receives them in, formatting over adjacent and
overlapping runs against the delta each step states, indices yjs
computed from its own document and Go then wrote at in Swedish copy
with a flag emoji, a plain `Y.Text` nested and as a root, rich values
created at array indices, and every text op refused at an index inside
a surrogate pair while the write at the boundary after it lands where
yjs puts it. `awareness_test.go` runs the same way against
`y-protocols/awareness`.

`golden_test.go` is the one test that needs no node: it replays the
yjs-authored updates in `testdata/golden/utf16-offsets.json`, whose
content is rich text with multi-byte characters and a surrogate pair,
and holds every state, diff and state vector the module derives from
them to bytes recorded from an earlier build. It is how a change
inside the module that was meant to leave the wire alone - the offset
kind the store counts text in, say - is held to that.

This suite is what proves the wasm build wire-compatible, so the
reference it runs against is pinned: `make node-deps` installs the
versions in the committed `testdata/node/package-lock.json` - yjs
13.6.21 and y-protocols 1.0.6 - and moving them is a deliberate change
to what the binding is held to, not an install-time resolution.

Nothing else needs node. If `node_modules` is missing the helper-driven
tests skip with a hint rather than fail, and `doc_test.go`,
`wasm_test.go`, `golden_test.go` and the lib0 tests run regardless;
`make build`, `make vet` and `make lint` never touch it.

## API sketch

```go
d := goyjs.New()
defer d.Close()

// Apply an update produced by some peer.
if err := d.ApplyUpdateV1(update); err != nil { /* ... */ }

// Compute a delta against a peer's state vector.
diff := d.EncodeDiffV1(peerSV)

// Walk a root YMap under a ReadTxn.
root := d.Map("document")
txn := d.NewReadTxn()
defer txn.Commit()
root.ForEach(txn, func(key string, v goyjs.Value) bool {
    // ...
    return true
})

// Read a rich value the way a yjs client does with toDelta(): a
// Y.XmlText whose runs are embedded Y.XmlText blocks carrying their
// properties as attributes.
body, _ := root.Get(txn, "body")          // KindXMLText
for _, run := range body.Delta() {
    if run.Embed == nil {
        _ = run.Text                      // a text run; run.Attributes are its marks
        continue
    }
    block := *run.Embed                   // KindXMLText, whole subtree
    id, _ := block.Attribute("id")
    _ = block.Len()                       // UTF-16 code units
    handle := block.Node()                // addresses the block by identity
    _ = id
    _ = handle
}
txn.Commit()

// Edit a block the way a yjs client does with applyDelta, as one
// transaction: read under the scope, then record the ops. Indices
// are UTF-16 code units.
err := d.Write(func(w *goyjs.WriteTxn) error {
    body, _ := d.Map("document").Get(w.ReadTxn(), "body")
    block := body.Delta()[0].Embed.Node()
    block.ApplyDelta(w, goyjs.Delta{
        goyjs.Retain(goyjs.UTF16Len("Räksmörgås "), nil),
        goyjs.Insert("mycket ", goyjs.Attrs{"bold": goyjs.Bool(true)}),
        goyjs.Delete(3),
    })
    block.SetAttribute(w, "id", goyjs.String("b1"))
    return nil
})
if errors.Is(err, goyjs.ErrStaleNode) { /* a peer removed the block: re-read */ }
```

## Transaction model

A `Doc` is one wasm instance, and a wasm instance is single-threaded,
so every call into it goes through the `Doc`'s mutex. Goroutines may
share a `*Doc`; they queue on that mutex.

A `ReadTxn` holds the mutex until `Commit`, which is what makes it a
consistent view: nothing can change the document while one is open.
It is also a cache. The first read of a root under a transaction
exports that root's whole subtree from the module in one call; every
read after it - nested maps and arrays, embedded nodes, attributes
and children included - is Go memory access. A `Value` is a snapshot
of the subtree it was read from, and stays valid after the
transaction is committed and after the `Doc` is closed. Nothing
crosses to the module for a transaction: each export opens and
commits its own yrs transaction.

`Doc.Map(name)`, `Doc.Array(name)`, `Doc.Text(name)` and
`Doc.XMLFragment(name)` are handles and touch nothing, so they can be
called with a `ReadTxn` open or without one. Reading a root the
document has never seen yields an empty value of its kind and creates
nothing. Reading a root under a kind other than the one this `Doc`
holds it as - `Doc.Text("document")` for a root it created or wrote
as a map - panics with the module's refusal naming both kinds, as yjs
throws for a root defined with another constructor; a root learned
only from peers' updates has no kind of its own until something is
written through it, and until then reads under whichever kind is
asked, as in yjs. A root `Y.XmlText` or `Y.XmlElement`, which yjs
allows and yrs cannot name, is not addressable by name; it is reached
through the value that holds it.

The tree encoding carries 256 levels of nesting. A read whose subtree
nests deeper - a peer can build one out of nested shared types - panics
with the module's refusal rather than trapping the instance; the `Doc`
stays usable, and a `Node` below the excess still reads its own
shallower subtree. See [`docs/abi.md`](docs/abi.md), "Tree encoding".

### Rich values and nodes

A `KindText` or `KindXMLText` value carries its content as a delta -
`Value.Delta()`, a slice of `Run`, each a text run or an embedded
value with the format attributes in force over it, packed as yjs's
`toDelta()` packs them - together with `Len()` in UTF-16 code units
and the node attributes yjs's `getAttributes()` returns. An embedded
shared type carries its whole subtree, so a text whose blocks are
nested `Y.XmlText` nodes reads whole in one export. A `KindXMLElem`
value carries `Tag()`, `Attributes()` and `Children()`; a
`KindXMLFrag` value carries `Children()`. `RichString()` still answers
the rendered string of a text or element from the same bytes.

The two attribute maps have different value domains, because yjs
stores them differently: a node attribute may hold any kind, shared
types included, while a `Run`'s format attributes are always JSON
kinds.

`Value.Node()` returns a `Node`, a handle to the shared type the value
was read from. A nested node is addressed by the Yjs ID of the item
holding it, not by its position, so the handle keeps naming the same
block while peers insert and delete around it - the equivalent of a
yjs client holding the `Y.XmlText` object itself. `Node.Value(txn)`
reads the node's current subtree under a later transaction, from the
transaction's cache or through one `export_ref` call, and reports
`ok == false` when the node is gone: deleted by a peer, or replaced by
a lost concurrent create. That is a normal outcome of concurrent
editing, and the response is to re-read the parent. A root node is
never gone.

`Array.Len()` takes no transaction. On a nested array it reads the
snapshot; on a root array it reads through the `Doc`'s open `ReadTxn`
if there is one, else under a transaction of its own.

### Writing

A `WriteTxn` is a write scope: it takes the mutex when opened with
`Doc.NewWriteTxn`, records ops as the write methods are called, and on
`Commit` encodes them and makes one `write_batch` call into the
module, which validates every op and then applies them all in one yrs
transaction, or refuses them all. `Discard` releases the mutex and
applies nothing. `Doc.Write(fn)` opens a scope, runs `fn`, and commits
or discards for it. A scope of one `ApplyDelta` is one transaction,
and so is a scope of twenty ops across ten nodes: a peer applying the
resulting update sees all of it or none of it.

The write methods take the scope and report nothing; every failure is
reported by `Commit`. On a `Node` - a `YText` or `YXmlText` - they are
`Insert`, which inherits the formatting at the index as yjs's plain
`insert` does, `InsertWithAttributes`, which sets exactly the given
format attributes and negates the rest, `InsertEmbed`, `Delete`,
`Format`, where a `Null` value removes the attribute, and `ApplyDelta`,
which is yjs's `applyDelta` with its default options. `SetAttribute`
and `RemoveAttribute` are node attributes on a text or an element;
`InsertChild`, `PushChild` and `DeleteChildren` are the children of an
element or a fragment. On a `Map` they are `Set` and `Delete`, on an
`Array` `Insert`, `Push` and `Delete`; a root handle creates its root
if the document has not seen it, and a handle from `Value.Map()` or
`Value.Array()` addresses the nested container it was read from by
identity. `Doc.MapSet`, `MapSetString`, `MapDelete`, `ArrayPush` and
`ArrayPushString` are each a scope holding one op.

A rich value is created where none exists by writing it as an `Input`:
`XMLTextValue(attrs, delta)`, `TextValue(delta)`,
`XMLElementValue(tag, attrs, children...)`, `XMLFragmentValue(children...)`,
under a map key with `Map.Set`, at an array index with `Array.Insert`,
as an embed with `InsertEmbed` or `Embed`, or as a child. The value is
created and filled inside the scope's transaction, so a peer never
sees it empty. Creation is total: a new node's `Node` is read from the
next transaction, not from the scope that created it.

`w.ReadTxn()` is the scope's read view. It shares the scope's hold on
the mutex and caches like any `ReadTxn`, and it sees the document as
it was when the scope opened; the scope's writes become visible to the
next transaction, not this one. A read that takes no transaction -
`Array.Len`, `Node.Value(nil)` - goes through that view too while the
scope is recording, from any goroutine; once `Commit` starts applying
it queues on the mutex until the scope releases, so it never runs
inside the instance beside the batch. That is enough for the
create-if-absent an editor performs per field:

```go
err := doc.Write(func(w *goyjs.WriteTxn) error {
    t := w.ReadTxn()
    if _, exists := fields.Get(t, key); !exists {
        fields.Set(w, key, goyjs.XMLTextValue(nil, seed))
    }
    return nil
})
```

The read and the conditional create are one scope, so another
goroutine's create on the same `Doc` cannot slip between them. A
concurrent create by a peer still can: yjs resolves two sets of one
map key to one winner, the loser's value is deleted with everything
typed into it, and nothing on the wire prevents it. What the scope
gives the caller afterwards is `ErrStaleNode` on the next write to the
loser and `ok == false` on the next read, instead of silent
acceptance.

Inside a scope - and inside a `ReadTxn`, which holds the same mutex -
the `Doc` methods that are safe to call are the handle constructors
(`Map`, `Array`, `Text`, `XMLFragment`), `ClientID`, and reads through
the scope's own view. Everything else takes the mutex the scope holds
and deadlocks: `NewReadTxn`, `NewWriteTxn` and `Write`, the single-op
writes such as `MapSet`, `ApplyUpdateV1` and `ApplyUpdateV2`,
`StateVectorV1`, the `EncodeState` and `EncodeDiff` methods, and
`Close`. `ClientID` is read from the module once when the `Doc` is
created, which is what makes `goyjs.NewAwareness(doc.ClientID())`
callable anywhere.

`Commit` returns a `*WriteError` for a refused batch, carrying the
index of the op refused, the module's code and its message.
`errors.Is(err, ErrStaleNode)` is true when the op's node is gone -
deleted by a peer, replaced by a lost concurrent create, or removed by
an earlier op of the same scope, such as a key the scope re-set or an
embed inside a range it deleted - and
`errors.Is(err, ErrOutOfRange)` when an index or length falls outside
the target's length counting the scope's earlier ops; the response to
the first is to re-read, to the second a bug report. Anything else is
a caller error, such as a text op on a fragment. An op the binding
refuses when it is recorded - a shared type in a format position, a
negative index, a child that is not an XML value, a handle from
another `Doc` - stops the scope recording, and `Commit` returns it
without calling the module. In every case the document is unchanged.

A trap during `Commit` - a yrs panic inside the batch - returns a
`*TrapError` and the `Doc` is dead, as after any trap. How much of the
batch yrs applied before the panic cannot be known, and does not
matter: the partial state exists only in an instance nothing will ever
encode an update from again, so no peer sees it, and from the outside
the failed batch is a no-op like any other refusal. What the caller
has lost is the `Doc`; it re-syncs into a new one and derives the edit
again from what it then reads.

## Errors and traps

`ApplyUpdateV1` and `ApplyUpdateV2` return `ErrEmptyUpdate` for no
bytes and an `*ApplyError` carrying the ABI code and yrs's message for
bytes the module refuses: `DECODE` when they are not an update in the
requested encoding, `APPLY` when they are but cannot be integrated.

A yrs panic - historically a malformed v2 update - is a wasm trap. It
surfaces as a `*TrapError` from the call that caused it, carrying the
export's name and whatever the module wrote to stderr, which is the
panic message. The `Doc` is unusable afterwards; every later call
fails the same way, and `Close` is the only thing left to do with it.
The cost of a panic inside the document implementation is one
document, not the process.

`WriteTxn.Commit` returns a `*WriteError` for a batch the module or
the binding refused; see "Writing".

Methods that return no error - `StateVectorV1`, `EncodeDiffV1`, the
readers - panic with the error when the module fails them. Those
failures are a trap or a caller bug, such as a state vector that does
not decode.

`New` and `NewWithClientID` panic if the embedded module cannot be
loaded or instantiated: the module is a build artifact checked at
load, so that is a broken build or an exhausted machine.
`NewWithClientID` also panics for an ID above 2^53-1, which yjs cannot
represent and yrs would silently mask.

## Awareness

The awareness protocol is pure Go (`awareness.go`): yrs's awareness
type is not something the module needs to export, and the wire protocol
(`varuint count, [varuint clientID, varuint clock, varstring state]*`)
is small enough that a from-scratch participant is the simpler thing.

`NewAwareness(clientID)` initialises the local participant with an
empty JSON object and clock 0, matching the y-protocols constructor;
the first `SetLocalState` bumps the clock to 1.

```go
a := goyjs.NewAwareness(doc.ClientID())
a.SetLocalState(map[string]any{
    "user":   map[string]string{"name": "Alice", "color": "#f00"},
    "cursor": map[string]int{"line": 4, "column": 12},
})

update := a.Encode()           // bootstrap a new peer
diff := a.EncodeUpdate(ids)    // ship just these client IDs
_ = a.ApplyUpdate(theirUpdate, "peer-1")
a.RemoveStates([]uint64{stale}, "gc")
```

The acceptance rule, self-protection (a peer cannot remove our own
state - an incoming `null` for our own client ID just bumps our clock)
and clock progression follow y-protocols/awareness; the conformance
tests assert this against the Node implementation.
`SetLocalStateField` deviates by initialising an empty object when no
local state is set rather than silently doing nothing; the GoDoc says
so.

## Versioning

`v0.x`, and the minor version is where a break lands: the surface is
reviewed (see "Status") but young, and the module and its binding are
one contract that moves together. A tag is what consumers take; a
pseudo-version carries a change through development until one exists.

## License

MIT, see [`LICENSE`](LICENSE). `rust/` links yrs, which is MIT licensed
as well.
