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

Spike-quality, extracted from
[elephant-collab](https://github.com/ttab/elephant-collab), where the
binding grew up against cgo and yffi. The move to wasm happens in two
steps and **this commit is the first**: the Rust crate, the ABI it
exports and the committed `yrs.wasm` are here and specified; the Go
files at the package root are still the cgo binding they were in
elephant-collab, and are rewritten against the module next. Until
then the package does not build.

The public Go API does not change across the rewrite: `Doc`, `ReadTxn`,
`WriteTxn`, `Map`, `Array`, `Value`, `Input`, the update and state
vector methods and the awareness types stay as they are, and the Node
conformance harness proves the wasm build wire-compatible the same way
it proved the cgo one.

## How it is built

```
rust/                    the crate: yrs behind a flat ABI, see docs/abi.md
yrs.wasm                 the crate compiled to wasm32-wasip1 (committed)
scripts/build-wasm.sh    rebuilds yrs.wasm in the pinned Docker image
docs/abi.md              the export set, the tree encoding, the error path
*.go                     the goyjs package
internal/lib0/           lib0 varuint/varstring primitives for the awareness codec
testdata/node/           the yjs + y-protocols conformance helper
```

The crate exports a dozen functions shaped for a Go caller rather than
yffi's forty: buffers in and out of linear memory, integer handles for
documents, and one tagged binary tree format in which document content
crosses in both directions. Transactions never cross; each call opens
and commits its own. One wasm instance serves one `Doc`, which matches
the per-document mutex the binding already had, and dropping the
instance in `Close` is how memory comes back. A yrs panic, which took
the whole process down under cgo, is a trap wazero reports as an error
from the call that caused it.

[`docs/abi.md`](docs/abi.md) specifies all of it. The module and the
binding are one contract: a change to either side lands with the other
in the same commit, with a rebuilt `yrs.wasm`.

### yrs.wasm is a build artifact

`yrs.wasm` is committed, like generated code, and **it comes from the
`yrs.wasm` workflow, not from a developer's machine**: the workflow's
`publish` job rebuilds the module in the pinned image and commits the
result, and its `check` job rebuilds on every push and fails if the
committed module differs from what the committed source produces. The
build is reproducible - compiler pinned by `rust/rust-toolchain.toml`,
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
(`testdata/node/helper.mjs`) and drives it over newline-delimited JSON.
Each test exchanges updates and state vectors between a real `yjs` Doc
and a Go `Doc` and checks that content converges - maps, arrays,
nested structures, v1 and v2 encoding, YText transport, concurrent
edits, bulk updates. If `node_modules` is missing the conformance tests
skip with a hint rather than fail; the tests in `doc_test.go` and the
lib0 tests run regardless.

## API sketch

```go
d := goyjs.New()
defer d.Close()

// Apply an update produced by some peer.
if err := d.ApplyUpdateV1(update); err != nil { /* ... */ }

// Compute a delta against a peer's state vector.
diff := d.EncodeDiffV1(peerSV)

// Walk a root YMap. Resolve the root handle off the Doc first, then
// open a ReadTxn for the reads.
root := d.Map("document")
txn := d.NewReadTxn()
defer txn.Commit()
root.ForEach(txn, func(key string, v goyjs.Value) bool {
    // ...
    return true
})
```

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

## License

`rust/` links yrs, which is MIT licensed. The Go package's license
follows the repository's `LICENSE` once one is added.
