# The yrs.wasm ABI

`yrs.wasm` is [yrs](https://github.com/y-crdt/y-crdt) compiled to
`wasm32-wasip1` behind a flat export set designed for a Go caller. This
document is the specification of that export set and of the byte
formats that cross it. The Rust crate in `rust/` implements it; the Go
binding in the package root consumes it. **They are one contract in one
repository, and a change to either side lands with the other in the
same commit**, together with a rebuilt `yrs.wasm`. Nothing here is
public API: consumers of goyjs see `Doc`, `Map`, `Value` and friends,
never the module.

## Module shape

- **Target** `wasm32-wasip1`, built as a cdylib, which makes it a WASI
  *reactor*: the host instantiates it, calls `_initialize` once if the
  module exports one, and then calls exports for as long as it likes.
  Under wazero that is `WithStartFunctions("_initialize")`, which skips
  the call when the export is absent - as it is in the current build,
  whose crate has no constructors to run.
- **Imports** are the handful of `wasi_snapshot_preview1` functions the
  Rust standard library needs: `random_get` (client ID and document
  GUID generation), `clock_time_get`, `environ_get`,
  `environ_sizes_get`, `fd_write` (panic messages to stderr) and
  `proc_exit`. wazero's `wasi_snapshot_preview1.MustInstantiate`
  provides them all. The module opens no files and no sockets.
- **One instance per `Doc`.** A wasm instance is single-threaded and
  its linear memory only grows; the Go binding gives every document its
  own instance and drops the instance in `Close`, which is how memory is
  returned. The handle table below allows several documents per
  instance, but the binding does not use that.
- **Panics trap.** The crate is built with `panic = "abort"`, so a yrs
  panic - historically a malformed v2 update - becomes a wasm
  `unreachable` trap. wazero returns it as an error from the call, the
  panic message has gone to the instance's stderr, and the instance's
  state is undefined afterwards: the binding discards the `Doc`. A
  panic inside the document implementation therefore costs one
  document, not the process.
- **No transaction handles.** Every export opens the yrs transaction it
  needs and commits it before returning. The Go binding's `ReadTxn` is
  its own mutex and cache, not module state, and a write is a single
  call that needs no scope at all. That is what lets a read hold
  nothing across calls and a trap leave nothing to clean up.

## Calling conventions

Exports take and return only `i32`, `i64`, `u32` and `u64`. Everything
larger crosses through linear memory:

- **Bytes in.** The caller allocates with `mem_alloc(len)`, writes the
  bytes at the returned pointer, passes `(ptr, len)`, and frees with
  `mem_free(ptr, len)` when the call returns. The module reads the
  buffer during the call and keeps no reference to it. Names and keys
  are UTF-8 without a terminator; a zero length is an empty value, and
  the pointer is then ignored.
- **Bytes out.** An export that produces a buffer returns a `u64` with
  the pointer in the high 32 bits and the length in the low 32. The
  caller reads the bytes and frees them with `mem_free(ptr, len)`,
  passing exactly that length. A successful result is never empty - the
  smallest state vector is one byte, the smallest update two, the
  smallest tree one - so a return of 0 always means failure, and the
  code is in `last_error_code`.
- **Allocation layout.** Every buffer the module hands out or accepts
  is exactly `len` bytes at alignment 1, which is why `mem_free` needs
  the length and no header. A buffer is freed once.
- **Why `mem_`.** The memory exports carry a prefix because bare `free`
  is a libc symbol in the wasi sysroot the module links against, and a
  second definition would clash at link time.

## Errors

| Code | Name | Meaning |
| --- | --- | --- |
| 0 | `OK` | The call succeeded. |
| 1 | `BAD_HANDLE` | The document handle was never returned by `doc_new`, or has been destroyed. |
| 2 | `INVALID_ARGUMENT` | An argument could not be read: a name or key that is not UTF-8, a tree or path that does not parse, an input tag that cannot be written, a client ID outside the 53-bit range, an unknown root kind. |
| 3 | `DECODE` | An update or state vector is not one. The message carries the yrs decoder's detail. |
| 4 | `APPLY` | The update decoded but could not be integrated. The document's state is unspecified afterwards, as it is with yrs itself. |
| 5 | `OUT_OF_MEMORY` | The decoder could not allocate. `mem_alloc` signals its own failure by returning 0 and does not set a code. |

Status-returning exports return the code. Buffer- and value-returning
exports return 0 and leave the code to `last_error_code()`. In both
cases `last_error()` returns the message as a packed `(ptr, len)` pair,
or 0 when the last call succeeded. The message bytes belong to the
module: they are valid until the next document export runs and must not
be passed to `mem_free`.

Every document export clears the error state on entry, so a stale
message is never read as this call's. `mem_alloc`, `mem_free`,
`abi_version`, `last_error_code` and `last_error` leave the state
alone, so a caller can free a buffer, read the code and then still read
the message.

## Exports

`doc` below is a document handle: a non-zero `u32` from `doc_new`.

| Export | Returns | Purpose |
| --- | --- | --- |
| `abi_version()` | `u32` | The version of this document, currently `1`. The binding checks it at load so a module rebuilt from older source fails loudly. |
| `mem_alloc(len: u32)` | `u32` pointer | A buffer for the caller to write into. 0 for a zero length or when allocation fails. |
| `mem_free(ptr: u32, len: u32)` | - | Frees a buffer from `mem_alloc` or a result. A zero pointer or length is a no-op. |
| `doc_new(client_id: u64)` | `u32` handle | Creates a document. `0` asks yrs to generate a client ID, as `Doc::new` does; any value up to 2^53-1 is used as is; larger is `INVALID_ARGUMENT`, because yrs would silently mask it and the ID would read back different. Returns 0 on failure. |
| `doc_destroy(doc)` | status | Drops the document. The handle is dead; its slot may be reused by a later `doc_new`. |
| `doc_client_id(doc)` | `u64` | The document's client ID. 0 with `BAD_HANDLE` for a dead handle. |
| `apply_v1(doc, ptr, len)` | status | Applies a lib0 v1 update. |
| `apply_v2(doc, ptr, len)` | status | Applies a lib0 v2 update. |
| `state_vector(doc)` | buffer | The state vector, lib0 v1 encoded. |
| `encode_state_v1(doc)` | buffer | The whole document as a v1 update. Equivalent to `diff_v1` with an empty state vector. |
| `encode_state_v2(doc)` | buffer | The whole document as a v2 update. |
| `diff_v1(doc, sv_ptr, sv_len)` | buffer | Everything the document holds that the given v1 state vector does not, as a v1 update. An empty state vector means everything. `DECODE` if the vector does not parse. |
| `diff_v2(doc, sv_ptr, sv_len)` | buffer | As `diff_v1`, as a v2 update. The state vector is still v1 encoded; there is only one state vector format. |
| `export(doc, root_kind: u32, root_ptr, root_len, path_ptr, path_len)` | buffer | The value at a key path under a named root, as an encoded tree. See below. |
| `map_set(doc, root_ptr, root_len, key_ptr, key_len, input_ptr, input_len, origin_ptr, origin_len)` | status | Sets a key in the named root YMap to the decoded input tree, replacing any previous value. Creates the root if absent. |
| `map_delete(doc, root_ptr, root_len, key_ptr, key_len, origin_ptr, origin_len)` | status | Removes a key from the named root YMap. A missing key, or an absent root, is a successful no-op. |
| `array_push(doc, root_ptr, root_len, input_ptr, input_len, origin_ptr, origin_len)` | status | Appends the decoded input tree to the named root YArray. Creates the root if absent. |
| `last_error_code()` | `i32` | The code of the last failed document export, or 0. |
| `last_error()` | packed `(ptr, len)` | The message of the last failed document export, or 0. Module-owned; do not free. |

Notes on the write exports:

- The **origin** bytes, when non-empty, become the yrs transaction's
  origin. The binding always passes an empty one: no Go-side write API
  takes an origin, and nothing observes one. The parameter is here so
  that a Go-side write API taking an origin can be added later without
  an ABI change.
- **Root creation** happens before the write transaction opens, because
  yrs needs the store to itself to create a root type. Creating a root
  writes nothing to the document: an update produced afterwards
  contains the root only once something has been inserted under it,
  which is also how yjs behaves.
- The v1 apply exports do not special-case an empty buffer; the binding
  keeps its `ErrEmptyUpdate` check in front of them. An empty buffer
  decodes as `DECODE` if it does get through.

### `export`

`root_kind` says what the named root is: `0` for a YMap, `1` for a
YArray. yrs has no way to ask; the caller's `Doc.Map(name)` or
`Doc.Array(name)` already knows. A root the document has never seen
encodes as an empty container of that kind, which is what a yjs client
would see too, and **reading creates nothing**: the root stays absent
and the state vector is unchanged.

The path descends from the root through nested YMaps by key and YArrays
by index, and the value it arrives at is encoded whole - for a
container, the entire subtree under it. This is deliberately a subtree
export rather than a node-at-a-time cursor: the Go walk over a
materialised subtree is Go memory access, nested `ForEach` calls need
no simultaneous iterators, and the cost is one host call per subtree
instead of one per node. Rich types (YText, YXmlText, YXmlElement) are
rendered to strings during the export, on the side that still has the
document, so reading one is never a second call.

A segment that does not resolve - an absent key, an index past the
end, a segment applied to a value that is not a container of the
matching kind - produces the `UNDEFINED` tag and no error. That is how
`Map.Get` answers "not present" without inspecting a code. Errors from
`export` mean the arguments could not be read at all.

## Tree encoding

Document content crosses the boundary in one format in both
directions: `export` produces it, `map_set` and `array_push` consume it.
It is a small tagged binary tree: a value is a tag byte followed by a
payload whose shape the tag fixes. Variable-length payloads carry a
**varuint** - a byte length for strings and bytes, an element count for
containers - and nothing else is framed. Because the module and the
binding ship in one commit, a decoder never meets a tag it does not
know, so the format spends no bytes on making unknown nodes skippable.

```text
value     := tag:u8 payload
varuint   := lib0 unsigned varint: 7 bits per byte, least significant
             first, high bit set on every byte but the last
string    := varuint byte-length, that many bytes of UTF-8
```

| Tag | Name | Payload | yrs value |
| --- | --- | --- | --- |
| 0 | `UNDEFINED` | none | `Any::Undefined`, an unresolvable path, a reference to a shared type the document does not know (`Out::UndefinedRef`), or a weak link when the crate's `weak` feature is off. |
| 1 | `NULL` | none | `Any::Null` |
| 2 | `BOOL` | one byte, `0` or `1` | `Any::Bool` |
| 3 | `INT` | `i64`, little-endian, 8 bytes | `Any::BigInt` |
| 4 | `FLOAT` | `f64`, little-endian IEEE 754, 8 bytes | `Any::Number` |
| 5 | `STRING` | string | `Any::String` |
| 6 | `BYTES` | varuint length, bytes | `Any::Buffer` |
| 7 | `JSON_ARRAY` | varuint count, then count values | `Any::Array` - a JSON array stored as one value |
| 8 | `JSON_MAP` | varuint count, then count × (string key, value) | `Any::Map` - a JSON object stored as one value |
| 9 | `ARRAY` | varuint count, then count values | a YArray |
| 10 | `MAP` | varuint count, then count × (string key, value) | a YMap |
| 11 | `TEXT` | string: the text rendered plain | a YText |
| 12 | `XML_ELEM` | string: the element serialised as XML | a YXmlElement |
| 13 | `XML_TEXT` | string: the text rendered plain | a YXmlText |
| 14 | `XML_FRAG` | none | a YXmlFragment; opaque |
| 15 | `DOC` | none | a subdocument; opaque |
| 16 | `WEAK` | none | a weak link, only with the `weak` feature; opaque |

Things a reader has to know that the table does not say:

- **Numbers.** yrs keeps two numeric kinds and so does the encoding,
  and they map to `KindFloat` and `KindInt`. Every number from a yjs
  peer is a `FLOAT`: a JavaScript integer arrives as `Any::Number`, and
  yjs throws on a `BigInt` rather than encoding one, so `INT` — yrs's
  `BigInt` — reaches a document only from a yrs-based producer. Do not
  write a decoder that expects `KindInt` for integers.
- **Order.** Map entries come in yrs's iteration order, which is
  unspecified; two exports of the same document may differ in byte
  order. Array elements are in array order. Nothing may compare two
  encodings for equality.
- **JSON values versus shared types.** `JSON_ARRAY` and `JSON_MAP` are
  single values whose children are all JSON-shaped; `ARRAY` and `MAP`
  are collaborative containers whose children may be anything. The
  distinction is goyjs's `KindJSONArray`/`KindJSONMap` against
  `KindArray`/`KindMap`, and it is preserved in both directions.
- **Rich types carry the tag and the string.** A YText is tag `11` with
  its rendered text, so the binding can report `KindText` and still
  answer `RichString` from the same bytes. The three opaque kinds carry
  no payload at all.
- **Counts are exact.** The module collects a container's children
  before writing the count, so the count is the number of values that
  follow, whatever the container's `len` reports.
- **The tag values follow `goyjs.Kind`** for convenience; the binding
  nevertheless switches on tags by name, and the numbering is not a
  promise.

### Input subset

`map_set` and `array_push` accept the same format with these rules:

- The buffer holds exactly one value. Trailing bytes are
  `INVALID_ARGUMENT`; they mean the two sides disagree about the
  format.
- `UNDEFINED`, `NULL`, `BOOL`, `INT`, `FLOAT`, `STRING`, `BYTES`,
  `JSON_ARRAY` and `JSON_MAP` become the corresponding `Any`. Inside a
  `JSON_ARRAY` or `JSON_MAP`, only these tags may appear.
- `ARRAY` and `MAP` become nested YArray and YMap prelims, recursively;
  their children may be any accepted tag, so a `MAP` may hold a `TEXT`.
- `TEXT` becomes a YText prelim with the given initial string.
- `XML_ELEM`, `XML_TEXT`, `XML_FRAG`, `DOC` and `WEAK` are read-only
  renderings and are refused with `INVALID_ARGUMENT`.
- Nesting deeper than 256 levels is refused, so a corrupt buffer is an
  error and not a stack overflow, which would trap the instance. No
  legitimate `Input` approaches the limit.
- A container's count is checked against the bytes remaining before it
  drives an allocation, so a corrupt count cannot reserve gigabytes
  before the first element read fails.

## Path encoding

The `path` argument to `export` is the key path from the root to the
value wanted. An empty buffer is the empty path, which exports the root
itself.

```text
path    := varuint count, count × segment
segment := 0x00, string             a YMap key
         | 0x01, varuint            a YArray index, at most 2^32-1
```

Trailing bytes and unknown segment kinds are `INVALID_ARGUMENT`.

## Versioning

`abi_version()` names the export set and the encodings together. It is
bumped whenever an export's signature or meaning changes or a tag is
added, removed or renumbered, and the binding refuses a module whose
version it does not expect. Because module and binding live in one
repository, the version is a tripwire for a stale `yrs.wasm`, not a
compatibility mechanism: there is never more than one version in use.

## Building

`scripts/build-wasm.sh` builds the module inside the `rust:1-bookworm`
Docker image and writes `yrs.wasm` to the repository root.
`rust/rust-toolchain.toml` pins the compiler, `rust/Cargo.lock` pins yrs
and its dependencies, `rust/Cargo.toml` sets `panic = "abort"`,
`opt-level = "s"`, fat LTO and symbol stripping, and the source path
inside the container is always `/w`. Together these make the build
reproducible: the same commit yields the same bytes on any machine, and
the `yrs.wasm` workflow relies on that to check that the committed
module matches the committed source on every push.

`wasm-opt` is not part of the pipeline. It would take some size off the
module at the cost of a second pinned tool; the Cargo profile already
brings the module to a little over 400 KB.
