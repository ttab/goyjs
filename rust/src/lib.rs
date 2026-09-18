//! yrs behind a flat ABI for the goyjs Go binding.
//!
//! The crate compiles to `wasm32-wasip1` and is run under wazero, one
//! instance per `goyjs.Doc`. Every export takes and returns integers;
//! anything larger crosses as bytes in linear memory, written by Go
//! into a `mem_alloc` buffer or handed back as a packed (pointer,
//! length) pair the Go side reads and then `mem_free`s. Document
//! content crosses in the tree encoding of `tree.rs`; writes cross as
//! the batch encoding of `write.rs`.
//!
//! docs/abi.md is the specification of everything exported here. The
//! two must move together: the module is a committed build artifact
//! and the Go binding is written against exactly the exports below.
//!
//! Transactions never cross the boundary. Each export opens the yrs
//! transaction it needs and commits it before returning, so the Go
//! binding's notion of a transaction is its own mutex, not a yrs
//! handle. A batch of writes is one call and one transaction, which is
//! what lets a read hold no module state and what lets a panic anywhere
//! leave nothing to clean up: with `panic = "abort"` a yrs panic traps
//! the instance, wazero reports the trap as an error, and the Go side
//! discards the Doc.
//!
//! Every index and length that crosses the boundary is in UTF-16 code
//! units. The document is created with `OffsetKind::Utf16` so that an
//! index means the same thing here as it does to a yjs peer.

mod error;
mod handles;
mod input;
mod mem;
mod path;
mod refs;
mod tree;
mod write;

#[cfg(test)]
mod tests;

use std::sync::Arc;

use yrs::updates::decoder::Decode;
use yrs::updates::encoder::Encode;
use yrs::{Array, Doc, Map, OffsetKind, Options, Out, ReadTxn, StateVector, Transact, Update};

use error::{fail, run_buffer, run_status, run_value, Failure, INVALID_ARGUMENT};
use path::Segment;
use write::{Action, Op, Target, ROOT_ARRAY, ROOT_MAP, ROOT_TEXT, ROOT_XML_FRAGMENT};

/// Version of the export set and the encodings. The Go binding checks
/// it at load so a module rebuilt from older source fails loudly
/// instead of misreading a tree.
pub const ABI_VERSION: u32 = 2;

#[no_mangle]
pub extern "C" fn abi_version() -> u32 {
    ABI_VERSION
}

/// Largest client ID yjs can represent: IDs are 53-bit so they survive
/// a JavaScript number. yrs masks the high bits silently, which would
/// make the ID read back differently from the one asked for, so the
/// ABI refuses them instead.
const MAX_CLIENT_ID: u64 = (1 << 53) - 1;

/// Creates a document. `client_id` 0 asks yrs to generate one, as
/// `Doc::new` does; any other value up to 2^53-1 is used as is. The
/// document counts text offsets in UTF-16 code units, as yjs does.
/// Returns the handle, or 0 on failure.
#[no_mangle]
pub extern "C" fn doc_new(client_id: u64) -> u32 {
    run_value(0, || {
        if client_id > MAX_CLIENT_ID {
            return Err(fail(
                INVALID_ARGUMENT,
                format!("client id {client_id} exceeds the 53-bit range yjs allows"),
            ));
        }

        Ok(handles::insert(new_doc(client_id)))
    })
}

/// A document counting text offsets in UTF-16 code units. `client_id`
/// 0 asks yrs to generate one.
fn new_doc(client_id: u64) -> Doc {
    let mut options = if client_id == 0 {
        Options::default()
    } else {
        Options::with_client_id(yrs::ClientID::new(client_id))
    };
    options.offset_kind = OffsetKind::Utf16;

    Doc::with_options(options)
}

/// Drops a document and frees everything it holds. The handle is dead
/// afterwards.
#[no_mangle]
pub extern "C" fn doc_destroy(doc: u32) -> i32 {
    run_status(|| handles::remove(doc))
}

/// The document's client ID. Returns 0 and records `BAD_HANDLE` for an
/// unknown handle; a live document's ID is never 0 unless it was
/// created with one, which `doc_new` does not allow.
#[no_mangle]
pub extern "C" fn doc_client_id(doc: u32) -> u64 {
    run_value(0, || Ok(handles::get(doc)?.client_id().get()))
}

/// Applies a lib0 v1 update. `DECODE` if the bytes are not an update,
/// `APPLY` if they are but cannot be integrated. The document's state
/// after a failed apply is unspecified, as it is with yrs itself.
#[no_mangle]
pub extern "C" fn apply_v1(doc: u32, ptr: u32, len: u32) -> i32 {
    run_status(|| {
        let update = Update::decode_v1(unsafe { mem::bytes(ptr, len) })?;

        apply(doc, update)
    })
}

/// Applies a lib0 v2 update. See `apply_v1`.
#[no_mangle]
pub extern "C" fn apply_v2(doc: u32, ptr: u32, len: u32) -> i32 {
    run_status(|| {
        let update = Update::decode_v2(unsafe { mem::bytes(ptr, len) })?;

        apply(doc, update)
    })
}

fn apply(doc: u32, update: Update) -> Result<(), Failure> {
    let doc = handles::get(doc)?;
    let mut txn = doc.transact_mut();

    txn.apply_update(update)?;

    Ok(())
}

/// The document's state vector, lib0 v1 encoded.
#[no_mangle]
pub extern "C" fn state_vector(doc: u32) -> u64 {
    run_buffer(|| {
        let doc = handles::get(doc)?;
        let txn = doc.transact();

        Ok(txn.state_vector().encode_v1())
    })
}

/// The whole document as a lib0 v1 update.
#[no_mangle]
pub extern "C" fn encode_state_v1(doc: u32) -> u64 {
    run_buffer(|| diff(doc, &[], false))
}

/// The whole document as a lib0 v2 update.
#[no_mangle]
pub extern "C" fn encode_state_v2(doc: u32) -> u64 {
    run_buffer(|| diff(doc, &[], true))
}

/// Everything the document holds that the given lib0 v1 state vector
/// does not, as a lib0 v1 update. An empty state vector means the
/// whole document. `DECODE` if the state vector does not parse.
#[no_mangle]
pub extern "C" fn diff_v1(doc: u32, sv_ptr: u32, sv_len: u32) -> u64 {
    run_buffer(|| diff(doc, unsafe { mem::bytes(sv_ptr, sv_len) }, false))
}

/// As `diff_v1`, encoded as a lib0 v2 update. The state vector is
/// still v1 encoded; there is only one state vector format.
#[no_mangle]
pub extern "C" fn diff_v2(doc: u32, sv_ptr: u32, sv_len: u32) -> u64 {
    run_buffer(|| diff(doc, unsafe { mem::bytes(sv_ptr, sv_len) }, true))
}

fn diff(doc: u32, sv: &[u8], v2: bool) -> Result<Vec<u8>, Failure> {
    let sv = if sv.is_empty() {
        StateVector::default()
    } else {
        StateVector::decode_v1(sv)?
    };

    let doc = handles::get(doc)?;
    let txn = doc.transact();

    Ok(if v2 {
        txn.encode_diff_v2(&sv)
    } else {
        txn.encode_diff_v1(&sv)
    })
}

/// Encodes the value at a key path under a named root as a tree.
///
/// `root_kind` says what the root is: a YMap (`0`), a YArray (`1`), a
/// YText (`2`) or a YXmlFragment (`3`) - the four kinds yrs can name.
/// A root the document has never seen encodes as an empty value of
/// that kind, which is what a reader sees from yjs too. The path
/// (`path.rs`) descends through nested YMaps by key and YArrays by
/// index. A segment that does not resolve - an absent key, an index
/// out of range, a parent that is not a container - yields the
/// `UNDEFINED` tag rather than an error, so the Go binding can answer
/// "not present" without inspecting an error code. Errors are for
/// arguments the module cannot read at all.
///
/// Reading creates nothing: an absent root stays absent.
#[no_mangle]
pub extern "C" fn export(
    doc: u32,
    root_kind: u32,
    root_ptr: u32,
    root_len: u32,
    path_ptr: u32,
    path_len: u32,
) -> u64 {
    run_buffer(|| {
        let root = utf8("root name", unsafe { mem::bytes(root_ptr, root_len) })?;
        let segments = path::decode(unsafe { mem::bytes(path_ptr, path_len) })?;
        let doc = handles::get(doc)?;
        let txn = doc.transact();

        let (mut current, empty) = match u8::try_from(root_kind) {
            Ok(ROOT_MAP) => (txn.get_map(root).map(Out::YMap), tree::MAP),
            Ok(ROOT_ARRAY) => (txn.get_array(root).map(Out::YArray), tree::ARRAY),
            Ok(ROOT_TEXT) => (txn.get_text(root).map(Out::YText), tree::TEXT),
            Ok(ROOT_XML_FRAGMENT) => (
                txn.get_xml_fragment(root).map(Out::YXmlFragment),
                tree::XML_FRAG,
            ),
            _ => return Err(fail(
                INVALID_ARGUMENT,
                format!(
                    "root kind {root_kind} is not map (0), array (1), text (2) or xml fragment (3)"
                ),
            )),
        };

        for seg in &segments {
            current = match (current, seg) {
                (Some(Out::YMap(m)), Segment::Key(k)) => m.get(&txn, k),
                (Some(Out::YArray(a)), Segment::Index(i)) => a.get(&txn, *i),
                _ => None,
            };

            if current.is_none() {
                break;
            }
        }

        Ok(match current {
            Some(out) => {
                let mut enc = tree::Encoder::new();
                enc.out(&out, &txn);
                enc.into_vec()
            }
            None if segments.is_empty() => tree::empty_root(empty),
            None => tree::undefined(),
        })
    })
}

/// Encodes the subtree of the nested type held by the item
/// `(client, clock)`, or `UNDEFINED` when the document holds no such
/// item, it is not a shared type, or it has been deleted.
#[no_mangle]
pub extern "C" fn export_ref(doc: u32, client: u64, clock: u32) -> u64 {
    run_buffer(|| {
        let doc = handles::get(doc)?;
        let txn = doc.transact();

        Ok(match refs::lookup(&txn, client, clock) {
            Ok(branch) => {
                let mut enc = tree::Encoder::new();
                enc.out(&refs::branch_out(branch), &txn);
                enc.into_vec()
            }
            Err(_) => tree::undefined(),
        })
    })
}

/// Applies a batch of write ops as one yrs transaction, or refuses the
/// whole batch and leaves the document unchanged. `write.rs` is the
/// batch encoding; a refusal names the op in `last_error_index`. Origin
/// bytes, if any, tag the transaction as `TransactionMut::origin`.
///
/// The name carries a suffix because bare `write` is libc's `write(2)`
/// in every sysroot the crate links against, and a second definition
/// takes over the C library's - the native test binary segfaults on its
/// first line of output. `mem_alloc` and `mem_free` carry their prefix
/// for the same reason.
#[no_mangle]
pub extern "C" fn write_batch(
    doc: u32,
    ops_ptr: u32,
    ops_len: u32,
    origin_ptr: u32,
    origin_len: u32,
) -> i32 {
    run_status(|| {
        let ops = write::decode(unsafe { mem::bytes(ops_ptr, ops_len) })?;
        let origin = unsafe { mem::bytes(origin_ptr, origin_len) };
        let doc = handles::get(doc)?;

        write::apply(&doc, ops, origin)
    })
}

/// Sets `key` in the named root YMap to the decoded input value,
/// replacing whatever was there. The root is created if absent. This
/// is the one-op form of `write_batch` with `MAP_SET` on a root
/// target, and goes through the same validation and the same
/// transaction.
#[no_mangle]
pub extern "C" fn map_set(
    doc: u32,
    root_ptr: u32,
    root_len: u32,
    key_ptr: u32,
    key_len: u32,
    input_ptr: u32,
    input_len: u32,
    origin_ptr: u32,
    origin_len: u32,
) -> i32 {
    run_status(|| {
        let root = utf8("root name", unsafe { mem::bytes(root_ptr, root_len) })?;
        let key = utf8("key", unsafe { mem::bytes(key_ptr, key_len) })?;
        let value = tree::decode_input(unsafe { mem::bytes(input_ptr, input_len) })?;
        let origin = unsafe { mem::bytes(origin_ptr, origin_len) };
        let doc = handles::get(doc)?;

        let op = Op {
            target: root_target(ROOT_MAP, root),
            action: Action::MapSet {
                key: Arc::from(key),
                value,
            },
        };

        write::apply(&doc, vec![op], origin)
    })
}

/// Removes `key` from the named root YMap. A missing key, or a root the
/// document has never seen, is a successful no-op: the caller wanted
/// the key gone and it is. The one-op form of `write_batch` with
/// `MAP_DELETE`.
#[no_mangle]
pub extern "C" fn map_delete(
    doc: u32,
    root_ptr: u32,
    root_len: u32,
    key_ptr: u32,
    key_len: u32,
    origin_ptr: u32,
    origin_len: u32,
) -> i32 {
    run_status(|| {
        let root = utf8("root name", unsafe { mem::bytes(root_ptr, root_len) })?;
        let key = utf8("key", unsafe { mem::bytes(key_ptr, key_len) })?;
        let origin = unsafe { mem::bytes(origin_ptr, origin_len) };
        let doc = handles::get(doc)?;

        let op = Op {
            target: root_target(ROOT_MAP, root),
            action: Action::MapDelete {
                key: Arc::from(key),
            },
        };

        write::apply(&doc, vec![op], origin)
    })
}

/// Appends the decoded input value to the named root YArray, creating
/// the root if absent. The one-op form of `write_batch` with
/// `ARRAY_PUSH`.
#[no_mangle]
pub extern "C" fn array_push(
    doc: u32,
    root_ptr: u32,
    root_len: u32,
    input_ptr: u32,
    input_len: u32,
    origin_ptr: u32,
    origin_len: u32,
) -> i32 {
    run_status(|| {
        let root = utf8("root name", unsafe { mem::bytes(root_ptr, root_len) })?;
        let value = tree::decode_input(unsafe { mem::bytes(input_ptr, input_len) })?;
        let origin = unsafe { mem::bytes(origin_ptr, origin_len) };
        let doc = handles::get(doc)?;

        let op = Op {
            target: root_target(ROOT_ARRAY, root),
            action: Action::ArrayPush { value },
        };

        write::apply(&doc, vec![op], origin)
    })
}

fn root_target(kind: u8, name: &str) -> Target {
    Target::Root {
        kind,
        name: name.to_owned(),
    }
}

fn utf8<'a>(what: &str, b: &'a [u8]) -> Result<&'a str, Failure> {
    std::str::from_utf8(b).map_err(|e| fail(INVALID_ARGUMENT, format!("{what} is not UTF-8: {e}")))
}
