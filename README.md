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
- A read-only walk over `YMap` and `YArray` for materialising a Y.Doc
  into something else, with rich types (`YText`, `YXml*`) rendered to
  strings best-effort.
- Writes of strings, nested maps and arrays into root types, enough to
  seed a document or drive a test.
- The Yjs awareness protocol, in pure Go, wire-compatible with
  [`y-protocols/awareness`](https://github.com/yjs/y-protocols).

## Status

Early. The version is `v0.x` and the Go API may still change; the wire
formats cannot, because they are Yjs's. What backs correctness is the
Node conformance harness in `testdata/node/`, which drives this package
through its Go API and checks the bytes against the reference `yjs` and
`y-protocols` — a document written here loads there and the reverse.

Things worth knowing before you build on it:

- **Writes cover strings, maps and arrays.** Numbers and booleans are
  readable but not writable. The tree encoding carries the tags for
  them, so adding them is Go-side work with no ABI change.
- **There is no write transaction and no origin.** Each write is atomic
  on its own; a sequence of them is a sequence of yrs transactions. The
  module's exports allow both, so both can arrive later — see
  [`docs/abi.md`](docs/abi.md), "Notes on the write exports".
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
converges - maps, arrays, nested structures, v1 and v2 encoding, YText
transport, concurrent edits, bulk updates. `write_test.go` covers the
other direction: nested `Input` values written in Go and applied on the
Node side read back as the same `Y.Map` and `Y.Array` structure.
`awareness_test.go` runs the same way against `y-protocols/awareness`.

This suite is what proves the wasm build wire-compatible, so the
reference it runs against is pinned: `make node-deps` installs the
versions in the committed `testdata/node/package-lock.json` - yjs
13.6.21 and y-protocols 1.0.6 - and moving them is a deliberate change
to what the binding is held to, not an install-time resolution.

Nothing else needs node. If `node_modules` is missing the helper-driven
tests skip with a hint rather than fail, and `doc_test.go`,
`wasm_test.go` and the lib0 tests run regardless; `make build`, `make
vet` and `make lint` never touch it.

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
```

## Transaction model

A `Doc` is one wasm instance, and a wasm instance is single-threaded,
so every call into it goes through the `Doc`'s mutex. Goroutines may
share a `*Doc`; they queue on that mutex.

A `ReadTxn` holds the mutex until `Commit`, which is what makes it a
consistent view: nothing can change the document while one is open.
It is also a cache. The first read of a root under a transaction
exports that root's whole subtree from the module in one call; every
read after it - nested maps and arrays included - is Go memory
access. A `Value` is a snapshot of the subtree it was read from, and
stays valid after the transaction is committed and after the `Doc` is
closed. Nothing crosses to the module for a transaction: each export
opens and commits its own yrs transaction.

`Doc.Map(name)` and `Doc.Array(name)` are handles and touch nothing, so
they can be called with a `ReadTxn` open or without one. Reading a root
the document has never seen yields an empty container and creates
nothing.

`Array.Len()` takes no transaction. On a nested array it reads the
snapshot; on a root array it reads through the `Doc`'s open `ReadTxn`
if there is one, else under a transaction of its own.

There is no write transaction. The write methods - `MapSet`,
`MapSetString`, `MapDelete`, `ArrayPush`, `ArrayPushString` - each take
the mutex and make one call into the module, which opens and commits
its own yrs transaction and creates the root if the document has not
seen it. A sequence of writes is therefore a sequence of transactions;
the document that results is the same, and nothing in this family of
packages needs them to be one.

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
