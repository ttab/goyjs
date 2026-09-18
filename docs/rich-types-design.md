# Rich types: the delta encoding, the ABI and the Go API

This is the design for reading and writing `YText`, `YXmlText`,
`YXmlElement` and `YXmlFragment` through goyjs: the tree encoding that
carries a rich value as a delta, the exports that write one, the Go
types on top, and the offset contract that makes an index mean the
same thing here as it does in a browser. It is written before any of
it is built, because the tree encoding is a contract between
`rust/src/tree.rs` and `tree.go` and changing it later costs a version
bump in lockstep across two languages. [`abi.md`](abi.md) remains the
specification of the ABI as it stands; this document says what
changes and why, and is folded into `abi.md` and the README when the
work lands.

Where a question is settled by the reference implementation, the
source that settled it is named: yjs 13.6.21 as installed under
`testdata/node/node_modules/yjs`, and yrs 0.26.0 as pinned by
`rust/Cargo.lock`.

## What the API is designed for

The shape to meet is the one the frontend of the Elephant collaborative
editing backend writes, read from its source rather than assumed:

- The root map is `document`. The NewsDoc-shaped fields under it are
  plain strings and stay that way; materialisation does not change.
- Application-private state lives under `document._collab`, a `Y.Map`
  keyed by application ID; each application's map holds one
  `Y.XmlText` per editable field, plus a `_hydrated` `Y.Map` of
  `fieldKey → true` markers. The three levels are created lazily, in
  one transaction, and a concurrent create at any level resolves to one
  winner: the loser's subtree is deleted and every `Y.XmlText` under it
  reads as empty from then on. That is the hazard the frontend's
  registry spends most of its code recovering from.
- A field's `Y.XmlText` is a Slate document as slate-yjs stores it:
  its delta is a sequence of **embedded `Y.XmlText` nodes**, one per
  block, each carrying the block's properties as node attributes
  (`type`, `class`, `id`, and `properties`, which is a JSON object) and
  holding, in its own delta, the block's text runs with their marks as
  format attributes and any inline element as a further embedded
  `Y.XmlText`. The recursion has no fixed depth. A scalar field is the
  same shape with one `core/text` block per paragraph; the frontend's
  own seeding function writes exactly `type`, `class` and `properties`
  as attributes and then inserts the line.
- The operations the frontend uses on these values are `toDelta`,
  `applyDelta`, `format`, `delete`, `insert`, `getAttribute`,
  `setAttribute`, `length`, and `delete(0, length)` followed by
  `applyDelta` inside one `doc.transact`. Everything below exists to
  give an agent the same set with the same meaning.

An agent therefore needs, in order of importance: to read a delta with
its embedded nodes and attributes intact; to address a specific node
it read, so it can edit that block while a human edits the next one;
to apply a delta as one transaction; and to create a rich value under
a map key without stepping on a concurrent create.

## Decisions

### D1 — Nested types are addressed by identity, not by path

**Decision:** every shared type in an export carries a **ref**: the
Yjs ID (client, clock) of the item that holds it. Writes address a
target by ref, or by root name for a root type. The `path` argument to
`export` stays for descending from a root; it is not how writes find
their target.

**Why:** an agent edits concurrently with humans. A path such as
"the embed at UTF-16 offset 412 of the body" is invalidated by every
keystroke before it; the ID of the block's `Y.XmlText` is not. It is
also how the frontend works: `renderBlocks` walks `toDelta()` and
holds the embedded `Y.XmlText` objects themselves, then calls
`setAttribute` on one. The ref is the ABI's equivalent of holding the
object. yrs resolves an ID back to a type with
`BranchID::get_nested(txn, &ID)` (`branch.rs`), which is what makes
this cheap; the module checks that the item is not deleted, because
`get_nested` still returns the type of a deleted item before GC.

**Rejected:** extending the path grammar with an "embed at offset"
segment. It would work within one write scope and be wrong the moment
a peer's update arrived.

### D2 — The rich tags keep their numbers and grow their payloads

**Decision:** no tag is added, removed or renumbered. The payloads of
`ARRAY` (9), `MAP` (10), `TEXT` (11), `XML_ELEM` (12), `XML_TEXT` (13)
and `XML_FRAG` (14) change; every other tag is byte-identical to the
current encoding. The rendered string a rich tag carries stays where
it is, first in the payload, so `RichString` is answered from the same
bytes.

**Why this extends rather than replaces:** the encoding's design rule
is that a decoder never meets a tag it does not know, so unknown nodes
need not be skippable; the same rule means a payload can grow without
a marker, since both sides ship together and the version number says
which layout is in force. Keeping the tag numbers keeps `goyjs.Kind`
and the module's tag constants in step, keeps the JSON half of the
format untouched, and keeps the input subset's rules for scalars,
`JSON_ARRAY`, `JSON_MAP`, `ARRAY` and `MAP` children unchanged. The
alternative - new `RICH_TEXT` tags beside the rendered `TEXT` - would
make `export` choose between rendering and structure, or carry both
under two tags for the same yrs value, and the binding would have to
report one `Kind` for two encodings.

The extended payloads:

| Tag | Name | Payload |
| --- | --- | --- |
| 9 | `ARRAY` | `ref`, varuint count, then count values |
| 10 | `MAP` | `ref`, varuint count, then count × (string key, value) |
| 11 | `TEXT` | `ref`, string rendered, varuint len, `nattrs`, `delta` |
| 12 | `XML_ELEM` | `ref`, string rendered, string tag, `nattrs`, varuint count, then count children |
| 13 | `XML_TEXT` | `ref`, string rendered, varuint len, `nattrs`, `delta` |
| 14 | `XML_FRAG` | `ref`, varuint count, then count children |

with

```text
ref     := 0x00                                   no identity: a root type, or a value being written
         | 0x01 varuint client, varuint clock      the ID of the item holding this nested type
nattrs  := varuint count, count × (string key, value)   node attributes; the value is any tree value
fattrs  := varuint count, count × (string key, value)   format attributes; the value is a JSON-tag value
delta   := varuint count, count × op
op      := 0x00 string text, fattrs               a text run
         | 0x01 value, fattrs                     an embedded value
         | 0x02 varuint n, fattrs                 retain n units, formatting them (input only)
         | 0x03 varuint n                         delete n units (input only)
```

Notes a reader needs:

- **`len` is in UTF-16 code units** (D8). It is yrs's `Text::len` for
  the node and is carried so the binding need not recompute it from
  the runs; the binding may check the two agree.
- **The rendered string is yrs's `get_string`** for the type, exactly
  as the current encoding carries it: plain text for `TEXT`, the
  format-tagged rendering for `XML_TEXT`, the XML serialisation for
  `XML_ELEM`. `XML_FRAG` carries no rendering, so `RichString` keeps
  answering false for it and the named-document walk keeps producing
  its `{"_yjs":"fragment"}` marker.
- **A delta from `export` holds only ops `0x00` and `0x01`**, packed
  the way `toDelta()` packs them: adjacent text with equal format
  attributes is one run, an embed is always its own op, and a run with
  no attributes has an `fattrs` count of 0. yrs's `Text::diff`
  (`DiffAssembler` in `types/text.rs`) packs identically, so the
  module does no repacking.
- **An embedded value is any tree value.** A JSON-tag value is a
  `ContentEmbed` (yjs `insertEmbed(index, {…})`); a shared-type tag is
  a `ContentType` - the frontend's embedded `Y.XmlText` blocks are
  `XML_TEXT` values, recursively, and each carries its own `ref`. A
  reader of a `TEXT` or `XML_TEXT` delta must be prepared for `MAP`,
  `ARRAY`, `TEXT`, `XML_ELEM`, `XML_TEXT` and `XML_FRAG` as embeds;
  yjs allows any of them.
- **Children of `XML_ELEM` and `XML_FRAG`** are `XML_TEXT`, `XML_ELEM`
  or `XML_FRAG` values in document order; that is what yrs's
  `XmlFragment::children` yields.
- **Map order is still unspecified**, for `nattrs` and `fattrs` as much
  as for `MAP`. Nothing compares two encodings for equality.

### D3 — Two kinds of attribute, two value domains

**Decision:** node attributes (yjs `getAttribute`/`setAttribute` on the
type; slate-yjs's element properties) are encoded as `nattrs`, whose
values are full tree values. Format attributes (the `attributes` of a
delta op; slate-yjs's marks) are encoded as `fattrs`, whose values may
be `NULL`, `BOOL`, `INT`, `FLOAT`, `STRING`, `BYTES`, `JSON_ARRAY` or
`JSON_MAP` and nothing else; a shared-type tag or `UNDEFINED` inside
`fattrs` is `INVALID_ARGUMENT`.

**Why the asymmetry:** it is yjs's. A node attribute goes through
`typeMapSet` (`AbstractType.js`), which accepts JSON, `Uint8Array`, a
subdocument or any shared type, so a peer may legitimately store a
`Y.Map` as an attribute and the encoding must be able to carry it
back; yrs matches with `Xml::insert_attribute<V: Prelim>`, and
`get_attribute` returns an `Out`. A format attribute is a
`ContentFormat`, whose `write` is `encoder.writeJSON(this.value)`
(`structs/ContentFormat.js`), so it can never hold a shared type; yrs
matches with `Attrs = HashMap<Arc<str>, Any>`.

**Go types.** On the read side both are `map[string]Value`; a format
attribute's `Value` is always one of the JSON kinds. On the write side
both are `Attrs`, a `map[string]Input`; the binding refuses a
shared-type `Input` in a format position before the module has to.

**A `null` format value removes the attribute.** `format(index, len,
{bold: null})` clears bold over the range, in yjs (`updateCurrentAttributes`,
`YText.js`) and in yrs (`update_current_attributes`, `types/text.rs`)
alike. The Go `Null()` input is how an agent says it.

**What is not representable:**

- A subdocument (`DOC`) or weak link (`WEAK`) as an attribute or embed
  reads as its opaque tag and cannot be written; both are outside
  goyjs's scope.
- `undefined` as an attribute value. yjs's `typeMapSet(key, undefined)`
  stores `ContentAny([undefined])`; the export renders it `UNDEFINED`,
  and writing one is refused because yjs itself reads it as absent.
- Yjs snapshot deltas (`toDelta(snapshot, prevSnapshot)` with `ychange`
  attributes). Only the current state is exported.
- The origin of a transaction. The ABI's origin bytes stay reserved and
  the Go API still does not take one; nothing in yjs carries an origin
  across the wire.

### D4 — Input is the same layout with the module's fields left empty

**Decision:** `ARRAY`, `MAP`, `TEXT`, `XML_TEXT`, `XML_ELEM` and
`XML_FRAG` are accepted as input in the layout above, with the fields
only the module can fill written empty: `ref` is `0x00`, the rendered
string is empty, `len` is 0. A non-empty one is `INVALID_ARGUMENT`,
since it means a producer is echoing an export back as input, which is
not a supported way to copy a node.

A `TEXT` or `XML_TEXT` input is a node created with the given
attributes and then its delta applied, in that order; a delta in a
fresh node may use `0x02` and `0x03` only after enough `0x00`/`0x01`
ops precede them to make the range valid (D6's validation applies from
length 0). An `XML_ELEM` input is created with its tag and attributes
and its children pushed in order. `DOC` and `WEAK` stay refused. The
depth limit of 256 and the count-versus-remaining check apply to
deltas, attribute maps and children as they do to containers now.

**How the module builds one:** yrs's `XmlDeltaPrelim` and
`XmlElementPrelim` carry attributes as `HashMap<Arc<str>, String>`
(`types/xml.rs`) - strings only - which cannot express the frontend's
`properties: {}`. So the module integrates an empty prelim, takes the
returned `XmlTextRef`/`XmlElementRef`, and then sets each attribute
with `insert_attribute(txn, key, In)` and applies the delta itself.
`EmbedPrelim<T>` has a blanket `From<T>` (`block.rs`), so
`insert_embed_with_attributes(In)` returns the integrated `Out` this
needs.

### D5 — The exports

`abi_version()` returns **2** (D9). `doc_new` creates the document
with `OffsetKind::Utf16` (D8). The export set changes as follows;
everything not listed is unchanged.

| Export | Returns | Purpose |
| --- | --- | --- |
| `export(doc, root_kind, root_ptr, root_len, path_ptr, path_len)` | buffer | As now, with `root_kind` `2` for a YText root and `3` for a YXmlFragment root. |
| `export_ref(doc, client: u64, clock: u32)` | buffer | The subtree of the nested type held by item `(client, clock)`, or `UNDEFINED` if no such item, it is not a type, or it is deleted. |
| `write_batch(doc, ops_ptr, ops_len, origin_ptr, origin_len)` | status | Applies a batch of write ops as one yrs transaction. See D6. |
| `last_error_index()` | `i64` | The index of the op a failed `write_batch` refused, or -1 when the failure is not attributable to one op. |

The batch export is `write_batch`, not `write`: bare `write` is libc's
`write(2)` in every sysroot the crate links against, and a `#[no_mangle]`
definition of it takes over the C library's - the crate's native test
binary segfaults on its first line of output. It is the same clash that
gives the memory exports their `mem_` prefix.

`map_set`, `map_delete` and `array_push` are each one `write_batch` op
on a root target, and the module implements them as exactly that: one
decoder, one validator, one root-creation path. They stay exported
while the Go binding's write methods call them, and are removed in the
Go write step, when those methods move onto `write_batch` (D10). Two
write paths would otherwise mean two validators for the same effect.

Root kinds `2` and `3` exist because yrs can create named roots of
exactly four types - `get_or_insert_text`, `_map`, `_array` and
`_xml_fragment` (`transaction.rs`) - and yjs peers do create root
texts. A root `Y.XmlText` or `Y.XmlElement`, which yjs allows and yrs
cannot name, is not addressable by root name; it is reached, like any
nested type, through a value that holds it. Reading a root the
document has never seen still creates nothing and still yields an
empty value of the kind asked for.

Two error codes are added:

| Code | Name | Meaning |
| --- | --- | --- |
| 6 | `STALE_REF` | A ref names an item the document does not hold, that is not a shared type, or that has been deleted. |
| 7 | `OUT_OF_RANGE` | An index or length falls outside the target's current length. |

They are separate because an agent must tell them apart: a stale ref
is a normal outcome of concurrent editing (a peer deleted the block; a
lost `_collab` create replaced the field) and the response is to
re-read, while an out-of-range index is the agent's own arithmetic and
the response is a bug report.

### D6 — A write is a batch, validated whole, applied as one transaction

**Decision:** `write_batch` takes an ordered list of ops. The module first
resolves every target and validates every index and length against a
ledger of lengths - initialised from the document under a read
transaction, then advanced op by op as if the ops had applied - and
only then opens one `transact_mut`, applies the ops in order and
commits. A refused batch has changed nothing.

```text
batch   := varuint count, count × wop
wop     := kind:u8, target, payload
target  := 0x00 root_kind:u8, string name      a named root, created if absent
         | 0x01 varuint client, varuint clock   a nested type by ref
```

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
  the index, as `Y.Text.insert(index, text)` without attributes does:
  it copies `pos.currentAttributes` (`YText.js`). With `0x01` the run
  gets exactly the given attributes, and an empty `fattrs` means
  unformatted: yjs's `insertText` negates every attribute in force that
  the op does not name, and yrs's `insert` does the same through
  `unset_missing`. The module uses yrs `insert` for the first and
  `insert_with_attributes` for the second.
- **`TEXT_APPLY_DELTA` is yjs `applyDelta`** with its default options:
  every insert is explicit (`op.attributes || {}`), a retain formats
  its range, a delete deletes. The module keeps a UTF-16 cursor, which
  starts at 0, advances by the UTF-16 length of an inserted run, by 1
  for an embed and by `n` for a retain, and does not move for a
  delete; each op is applied at the cursor with the public yrs
  operation. Re-finding the position per op is O(length) each and
  gives the same `current_attrs` yjs's stateful cursor carries, since
  yrs's `find_position` rebuilds them from the format items before the
  index. An embedded shared value is integrated, given its attributes,
  and then its own delta applied at cursor 0 inside the new node,
  recursively - one transaction throughout. Nothing is stripped from a
  trailing newline; yjs's `sanitize` option is a Quill accommodation
  that inverts its own documentation and that the frontend switches off
  where it matters.
- **`TEXT_FORMAT` with a `NULL` value removes** that attribute over the
  range (D3).
- **`ATTR_SET` on a YText or YXmlText** is yjs `setAttribute` on the
  type; yrs exposes it through `XmlTextRef`, to which `TextRef` has an
  `AsRef` (`types/text.rs`).
- **`MAP_SET`, `MAP_DELETE`, `ARRAY_PUSH`** mean what `map_set`,
  `map_delete` and `array_push` mean now, including that a delete of an
  absent key is a successful no-op and a root target is created before
  the transaction opens. `ARRAY_PUSH` and `XML_PUSH` exist as their own
  kinds because a caller inside a scope does not know the length after
  its own earlier ops without recomputing it.

**Validation is stricter than either implementation at the edges, on
purpose:**

- An index greater than the target's length, or an index plus length
  past the end, is `OUT_OF_RANGE`. yjs's `findNextPosition` stops at
  the end and `insert` past it appends; `deleteText` past the end
  deletes what is there and stops; `formatText` with a retain past the
  end inserts that many newlines (`YText.js`). yrs appends silently in
  `insert`, stops in `insert_format`, and **panics** in `remove_range`
  (`types/text.rs`), which would trap the instance. An agent whose
  index is past the end is editing a view a peer has already changed;
  appending its text somewhere else is the failure this whole design
  exists to prevent, and one code for all three cases is what lets it
  re-read and retry.
- A ref to a deleted type is `STALE_REF`. yjs accepts writes into a
  deleted type and shows nothing for them; that is the silent loss the
  frontend's registry detects after the fact with `xml._item?.deleted`.
  Refusing up front is the same check made where it can still change
  the outcome.
- A ref created by an earlier op **in the same batch** cannot be
  addressed by a later op, because the ID does not exist until
  integration. Creation is therefore total: a `TEXT`, `XML_TEXT` or
  `XML_ELEM` input carries its whole content, and the new node's ref
  is read from the next export.

**Why a batch and not a transaction handle.** The alternative -
`txn_begin`/`txn_commit` exports with writes taking a handle - keeps
yrs state alive across host calls, which is the property the ABI's
"no transaction handles" rule exists to avoid: a trap between two
calls leaves a half-built transaction the binding cannot see, and a
read between two writes has to decide whether it sees the open
transaction. A batch keeps every call self-contained, lets the module
validate the whole write before any of it applies, and makes "one
`applyDelta` is one transaction" true with no scope at all: a single
`TEXT_APPLY_DELTA` op is one `write_batch` call. The scope in D7 exists for
composing several ops, not for atomicity of one.

### D7 — The write scope: `WriteTxn`

**Decision:** a `WriteTxn` is the Go side of a batch. It takes the
`Doc`'s mutex when opened, records ops as the write methods are
called, and on `Commit` encodes them and makes one `write_batch` call -
one yrs transaction - then releases the mutex. `Discard` releases the
mutex and applies nothing, at no cost, because nothing was applied.

```go
func (d *Doc) NewWriteTxn() *WriteTxn
func (d *Doc) Write(fn func(w *WriteTxn) error) error   // NewWriteTxn, fn, then Commit or Discard on error

func (w *WriteTxn) ReadTxn() *ReadTxn   // the scope's read view
func (w *WriteTxn) Commit() error
func (w *WriteTxn) Discard()
```

- **Reads inside a scope see the document as it was when the scope
  opened.** `w.ReadTxn()` returns a read view that shares the scope's
  hold on the mutex and caches like any `ReadTxn`; its own `Commit` is
  a no-op, since the scope owns the release. The scope's writes become
  visible to the next transaction, not to this one. That is what a
  batch means, and it is enough for the frontend's patterns: "read the
  length, then delete that much and apply a delta" reads once and
  records two ops, with nobody able to change the length in between
  because the mutex is held. `Array.Len()`'s no-transaction path reads
  through an open write scope's view exactly as it reads through an
  open `ReadTxn`.
- **Opening a `ReadTxn` or a second `WriteTxn` from inside a scope
  deadlocks**, as opening two `ReadTxn`s does today; the scope's own
  view is the way to read.
- **Argument errors are caught when recorded.** A negative index, a
  shared-type `Input` in a format position, an `UNDEFINED` embed, a
  handle from another `Doc`: the recording method notes the error, the
  scope records nothing further, and `Commit` returns that error
  without calling the module. A scope that has gone wrong commits
  nothing.
- **Module refusals arrive from `Commit` as `*WriteError`**, carrying
  the index of the refused op, the ABI code and the module's message.
  `errors.Is(err, ErrStaleNode)` is true for `STALE_REF` and
  `errors.Is(err, ErrOutOfRange)` for `OUT_OF_RANGE`; the code itself
  is for logging, as `ApplyError.Code` is. The document is unchanged.
- **A trap during `Commit`** returns a `*TrapError` and the `Doc` is
  dead, as after any trap. How many of the batch's ops yrs applied
  before the panic is unknowable, and it does not matter: the partial
  state exists only in an instance nothing will ever encode from
  again, so no peer sees it. What the agent must know is that the
  `Doc` is gone, and that its edit is not in the document - it re-syncs
  and derives the edit again from what it then reads. That is the
  answer to "a failed delta is not necessarily a no-op": from the
  outside it always is.
- **The existing write methods keep their single-call shape.**
  `MapSet`, `MapSetString`, `MapDelete`, `ArrayPush` and
  `ArrayPushString` each open a scope, record one op and commit it, so
  each is still one yrs transaction, and a sequence of them is still a
  sequence of transactions. Their error surface is unchanged.

### D8 — Offsets are UTF-16 code units

**Decision:** `doc_new` builds the document with
`Options{offset_kind: OffsetKind::Utf16, ..}`. Every index and length
that crosses the ABI - `TEXT_INSERT`, `TEXT_DELETE`, `TEXT_FORMAT`,
`TEXT_INSERT_EMBED`, a delta's retain and delete, the `len` in a rich
payload - and every index and length in the Go API counts UTF-16 code
units, which is what yjs counts. An embed counts as one unit. Go
strings are UTF-8, so the package exports `UTF16Len(s string) int`,
and the GoDoc of every method that takes an index says which units it
is in.

**What `Utf16` changes in yrs, and what it cannot.** yrs's default is
`OffsetKind::Bytes` (`doc.rs`, `Options::with_client_id`). The store's
`offset_kind` is consulted in exactly the places that turn a caller's
index into a position: `find_position`, `remove` and `insert_format`
in `types/text.rs`, the array index walks in `branch.rs`, and the
maintenance of a branch's `content_len` when an item is integrated or
deleted (`block.rs`, `transaction.rs`). For a non-string item
`ItemContent::len` is a count whatever the kind (`block.rs`), so map
and array operations are unaffected. The wire never sees the setting:
block lengths and clocks are computed with `OffsetKind::Utf16`
unconditionally at integration and at decode (`block.rs`, the two
`len(OffsetKind::Utf16)` sites), and the splits the store performs
while applying an update pass `OffsetKind::Utf16` explicitly
(`store.rs`, `block_store.rs`). Update encoding, diffing and state
vectors therefore produce the same bytes for the same document
whichever kind the store was created with; the option was never in
their path.

**How the harness proves it.** Three checks, all in step 5:

1. **Golden bytes across the version boundary.** The module built
   before the Rust change records the fixtures: yjs updates with fixed
   client IDs whose content includes `YText` with multi-byte and
   surrogate-pair characters (Swedish text, `★`, a flag emoji), and
   the module's `state_vector`, `encode_state_v1`, `encode_state_v2`,
   `diff_v1` and `diff_v2` outputs for them, including diffs against a
   partial state vector. The fixtures live in
   `testdata/golden/utf16-offsets.json` and `golden_test.go` asserts
   the current module reproduces them; the updates are regenerated
   with `testdata/node/golden.mjs` and the derived bytes by recording
   the test against the older module. Updates are compared byte for
   byte, which yrs's client ordering makes deterministic
   (`write_blocks_from` sorts clients, `store.rs`); the state vector is
   compared as a decoded set of (client, clock) pairs, because yrs
   writes it in `HashMap` order.
2. **Placement against yjs.** A yjs document holds text with
   non-ASCII content; Go inserts, deletes and formats at UTF-16 indices
   an agent would compute from yjs's `toString()`; after sync, yjs's
   `toString()` and `toDelta()` show the edit exactly where a browser
   would have put it. The same with the indices computed from Go's own
   delta, in the other direction.
3. **The existing suite.** Every current conformance test runs as it
   is, save the `Y.Text` transport case, which now carries Swedish
   copy and takes its indices from yjs; a change in any of their
   outcomes would be the wire changing.

### D9 — ABI version 2

`abi_version()` returns 2 and `abiVersion` in `wasm.go` is 2. The bump
covers, in one step: the changed payloads (D2), the input subset
(D4), the new and removed exports and the two error codes (D5), the
batch op encoding (D6), and the offset kind (D8).

A consumer whose `yrs.wasm` and binding disagree sees it at the first
`New()` or `NewWithClientID()`: `newInstance` checks exports before it
checks the version, so a stale module fails with
`yrs.wasm does not export "write_batch"; the module is stale`, and a module
that has the exports but the wrong version fails with
`yrs.wasm has ABI version 1, this binding needs 2`. Either surfaces as
the panic `New` already documents, `goyjs: create document: …`, before
any document exists and before any tree is misread. There is never
more than one version in use: the module is embedded, so the only way
to reach the mismatch is a checkout with a rebuilt binding and an
un-rebuilt module, which the `yrs.wasm` workflow's check job also
catches on push.

### D10 — What stays exactly as it is

- **`Value.RichString()`** and its contract: the rendered string for
  `KindText`, `KindXMLText` and `KindXMLElem`, `("", false)` for every
  other kind, no transaction, answered from the bytes already read.
  `Materialize` in ecollab reads only `KindString`, `KindMap` and
  `KindArray`; the named-document walk renders rich kinds through
  `RichString` and marks `KindXMLFrag` opaque. Both keep producing
  what they produce.
- **`Kind`, its numbering and `String()`.** No kind is added.
- **The read model.** `ReadTxn` holds the mutex, exports a root once
  and caches it, `Value` is a snapshot valid after `Commit` and after
  `Close`, `Doc.Map`/`Doc.Array` touch nothing, reading an absent root
  creates nothing. The cache gains ref-keyed entries for `export_ref`
  beside its root-keyed ones.
- **Updates, diffs, state vectors, `ApplyError`, `ErrEmptyUpdate`,
  `TrapError`**, and the rule that a trap kills one `Doc` and not the
  process.
- **The single-call write methods** named in D7, their semantics and
  their errors.
- **The tree encoding's scalar and JSON half**, the path encoding, the
  input rules for `UNDEFINED` through `JSON_MAP`, the depth limit and
  the count check, `mem_alloc`/`mem_free`, the packed `(ptr, len)`
  return, the error-state rules, and the origin parameter's reservation.
- **The awareness protocol**, which is pure Go and shares nothing with
  this.
- **Building.** `scripts/build-wasm.sh`, the pinned toolchain and
  dependency, the committed module, no `wasm-opt`.

## The Go API

Names and shapes; GoDoc and tests are steps 3 and 4. Every index,
length and count on a text is in UTF-16 code units.

### Reading

```go
// Handles. Doc.Map and Doc.Array are unchanged. Roots of the two
// rich kinds yrs can name:
func (d *Doc) Text(name string) *Node
func (d *Doc) XMLFragment(name string) *Node

// A Node is a handle to a YText, YXmlText, YXmlElement or
// YXmlFragment: a root by name, or a nested type by ref. It touches
// nothing until read or written.
type Node struct{ /* doc, root name or ref */ }

// Value reads the node's whole subtree under t. ok is false when a
// nested node is gone - deleted, or never integrated in this
// document - which is the read-side face of STALE_REF. A root reads
// as an empty value of its kind when the document has never seen it.
func (n *Node) Value(t *ReadTxn) (v Value, ok bool)

// Value accessors for rich kinds; each returns the zero value for
// any other kind, as the existing accessors do.
func (v Value) Node() *Node                         // nil unless KindText, KindXMLText, KindXMLElem, KindXMLFrag
func (v Value) Delta() []Run                        // KindText, KindXMLText
func (v Value) Len() int                            // KindText, KindXMLText; UTF-16 units
func (v Value) Attributes() map[string]Value        // KindText, KindXMLText, KindXMLElem
func (v Value) Attribute(key string) (Value, bool)  // as Attributes, one key
func (v Value) Tag() string                         // KindXMLElem
func (v Value) Children() []Value                   // KindXMLElem, KindXMLFrag

// Run is one op of a read delta: a text run or an embedded value,
// never both. Embed is nil for a text run. Attributes holds the
// format attributes in force over the run; its values are JSON kinds.
type Run struct {
    Text       string
    Embed      *Value
    Attributes map[string]Value
}

func UTF16Len(s string) int
```

`Value.Map()` and `Value.Array()` are unchanged in signature; the
handles they return now carry the ref the value was read with, so
they can be written through (below). `Map` and `Array` handles from
`Doc.Map`/`Doc.Array` are root handles as before.

### Writing

```go
type Attrs map[string]Input

// Input gains the JSON scalars the encoding always carried, and the
// rich constructors. Int writes INT (a yrs BigInt), which a yjs peer
// reads as a JavaScript BigInt; Float is the number a browser expects.
func Null() Input
func Bool(v bool) Input
func Int(v int64) Input
func Float(v float64) Input
func Bytes(v []byte) Input
func JSONMap(entries map[string]Input) Input
func JSONArray(items ...Input) Input
func TextValue(delta Delta) Input
func XMLTextValue(attrs Attrs, delta Delta) Input
func XMLElementValue(tag string, attrs Attrs, children ...Input) Input
func XMLFragmentValue(children ...Input) Input

// Delta is a write delta in yjs applyDelta form.
type Delta []Op
type Op struct{ /* kind, text, embed, n, attrs */ }
func Insert(text string, attrs Attrs) Op   // attrs may be nil: explicit and empty, as applyDelta's `|| {}`
func Embed(v Input, attrs Attrs) Op
func Retain(n int, attrs Attrs) Op         // attrs nil or empty: move the cursor, format nothing
func Delete(n int) Op

// Text ops. Insert inherits the formatting at index; InsertWithAttributes
// sets exactly attrs, so an empty Attrs means unformatted.
func (n *Node) Insert(w *WriteTxn, index int, text string)
func (n *Node) InsertWithAttributes(w *WriteTxn, index int, text string, attrs Attrs)
func (n *Node) InsertEmbed(w *WriteTxn, index int, embed Input, attrs Attrs)
func (n *Node) Delete(w *WriteTxn, index, length int)
func (n *Node) Format(w *WriteTxn, index, length int, attrs Attrs)
func (n *Node) ApplyDelta(w *WriteTxn, delta Delta)

// Node attributes: YText, YXmlText and YXmlElement.
func (n *Node) SetAttribute(w *WriteTxn, key string, value Input)
func (n *Node) RemoveAttribute(w *WriteTxn, key string)

// Children: YXmlElement and YXmlFragment. A child Input must be an
// XMLTextValue, XMLElementValue or XMLFragmentValue.
func (n *Node) InsertChild(w *WriteTxn, index int, child Input)
func (n *Node) PushChild(w *WriteTxn, child Input)
func (n *Node) DeleteChildren(w *WriteTxn, index, count int)

// Containers, root or nested. This is how a rich value is created
// under a map key or at an array index: the value is an
// XMLTextValue and the like, materialised whole.
func (m *Map) Set(w *WriteTxn, key string, value Input)
func (m *Map) Delete(w *WriteTxn, key string)
func (a *Array) Insert(w *WriteTxn, index int, value Input)
func (a *Array) Push(w *WriteTxn, value Input)
func (a *Array) Delete(w *WriteTxn, index, count int)
```

The recording methods return nothing; every failure is reported by
`Commit` (D7). Which can fail and how:

- **Any op whose target is a nested node:** `ErrStaleNode`, when the
  node is gone by the time the batch runs.
- **`Insert`, `InsertWithAttributes`, `InsertEmbed`, `Delete`,
  `Format`, `ApplyDelta`, `InsertChild`, `DeleteChildren`,
  `Array.Insert`, `Array.Delete`:** `ErrOutOfRange`, by the ledger
  rule in D6 - for `ApplyDelta`, when the cumulative retains and
  deletes run past the text's length.
- **Ops applied to a node of the wrong kind** (a text op on a map, a
  child op on a text): a `*WriteError` with `INVALID_ARGUMENT`. This is
  a caller bug: refs never change kind.
- **A format `Attrs` holding a shared-type `Input`, an `UNDEFINED`
  embed, a child that is not an XML value, a negative index or count,
  a handle from another `Doc`:** caught when recorded, returned by
  `Commit`, nothing sent.
- **A trap:** `*TrapError`; the `Doc` is dead.
- **`Map.Delete` of an absent key**, or of a key in a root the
  document has never seen: a successful no-op, as now.

### Creating a rich value where none exists

The frontend's create-if-absent under `_collab` is the one place the
library can only make the *local* half safe, and it should say so. The
safe local pattern is:

```go
err := doc.Write(func(w *goyjs.WriteTxn) error {
    t := w.ReadTxn()
    app, ok := collab.Get(t, appID)             // read under the scope: nobody can change it before Commit
    if !ok || app.Kind() != goyjs.KindMap {
        collab.Set(w, appID, goyjs.MapValue(map[string]goyjs.Input{
            field: goyjs.XMLTextValue(nil, seed),
        }))
        return nil
    }
    if _, exists := app.Map().Get(t, field); !exists {
        app.Map().Set(w, field, goyjs.XMLTextValue(nil, seed))
    }
    return nil
})
```

The read and the conditional create are one scope, so a concurrent
create from another goroutine on the same `Doc` cannot slip between
them. A concurrent create by a **peer** still can, because Yjs
resolves two sets of the same map key to one winner and the loser's
subtree - including any text typed into it - is deleted, and nothing
on the wire prevents it. What goyjs gives the caller is `ErrStaleNode`
on the next write to the loser and `ok == false` on the next read,
instead of silent acceptance. The
ecollab step documents the pattern and names the hazard; the goyjs
step gives it the primitives.

## Deviations from yjs, collected

Every place this design does something the reference does not, with
the reason, so the conformance step can assert them deliberately
rather than discover them:

1. **Out-of-range indices are refused** (`OUT_OF_RANGE`) where yjs
   appends, truncates or inserts newlines. Reason: an agent's stale
   index must not be placed somewhere else.
2. **Writes into a deleted type are refused** (`STALE_REF`) where yjs
   accepts and discards them. Reason: the frontend detects exactly this
   after the fact; refusing it up front loses nothing and hides nothing.
3. **`applyDelta` never strips a trailing newline.** yjs's `sanitize`
   flag does so only when set to `false`, a Quill accommodation; the
   frontend passes `sanitize: false` only where the last op is an embed
   and nothing is stripped. Reason: literal application is what every
   caller here wants, and the flag's semantics are not worth
   reproducing.
4. **`undefined` cannot be written as an attribute value.** yjs stores
   it; reading it back yields `undefined`, which yjs treats as absent.
   Reason: writing something that reads as absent is a bug in the
   caller.

Everything else - inheritance of formatting on a plain insert,
negation of unnamed attributes on an explicit one, `null` as removal,
delta packing, embed semantics, map-set replacement, root creation
writing nothing - follows yjs as read in `YText.js`, `YXmlText.js`,
`YXmlElement.js`, `YXmlFragment.js` and `AbstractType.js`.

## What the conformance step must cover

So the design is testable as written. Each case runs against the Node
harness, which gains commands for `toDelta`, `applyDelta`, `format`,
`delete`, `insert`, `getAttributes`, `setAttribute` and a recursive
snapshot of a `Y.XmlText` with its embedded nodes:

- A Go delta of a yjs-authored `Y.XmlText` equals yjs's `toDelta()`
  for the frontend's body shape: embedded blocks with `type`, `class`,
  `id` and a JSON-object `properties`, text runs with marks, and an
  inline embedded node inside a block. Attributes compared as maps,
  order-free.
- Each write op, applied in Go and synced to yjs, produces the
  `toDelta()` and `toString()` yjs produces for the same op made
  natively: insert inheriting, insert explicit, embed with attributes,
  delete, format with a set and with a `null`, `setAttribute` of a
  string and of an object, `removeAttribute`, child insert and delete
  on a fragment.
- A round trip in both directions: a delta yjs made, read in Go,
  written into a fresh Go document with `XMLTextValue`, synced back to
  a fresh yjs document, equals the original `toDelta()`; and the
  reverse.
- `applyDelta` with a mix of inserts, embeds, retains with attributes
  and deletes produces one update, and yjs's `toDelta()` after it
  matches yjs's own `applyDelta` of the same delta.
- UTF-16: every case above with Swedish text and a surrogate pair in
  the run being edited.
- Refusals: an out-of-range index, a stale ref after yjs deletes the
  block, a shared type in a format attribute, an echoed export as
  input - each refused with its code and with the document's update
  unchanged.
- The golden fixtures of D8, and the whole existing suite.
