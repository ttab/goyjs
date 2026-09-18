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
  call: a batch of ops validated whole and applied as one transaction.
  That is what lets a read hold nothing across calls and a trap leave
  nothing to clean up.
- **Offsets are UTF-16 code units.** The document is created with
  yrs's `OffsetKind::Utf16`, so every index and length that crosses the
  boundary - in text ops, in deltas, in the length a text payload
  carries - counts what yjs counts. An embedded value counts as one
  unit. The setting reaches nothing on the wire: yrs computes block
  lengths and clocks in UTF-16 regardless, so updates, diffs and state
  vectors are the same bytes whichever kind a store was created with.
  An index between the two units of one character is refused; see
  "Batch encoding".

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
- **Why `mem_` and `write_batch`.** The memory exports carry a prefix
  because bare `free` is a libc symbol in the wasi sysroot the module
  links against, and a second definition would clash at link time. The
  batch export carries a suffix for the same reason: bare `write` is
  `write(2)`, and a second definition takes over the C library's.

## Errors

| Code | Name | Meaning |
| --- | --- | --- |
| 0 | `OK` | The call succeeded. |
| 1 | `BAD_HANDLE` | The document handle was never returned by `doc_new`, or has been destroyed. |
| 2 | `INVALID_ARGUMENT` | An argument could not be read or does not fit its target: a name that is not UTF-8, a tree, path or batch that does not parse, an input that cannot be written, an op on a type of the wrong kind, a client ID outside the 53-bit range, an unknown root kind. |
| 3 | `DECODE` | An update or state vector is not one. The message carries the yrs decoder's detail. |
| 4 | `APPLY` | The update decoded but could not be integrated. The document's state is unspecified afterwards, as it is with yrs itself. |
| 5 | `OUT_OF_MEMORY` | The decoder could not allocate. `mem_alloc` signals its own failure by returning 0 and does not set a code. |
| 6 | `STALE_REF` | A ref names an item the document does not hold, that is not a shared type, or that has been deleted - by a peer, or by an earlier op of the same batch. |
| 7 | `OUT_OF_RANGE` | An index or length falls outside the target's current length, or an index falls between the two UTF-16 units of a surrogate pair. |
| 8 | `UNSEEN` | A position names an item `(client, clock)` at or beyond the document's state for that client: the document has not received it. The response is to sync and resolve again; it is distinct from `STALE_REF`, which says the item was there and is gone. |

`STALE_REF` and `OUT_OF_RANGE` are separate because a caller must tell
them apart: a stale ref is a normal outcome of concurrent editing - a
peer deleted the block, a lost concurrent create replaced the field -
and the response is to re-read, while an out-of-range index is the
caller's own arithmetic and the response is a bug report.

Status-returning exports return the code. Buffer- and value-returning
exports return 0 and leave the code to `last_error_code()`. In both
cases `last_error()` returns the message as a packed `(ptr, len)` pair,
or 0 when the last call succeeded. The message bytes belong to the
module: they are valid until the next document export runs and must not
be passed to `mem_free`. `last_error_index()` returns the index of the
op a failed `write_batch` refused, or -1 when the last call succeeded
or its failure is not attributable to one op.

Every document export clears the error state on entry, so a stale
message is never read as this call's. `mem_alloc`, `mem_free`,
`abi_version`, `last_error_code`, `last_error` and `last_error_index`
leave the state alone, so a caller can free a buffer, read the code and
then still read the message.

## Exports

`doc` below is a document handle: a non-zero `u32` from `doc_new`.

| Export | Returns | Purpose |
| --- | --- | --- |
| `abi_version()` | `u32` | The version of this document, currently `3`. The binding checks it at load so a module rebuilt from older source fails loudly. |
| `mem_alloc(len: u32)` | `u32` pointer | A buffer for the caller to write into. 0 for a zero length or when allocation fails. |
| `mem_free(ptr: u32, len: u32)` | - | Frees a buffer from `mem_alloc` or a result. A zero pointer or length is a no-op. |
| `doc_new(client_id: u64)` | `u32` handle | Creates a document counting offsets in UTF-16 code units. `0` asks yrs to generate a client ID; any value up to 2^53-1 is used as is; larger is `INVALID_ARGUMENT`, because yrs would mask it and the ID would read back different. Returns 0 on failure. |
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
| `export_ref(doc, client: u64, clock: u32)` | buffer | The subtree of the nested type held by item `(client, clock)`, or `UNDEFINED` if there is no such item, it is not a shared type, or it is deleted. |
| `write_batch(doc, ops_ptr, ops_len, origin_ptr, origin_len)` | status | Applies a batch of write ops as one yrs transaction, or refuses the whole batch. The one write export. See "Batch encoding". |
| `position_at(doc, target_ptr, target_len, index: u32, assoc: i32)` | buffer | The anchor of a position at `index` in the target sequence, computed as yjs computes it. `target` is the batch encoding's `target`; `assoc < 0` is `Before`. See "Position encodings". |
| `position_resolve(doc, scope: u32, client: u64, clock: u32, name_ptr, name_len, assoc: i32)` | buffer | The type and offset a position maps to now. `scope` is `0` for an item anchor, `1` for a root anchor by `name`, `2` for a nested-type anchor. See "Position encodings". |
| `last_error_code()` | `i32` | The code of the last failed document export, or 0. |
| `last_error()` | packed `(ptr, len)` | The message of the last failed document export, or 0. Module-owned; do not free. |
| `last_error_index()` | `i64` | The index of the op the last failed `write_batch` refused, or -1. |

Notes on the write export:

- The **origin** bytes, when non-empty, become the yrs transaction's
  origin. The binding always passes an empty one: no Go-side write API
  takes an origin, and nothing observes one. The parameter is here so
  that a Go-side write API taking an origin can be added later without
  an ABI change.
- **Root creation** happens before the write transaction opens, because
  yrs needs the store to itself to create a root type. Creating a root
  writes nothing to the document: an update produced afterwards
  contains the root only once something has been inserted under it,
  which is also how yjs behaves. A refused batch may therefore have
  created its root targets, and nothing observable has changed.
- **Every Go-side write is a batch.** The binding's `WriteTxn` records
  ops and commits them in one `write_batch` call; the single-op write
  methods are a scope holding one op. There is one write path and one
  validator.
- The v1 apply exports do not special-case an empty buffer; the binding
  keeps its `ErrEmptyUpdate` check in front of them. An empty buffer
  decodes as `DECODE` if it does get through.

### `export`

`root_kind` says what the named root is: `0` for a YMap, `1` for a
YArray, `2` for a YText, `3` for a YXmlFragment - the four kinds yrs
can name. yrs has no way to ask; the caller's `Doc.Map(name)` or
`Doc.Array(name)` already knows. A root the document has never seen
encodes as an empty value of that kind, which is what a yjs client
would see too, and **reading creates nothing**: the root stays absent
and the state vector is unchanged. A root `Y.XmlText` or
`Y.XmlElement`, which yjs allows and yrs cannot name, is not
addressable by root name; it is reached, like any nested type, through
a value that holds it or through `export_ref`.

yrs hands a root out under any kind it is asked for; the module checks
the branch's own kind against `root_kind` and answers
`INVALID_ARGUMENT` naming both when they differ, as yjs throws for a
root already defined with another constructor. A root learned only
from peers' updates carries no kind of its own until something is
written through it - yrs records the kind on the first write, yjs on
the first `get` - and until then reads under whichever kind is asked,
as it does in yjs.

The path descends from the root through nested YMaps by key and YArrays
by index, and the value it arrives at is encoded whole - for a
container, the entire subtree under it. This is deliberately a subtree
export rather than a node-at-a-time cursor: the Go walk over a
materialised subtree is Go memory access, nested `ForEach` calls need
no simultaneous iterators, and the cost is one host call per subtree
instead of one per node. Rich types (YText, YXmlText, YXmlElement) are
rendered to strings during the export, on the side that still has the
document, and their structure - attributes, delta, children - is
carried alongside, so reading one is never a second call.

A segment that does not resolve - an absent key, an index past the
end, a segment applied to a value that is not a container of the
matching kind - produces the `UNDEFINED` tag and no error. That is how
`Map.Get` answers "not present" without inspecting a code. Errors from
`export` mean the arguments could not be read at all.

### `export_ref`

Every shared type in an export carries a **ref**: the Yjs ID (client,
clock) of the item that holds it. `export_ref` reads the subtree of the
type that ref names, and the batch encoding's ref target writes into
it. A ref stays valid while the item lives, whatever peers insert or
delete around it, which is what makes it the right way to address a
block a human is editing concurrently; a path such as "the embed at
offset 412" is invalidated by every keystroke before it.

`UNDEFINED` comes back for an ID the document does not hold, for one
that holds a scalar rather than a shared type, and for a deleted type:
yrs still resolves the ID of a deleted item until garbage collection,
and the module checks the deletion flag so a caller never reads a
subtree that no peer can see.

## Tree encoding

Document content crosses the boundary in one format in both
directions: `export` and `export_ref` produce it, `write_batch`
consumes it. It is a small tagged binary tree: a value is a tag byte
followed by a payload whose shape the tag fixes.
Variable-length payloads carry a **varuint** - a byte length for
strings and bytes, an element count for containers, attribute maps and
deltas - and nothing else is framed. Because the module and the binding
ship in one commit, a decoder never meets a tag it does not know, so
the format spends no bytes on making unknown nodes skippable.

```text
value     := tag:u8 payload
varuint   := lib0 unsigned varint: 7 bits per byte, least significant
             first, high bit set on every byte but the last
string    := varuint byte-length, that many bytes of UTF-8
ref       := 0x00                                   no identity: a root type, or a value being written
           | 0x01 varuint client, varuint clock      the ID of the item holding this nested type
nattrs    := varuint count, count × (string key, value)   node attributes; the value is any tree value
fattrs    := varuint count, count × (string key, value)   format attributes; the value is a JSON-tag value
delta     := varuint count, count × op
op        := 0x00 string text, fattrs               a text run
           | 0x01 value, fattrs                     an embedded value
           | 0x02 varuint n, fattrs                 retain n units, formatting them (input only)
           | 0x03 varuint n                         delete n units (input only)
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
| 9 | `ARRAY` | `ref`, varuint count, then count values | a YArray |
| 10 | `MAP` | `ref`, varuint count, then count × (string key, value) | a YMap |
| 11 | `TEXT` | `ref`, string rendered, varuint len, `nattrs`, `delta` | a YText |
| 12 | `XML_ELEM` | `ref`, string rendered, string tag, `nattrs`, varuint count, then count children | a YXmlElement |
| 13 | `XML_TEXT` | `ref`, string rendered, varuint len, `nattrs`, `delta` | a YXmlText |
| 14 | `XML_FRAG` | `ref`, varuint count, then count children | a YXmlFragment |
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
  order. The same holds for `nattrs` and `fattrs`. Array elements,
  children and delta ops are in document order. Nothing may compare two
  encodings for equality.
- **JSON values versus shared types.** `JSON_ARRAY` and `JSON_MAP` are
  single values whose children are all JSON-shaped; `ARRAY` and `MAP`
  are collaborative containers whose children may be anything. The
  distinction is goyjs's `KindJSONArray`/`KindJSONMap` against
  `KindArray`/`KindMap`, and it is preserved in both directions.
- **The rendered string is yrs's `get_string`** for the type: plain
  text for `TEXT`, the format-tagged rendering for `XML_TEXT`, the XML
  serialisation for `XML_ELEM`. It comes first in the payload so the
  binding can report the kind and answer `RichString` from the same
  bytes. `XML_FRAG` carries no rendering.
- **`len` is in UTF-16 code units** - yrs's `Text::len` for the node,
  carried so a reader need not recompute it from the runs. An embed
  counts as one unit.
- **Two kinds of attribute, two value domains.** Node attributes
  (`nattrs`; yjs `getAttribute`/`setAttribute`) may hold any tree
  value, because yjs stores them through the same path as map entries
  and a peer may legitimately store a shared type there. Format
  attributes (`fattrs`; the `attributes` of a delta op) hold JSON
  values only, because yjs's `ContentFormat` writes JSON. A format
  attribute whose value is `NULL` removes that attribute over the range
  it formats.
- **A delta from an export holds only ops `0x00` and `0x01`**, packed
  as yjs's `toDelta()` packs them: adjacent text with equal format
  attributes is one run, an embed is always its own op, and a run with
  no attributes has an `fattrs` count of 0.
- **An embedded value is any tree value.** A JSON-tag value is a
  `ContentEmbed` (yjs `insertEmbed(index, {…})`); a shared-type tag is a
  `ContentType`, carried recursively with its own `ref`, so a reader of
  a `TEXT` or `XML_TEXT` delta must be prepared for `MAP`, `ARRAY`,
  `TEXT`, `XML_ELEM`, `XML_TEXT` and `XML_FRAG` as embeds.
- **Children of `XML_ELEM` and `XML_FRAG`** are `XML_TEXT`, `XML_ELEM`
  or `XML_FRAG` values in document order.
- **Counts are exact.** The module collects a container's children
  before writing the count, so the count is the number of values that
  follow, whatever the container's `len` reports.
- **Depth.** The encoding carries 256 levels of nesting, counted the
  same way in both directions: the top value is level 0, and every
  value inside another - a container's element, an attribute's value,
  an embed, a child, an element of a JSON array or map - is one level
  deeper. The module refuses to encode a deeper subtree
  (`INVALID_ARGUMENT`) rather than recurse into it, because a peer can
  nest shared types without limit and the encoder recurses once per
  level, so a deep enough document would overflow the wasm stack and
  trap the instance on every read - and the update that built it is
  persisted, so every later load would trap too. It refuses to decode a
  deeper input for the same reason. The Go decoder holds the same
  limit, so a buffer deeper than the module can have produced is
  reported as the bug it is. A shallower subtree of the same document
  - `export_ref` of a node below the excess - still reads.
- **The tag values follow `goyjs.Kind`** for convenience; the binding
  nevertheless switches on tags by name, and the numbering is not a
  promise.

### Input subset

A value being written - the payload of `MAP_SET`, `ARRAY_INSERT`,
`ARRAY_PUSH`, `TEXT_INSERT_EMBED`, `ATTR_SET`, `XML_INSERT` and
`XML_PUSH`, an embed inside a delta, an attribute value - is the same
format with these rules:

- A batch holds exactly the values its ops declare. Trailing bytes
  after the last op are `INVALID_ARGUMENT`; they mean the two sides
  disagree about the format.
- `UNDEFINED`, `NULL`, `BOOL`, `INT`, `FLOAT`, `STRING`, `BYTES`,
  `JSON_ARRAY` and `JSON_MAP` become the corresponding `Any`. Inside a
  `JSON_ARRAY` or `JSON_MAP`, only these tags may appear.
- `ARRAY` and `MAP` become nested YArray and YMap, recursively; their
  children may be any accepted tag, so a `MAP` may hold an `XML_TEXT`.
- `TEXT` and `XML_TEXT` are created empty, given their node attributes,
  and then have their delta applied, in that order. A retain or delete
  in the delta may only address what earlier ops of the same delta
  inserted; running past that, or ending inside a surrogate pair an
  earlier op inserted, is `OUT_OF_RANGE`.
- `XML_ELEM` is created with its tag and attributes and its children
  pushed in order; `XML_FRAG` likewise. A child that is not an
  `XML_TEXT`, `XML_ELEM` or `XML_FRAG` is `INVALID_ARGUMENT`.
- The fields only the module can fill are written empty: `ref` is
  `0x00`, the rendered string is empty, `len` is 0. A non-empty one is
  `INVALID_ARGUMENT`, since it means an export is being echoed back as
  input, which is not a supported way to copy a node.
- `fattrs` values are JSON tags only; a shared-type tag or `UNDEFINED`
  there is `INVALID_ARGUMENT`. `UNDEFINED` as a node attribute value or
  as an embed is refused too: yjs stores it but reads it as absent, so
  writing one is a caller bug.
- `DOC` and `WEAK` cannot be written and are refused with
  `INVALID_ARGUMENT`.
- Nesting deeper than the encoding's 256 levels is refused, as it is on
  export; see "Depth" above. No legitimate `Input` approaches the
  limit.
- A container's count is checked against the bytes remaining before it
  drives an allocation, so a corrupt count cannot reserve gigabytes
  before the first element read fails.

## Batch encoding

`write_batch` takes an ordered list of ops. The module first creates any root
targets, then resolves every ref and validates every index and length
against a ledger of what each target holds - a text's UTF-16 units, an
array's elements, an XML node's children, initialised from the
document under a read transaction and then spliced op by op as if the
ops had applied - and only then opens one `transact_mut`, applies the
ops in order and commits. A refused batch has changed nothing, and
`last_error_index` names the op refused.

```text
batch   := varuint count, count × wop
wop     := kind:u8, target, payload
target  := 0x00 root_kind:u8, string name      a named root, created if absent
         | 0x01 varuint client, varuint clock   a nested type by ref
```

`root_kind` takes the values `export` takes: `0` YMap, `1` YArray, `2`
YText, `3` YXmlFragment.

| Kind | Name | Target | Payload |
| --- | --- | --- | --- |
| 0 | `MAP_SET` | YMap | string key, value |
| 1 | `MAP_DELETE` | YMap | string key |
| 2 | `ARRAY_INSERT` | YArray | varuint index, value |
| 3 | `ARRAY_PUSH` | YArray | value |
| 4 | `ARRAY_DELETE` | YArray | varuint index, varuint n |
| 5 | `TEXT_INSERT` | YText, YXmlText | varuint index, string text, then `0x00`, or `0x01` and `fattrs` |
| 6 | `TEXT_INSERT_EMBED` | YText, YXmlText | varuint index, value, `fattrs` |
| 7 | `TEXT_DELETE` | YText, YXmlText | varuint index, varuint n |
| 8 | `TEXT_FORMAT` | YText, YXmlText | varuint index, varuint n, `fattrs` |
| 9 | `TEXT_APPLY_DELTA` | YText, YXmlText | `delta` |
| 10 | `ATTR_SET` | YText, YXmlText, YXmlElement | string key, value |
| 11 | `ATTR_REMOVE` | YText, YXmlText, YXmlElement | string key |
| 12 | `XML_INSERT` | YXmlElement, YXmlFragment | varuint index, value |
| 13 | `XML_PUSH` | YXmlElement, YXmlFragment | value |
| 14 | `XML_DELETE` | YXmlElement, YXmlFragment | varuint index, varuint n |

Semantics, following yjs where yjs is the answer:

- **`TEXT_INSERT` with `0x00` inherits** the formatting in force at
  the index, as `Y.Text.insert(index, text)` without attributes does.
  With `0x01` the run gets exactly the given attributes, and an empty
  `fattrs` means unformatted: every attribute in force that the op
  does not name is negated, as yjs's `insertText` does.
- **`TEXT_APPLY_DELTA` is yjs `applyDelta`** with its default options:
  every insert is explicit (`op.attributes || {}`), a retain formats
  its range, a delete deletes. The cursor starts at 0, advances by the
  UTF-16 length of an inserted run, by 1 for an embed and by `n` for a
  retain, and does not move for a delete. An embedded shared value is
  integrated, given its attributes and then filled from its own delta,
  recursively, inside the same transaction. Nothing is stripped from a
  trailing newline; yjs's `sanitize` option is not reproduced.
- **`TEXT_FORMAT` with a `NULL` value removes** that attribute over
  the range. A zero-length format changes nothing, as in yjs.
- **`ATTR_SET` on a YText or YXmlText** is yjs `setAttribute` on the
  type.
- **`MAP_DELETE` of an absent key** is a successful no-op. `ARRAY_PUSH`
  and `XML_PUSH` exist as their own kinds because a caller composing a
  batch does not know the length after its own earlier ops without
  recomputing it.

Validation is stricter than yjs at the edges, on purpose:

- An index greater than the target's length, or an index plus length
  past the end, is `OUT_OF_RANGE`, where yjs appends, truncates or
  inserts newlines and yrs would panic in `remove_range`. An index past
  the end is a view a peer has already changed; placing the text
  somewhere else is the failure the ref model exists to prevent.
- An index that falls between the two UTF-16 units of a surrogate pair
  is `OUT_OF_RANGE` too - the index and the end of the range of every
  text op, and every cursor position a delta's retains and deletes
  reach, counting pairs the batch's own earlier ops inserted. yjs
  splits the character there and stores two lone surrogates, which it
  renders as U+FFFD. yrs moves the split to the character boundary but
  keeps the caller's count as the block's declared length, so the
  update it encodes describes a document a yjs peer reconstructs
  differently from the one yrs holds, and the two diverge for good
  with no error anywhere. No correct UTF-16 arithmetic produces such
  an index; one that does is a stale view or a bug, which is what
  `OUT_OF_RANGE` means.
- A ref to a deleted type is `STALE_REF`, where yjs accepts the write
  and shows nothing for it. So is a ref to a type an earlier op **of
  the same batch** removes - the value a `MAP_SET` or `MAP_DELETE`
  replaces, the value an `ATTR_SET` or `ATTR_REMOVE` replaces, a
  shared type inside a range an `ARRAY_DELETE`, `XML_DELETE`,
  `TEXT_DELETE` or a delta's delete covers - and to anything nested
  under one. A ref resolves against the document as it is before the
  batch, so the validator follows what the ops remove; the refusal
  names the removing op. The order the ops are recorded in decides: an
  op recorded before the removal is applied.
- An op applied to a type of the wrong kind - a text op on a map, a
  child op on a text - is `INVALID_ARGUMENT`; refs never change kind,
  so this is a caller bug.
- A ref created by an earlier op **in the same batch** cannot be
  addressed by a later op, because the ID does not exist until
  integration. Creation is therefore total: a `TEXT`, `XML_TEXT` or
  `XML_ELEM` input carries its whole content, and the new node's ref is
  read from the next export.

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

## Position encodings

A position - yjs's relative position, yrs's sticky index - names a
place in a sequence by the identity of what is there rather than by
counting, so that it stays the same place while peers edit around it.
Three things can anchor it: one unit of content by its Yjs ID (one
UTF-16 code unit of a text, one element of an array, one child of an
XML node), a nested type by the ID of the item holding it (the `ref`
the tree encoding carries), or a root type by name. An association
says which side of the gap it sticks to: `After` (yjs `assoc >= 0`)
sticks to the unit after the gap, so content inserted exactly there
lands before the position and moves it; `Before` (`assoc < 0`) sticks
to the unit before, so such content lands after it and leaves it.

The binary and JSON forms yjs defines for a position are the
binding's, in pure Go, as the awareness protocol is: they are a few
lines of lib0, they belong to yjs, and a second implementation in the
module would be one more thing to hold to the same bytes. Only an
anchor's scalars cross the boundary, through two exports.

### `position_at`

`position_at(doc, target_ptr, target_len, index, assoc)` computes the
anchor of a position at `index` in a sequence, as yjs's
`createRelativePositionFromTypeIndex(type, index, assoc)` computes it.
`target` is the batch encoding's `target`: `0x00 root_kind:u8, string
name` for a named root or `0x01 varuint client, varuint clock` for a
nested type by ref. `index` counts UTF-16 code units in a text,
elements in an array, children in an XML element or fragment.

```text
anchor   := 0x00 varuint client, varuint clock    anchored to the unit with that ID
          | 0x01                                  anchored to the type itself
```

- The walk is yjs's: deleted units and format markers are skipped,
  and the unit at the index supplies the anchor as `(client, clock +
  offset into its block)`. `Before` names the unit before the gap, so
  at index 0 it anchors to the type. `After` at the end of the
  sequence, and any position in an empty sequence, anchors to the
  type.
- A type anchor carries no ID: the caller named the type as the
  target and fills in the ref or the name itself.
- A root the document has never seen is empty and is **not created**
  by asking; its only position is at 0, anchored to the type. A root
  that arrived from peers' updates and has no kind of its own yet is
  read under the kind the target names, as `export` reads it.
- `INVALID_ARGUMENT` for a target that does not parse, a map (which
  has no order for a position to hold), a root of another kind than
  the target names, or a type that is not a sequence. `STALE_REF` for
  a nested target the document does not hold or that is deleted.
  `OUT_OF_RANGE` for an index past the end - yjs would anchor it to
  the type or the last unit, and this binding refuses an index past
  the end everywhere - or, in a text, between the two units of a
  surrogate pair.

### `position_resolve`

`position_resolve(doc, scope, client, clock, name_ptr, name_len,
assoc)` maps an anchor back onto the document as it is now, as yjs's
`createAbsolutePositionFromRelativePosition(rpos, doc, false)` does.
`scope` is `0` for an item anchor and `2` for a nested-type anchor,
both read from `client` and `clock`; `1` for a root anchor, read from
`name`. The type hint yjs's JSON form carries beside an item anchor is
not passed: resolution never reads it, the type being the item's
parent.

```text
resolved := kind:u8, type, varuint index, deleted:u8
type     := 0x00 string name                      a root type
           | 0x01 varuint client, varuint clock    a nested type, by the ref the tree encoding carries
```

- `kind` is the tree encoding's tag for the type's kind: `ARRAY`,
  `TEXT`, `XML_ELEM`, `XML_TEXT`, `XML_FRAG`, or `UNDEFINED` for a
  root the document has never seen or has learned only from peers'
  updates without anything written through it. `MAP` is in the tag
  set but never answered, since a position into a map is refused.
- `index` is in the type's units. For an item anchor it is the live
  content to the left of the anchored unit, plus the unit's own place
  when it is live - one more for `Before`, which names the gap after
  it. For a type anchor it is the type's length for `After` and 0 for
  `Before`.
- `deleted` is `1` when the anchored unit has been deleted. yjs then
  counts it as zero width and the position collapses to where the unit
  was, under either association; it does not become invalid, and the
  flag is how a caller learns that the place it named no longer holds
  the content it named. `0` for a type anchor.
- A root the document does not hold answers `UNDEFINED`, its name and
  index 0, and is not created: yjs's `doc.get(tname)` creates an
  untyped root and answers 0, and this is that answer without the side
  effect.
- `UNSEEN` when the document's state for the anchor's client is at or
  below its clock: the document has not received that item, and the
  response is to sync and try again. `STALE_REF` when the item has
  been garbage-collected, when a nested-type anchor names an item that
  holds no type, or when the type the anchor lies in is deleted - yjs
  answers `null` there once it has collected the deleted type's
  content, which is what its default garbage collection does, and an
  offset into the deleted type when collection is off; this binding
  reports a deleted type as gone either way. `INVALID_ARGUMENT` for an
  unknown scope, a name that is not UTF-8, a client ID outside the
  53-bit range, or a position into a map. `OUT_OF_RANGE` when the
  offset in a text falls between the two units of a surrogate pair,
  which a position anchored inside a pair by a producer without this
  binding's check produces. A peer that inserts inside a pair does
  not produce one: yrs integrates that update with the pair intact
  and the inserted text after it, where yjs holds two lone surrogates
  with the text between them, so from then on the two documents hold
  different content in a different order - the divergence "Batch
  encoding" describes from the writing side - and a position anchored
  past the split resolves to different offsets on the two sides, as
  everything about the two documents differs. The module reports each
  document faithfully; nothing in the position path can reconcile
  them.
- Undone deletions are not followed. yjs's resolver follows
  `item.redone` unless told not to; `redone` is set only by an
  `UndoManager` on the document that performed the redo and never
  travels on the wire, so on the module's document there is nothing to
  follow and the result is yjs's with `followUndoneDeletions = false`.

Both are buffer-returning exports: 0 on failure, the code in
`last_error_code`, the message in `last_error`; `last_error_index` is
-1.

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

The crate's own tests (`rust/src/tests.rs`) run natively against yrs
with `cargo test` in the same image; they check the encodings, the
write path and the position exports. Wire compatibility with the
reference yjs is proven by the Go conformance suite against the built
module.
