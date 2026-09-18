//! Sticky positions behind the ABI: a place in a sequence named by the
//! identity of what is there rather than by counting, so that it stays
//! the same place while peers edit around it. yjs calls it a relative
//! position, yrs a `StickyIndex`.
//!
//! Two exports. `position_at` computes the anchor of a position at an
//! index in a sequence, as yjs's `createRelativePositionFromTypeIndex`
//! computes it: the ID of the unit at the index - one UTF-16 code unit
//! of a text, one element of an array, one child of an XML node - or,
//! when there is no such unit because the position is at the end of
//! the type or the type is empty, the type itself. `position_resolve`
//! maps an anchor back onto the document as it is now, as yjs's
//! `createAbsolutePositionFromRelativePosition` does: the type the
//! anchored unit lives in and its offset there, recounted from what is
//! live to its left.
//!
//! The encodings of a position - the binary and JSON forms yjs
//! defines - are the Go binding's; only the anchor's scalars cross the
//! boundary. docs/abi.md §"Position encodings" is the specification of
//! what does.
//!
//! Every index and offset is in UTF-16 code units for a text, and an
//! index that falls between the two units of a surrogate pair is
//! refused on the way in and reported on the way out, as the write path
//! refuses it.
//!
//! yrs keeps its item list private to the crate, so the module walks
//! nothing itself: creation is `StickyIndex::at`, whose iterator skips
//! deleted and non-countable items and lands on the unit at the index
//! as yjs's loop does, with the one case it declines - `After` at the
//! end of the type - answered here; resolution is `get_offset`, which
//! reproduces yjs's walk branch for branch, with the outcomes yjs folds
//! into `null` or a plausible offset told apart around it.

use yrs::branch::BranchPtr;
use yrs::types::TypeRef;
use yrs::{Assoc, BranchID, ClientID, ReadTxn, StickyIndex, ID};

use crate::error::{fail, Failure, INVALID_ARGUMENT, OUT_OF_RANGE, STALE_REF, UNSEEN};
use crate::ledger::Sequence;
use crate::refs;
use crate::tree::{self, Encoder};
use crate::write::{type_name, Target, ROOT_MAP, ROOT_TEXT};

/// Anchor tag: the unit with the ID that follows.
pub const ANCHOR_ITEM: u8 = 0;
/// Anchor tag: the type itself. Nothing follows; the caller knows the
/// type, having named it as the target.
pub const ANCHOR_TYPE: u8 = 1;

/// `position_resolve` scope: an item anchor, `(client, clock)`.
pub const SCOPE_ITEM: u32 = 0;
/// `position_resolve` scope: a root type, by name.
pub const SCOPE_ROOT: u32 = 1;
/// `position_resolve` scope: a nested type, by the `(client, clock)` of
/// the item holding it.
pub const SCOPE_NESTED: u32 = 2;

/// Largest client ID yjs can represent; see `MAX_CLIENT_ID` in lib.rs.
/// yrs masks larger values, which would make a position resolve
/// against a different client than the one it names.
const MAX_CLIENT_ID: u64 = (1 << 53) - 1;

/// The association an `assoc` argument names: `Before` for a negative
/// value, `After` otherwise, as yjs reads `assoc < 0`.
fn assoc_of(assoc: i32) -> Assoc {
    if assoc < 0 {
        Assoc::Before
    } else {
        Assoc::After
    }
}

/// The tree tag of a type a position can be placed in, and whether its
/// offsets are UTF-16 units that must not fall inside a surrogate pair.
/// A map is refused - it has no order for a position to hold - and so
/// is anything that is not a shared sequence. `Undefined` is a root
/// learned from peers' updates and never written through, whose kind
/// yrs does not know yet; it is reported as such.
fn sequence_kind(type_ref: &TypeRef) -> Result<(u8, bool), Failure> {
    match type_ref {
        TypeRef::Text => Ok((tree::TEXT, true)),
        TypeRef::XmlText => Ok((tree::XML_TEXT, true)),
        TypeRef::Array => Ok((tree::ARRAY, false)),
        TypeRef::XmlElement(_) => Ok((tree::XML_ELEM, false)),
        TypeRef::XmlFragment => Ok((tree::XML_FRAG, false)),
        TypeRef::Undefined => Ok((tree::UNDEFINED, false)),
        TypeRef::Map => Err(fail(
            INVALID_ARGUMENT,
            "a position cannot be placed in a YMap: a map has no order",
        )),
        other => Err(fail(
            INVALID_ARGUMENT,
            format!("a position cannot be placed in {}", type_name(other)),
        )),
    }
}

/// The anchor of a position at `index` in the target, encoded as
/// docs/abi.md §"Position encodings" lays out.
pub fn at<T: ReadTxn>(
    txn: &T,
    target: &Target,
    index: u32,
    assoc: i32,
) -> Result<Vec<u8>, Failure> {
    let assoc = assoc_of(assoc);

    let (branch, root_kind) = match target {
        Target::Root { kind, name } => {
            if *kind == ROOT_MAP {
                return Err(fail(
                    INVALID_ARGUMENT,
                    "a position cannot be placed in a YMap: a map has no order",
                ));
            }

            let branch = match BranchID::get_root(txn, name.as_str()) {
                Some(branch) => crate::root_branch(name, branch, *kind)?,
                None => {
                    // A root the document has never seen is empty, and
                    // reading creates nothing: the only position in it
                    // is at 0, anchored to the type.
                    if index > 0 {
                        return Err(past_end(index, 0));
                    }

                    return Ok(encode_anchor(None));
                }
            };

            (branch, Some(*kind))
        }
        Target::Ref { client, clock } => (refs::lookup(txn, *client, *clock)?, None),
    };

    let (_, text) = sequence_kind(branch.type_ref())?;
    // A root of unknown kind is read under the kind the caller asked
    // for, as `export` reads it; asked as a text, it is checked as one.
    let text = text || root_kind == Some(ROOT_TEXT);

    let len = branch.content_len();
    if index > len {
        return Err(past_end(index, len));
    }

    if text && !text_units(txn, branch).boundary(index as usize) {
        return Err(splits_pair(index));
    }

    // yjs anchors a position at the end of a type with `After`, and any
    // position in an empty type, to the type itself. `StickyIndex::at`
    // answers None for exactly that case, so it is answered here.
    if assoc == Assoc::After && index == len {
        return Ok(encode_anchor(None));
    }

    let sticky = StickyIndex::at(txn, branch, index, assoc).ok_or_else(|| {
        fail(
            INVALID_ARGUMENT,
            format!("yrs could not anchor index {index} in a sequence of length {len}"),
        )
    })?;

    Ok(encode_anchor(sticky.id().copied()))
}

/// The type and offset an anchor maps to now, encoded as docs/abi.md
/// §"Position encodings" lays out. `client` and `clock` are read for
/// the item and nested scopes, `name` for the root scope.
pub fn resolve<T: ReadTxn>(
    txn: &T,
    scope: u32,
    client: u64,
    clock: u32,
    name: &str,
    assoc: i32,
) -> Result<Vec<u8>, Failure> {
    let assoc = assoc_of(assoc);

    match scope {
        SCOPE_ROOT => resolve_root(txn, name, assoc),
        SCOPE_ITEM | SCOPE_NESTED => {
            if client > MAX_CLIENT_ID {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!("client id {client} exceeds the 53-bit range yjs allows"),
                ));
            }

            let id = ID::new(ClientID::new(client), clock);
            unseen(txn, &id)?;

            if scope == SCOPE_ITEM {
                resolve_item(txn, id, assoc)
            } else {
                resolve_nested(txn, id, assoc)
            }
        }
        other => Err(fail(
            INVALID_ARGUMENT,
            format!("position scope {other} is not item (0), root (1) or nested (2)"),
        )),
    }
}

/// An item anchor: the position follows the unit with that ID.
///
/// yjs answers the offset as the live content to the left of the unit
/// plus, for a live unit, its own place - `1` more for `Before`, which
/// names the gap after it. yrs's `get_offset` computes the same number,
/// so it is asked under both associations: a live countable unit
/// answers two offsets one apart, and a unit that has been deleted
/// answers the same offset twice, because yjs counts a deleted unit as
/// zero width and collapses the position to where it was. That
/// difference is how the module learns the unit's deleted flag, which
/// yrs does not expose. A unit that was never countable - a format
/// marker, which no yjs producer anchors to - reads as deleted too,
/// since yjs resolves it identically.
fn resolve_item<T: ReadTxn>(txn: &T, id: ID, assoc: Assoc) -> Result<Vec<u8>, Failure> {
    let collected = || {
        fail(
            STALE_REF,
            format!(
                "position anchor ({}, {}) names content the document has garbage-collected",
                id.client.get(),
                id.clock
            ),
        )
    };

    let after = StickyIndex::from_id(id, Assoc::After)
        .get_offset(txn)
        .ok_or_else(collected)?;
    let before = StickyIndex::from_id(id, Assoc::Before)
        .get_offset(txn)
        .ok_or_else(collected)?;

    let branch = after.branch;
    if branch.is_deleted() {
        return Err(fail(
            STALE_REF,
            format!(
                "position anchor ({}, {}) lies in a shared type that has been deleted",
                id.client.get(),
                id.clock
            ),
        ));
    }

    let (kind, text) = sequence_kind(branch.type_ref())?;
    let deleted = after.index == before.index;
    let index = if assoc == Assoc::After {
        after.index
    } else {
        before.index
    };

    if text && !text_units(txn, branch).boundary(index as usize) {
        return Err(splits_pair(index));
    }

    Ok(encode_resolved(kind, &branch.id(), index, deleted))
}

/// A nested-type anchor: the position is at the start or the end of
/// the type the item holds.
fn resolve_nested<T: ReadTxn>(txn: &T, id: ID, assoc: Assoc) -> Result<Vec<u8>, Failure> {
    let branch = BranchID::get_nested(txn, &id).ok_or_else(|| {
        fail(
            STALE_REF,
            format!(
                "position type ({}, {}) names no shared type: garbage-collected, or not a type",
                id.client.get(),
                id.clock
            ),
        )
    })?;

    if branch.is_deleted() {
        return Err(fail(
            STALE_REF,
            format!(
                "position type ({}, {}) names a deleted shared type",
                id.client.get(),
                id.clock
            ),
        ));
    }

    let (kind, _) = sequence_kind(branch.type_ref())?;

    Ok(encode_resolved(
        kind,
        &branch.id(),
        edge(branch, assoc),
        false,
    ))
}

/// A root anchor: the position is at the start or the end of the root
/// with that name. A root the document has never seen answers as the
/// empty type of unknown kind it would read as, and is not created:
/// yjs's `doc.get(tname)` creates an untyped root and answers offset 0,
/// and this is that answer without the side effect.
fn resolve_root<T: ReadTxn>(txn: &T, name: &str, assoc: Assoc) -> Result<Vec<u8>, Failure> {
    let id = BranchID::Root(name.into());

    match BranchID::get_root(txn, name) {
        Some(branch) => {
            let (kind, _) = sequence_kind(branch.type_ref())?;

            Ok(encode_resolved(kind, &id, edge(branch, assoc), false))
        }
        None => Ok(encode_resolved(tree::UNDEFINED, &id, 0, false)),
    }
}

/// The offset of a type-anchored position: the type's length for
/// `After`, 0 for `Before`.
fn edge(branch: BranchPtr, assoc: Assoc) -> u32 {
    if assoc == Assoc::After {
        branch.content_len()
    } else {
        0
    }
}

/// Refuses an ID the document has not received: its state for the
/// client is at or below the clock. The peer that made the position is
/// ahead of this document, and the response is to sync, not to re-read;
/// hence a code of its own rather than `STALE_REF`.
fn unseen<T: ReadTxn>(txn: &T, id: &ID) -> Result<(), Failure> {
    let state = txn.state_vector().get(&id.client);
    if state <= id.clock {
        return Err(fail(
            UNSEEN,
            format!(
                "position names ({}, {}), which the document has not received: its state for that client is {state}",
                id.client.get(),
                id.clock
            ),
        ));
    }

    Ok(())
}

/// The UTF-16 units of a text, for the surrogate-pair boundary test.
fn text_units<T: ReadTxn>(txn: &T, branch: BranchPtr) -> Sequence {
    Sequence::of_text(txn, branch)
}

fn past_end(index: u32, len: u32) -> Failure {
    fail(
        OUT_OF_RANGE,
        format!("position index {index} is past the end of a target of length {len}"),
    )
}

fn splits_pair(index: u32) -> Failure {
    fail(
        OUT_OF_RANGE,
        format!("position index {index} falls inside a surrogate pair"),
    )
}

/// `anchor := 0x00 varuint client, varuint clock | 0x01`.
fn encode_anchor(id: Option<ID>) -> Vec<u8> {
    let mut enc = Encoder::new();

    match id {
        Some(id) => {
            enc.tag(ANCHOR_ITEM);
            enc.varuint(id.client.get());
            enc.varuint(u64::from(id.clock));
        }
        None => enc.tag(ANCHOR_TYPE),
    }

    enc.into_vec()
}

/// `resolved := kind:u8, type, varuint index, deleted:u8` with
/// `type := 0x00 string name | 0x01 varuint client, varuint clock`,
/// the tree encoding's ref markers with the root's name added.
fn encode_resolved(kind: u8, id: &BranchID, index: u32, deleted: bool) -> Vec<u8> {
    let mut enc = Encoder::new();
    enc.tag(kind);

    match id {
        BranchID::Root(name) => {
            enc.tag(tree::REF_ROOT);
            enc.str(name);
        }
        BranchID::Nested(id) => {
            enc.tag(tree::REF_NESTED);
            enc.varuint(id.client.get());
            enc.varuint(u64::from(id.clock));
        }
    }

    enc.varuint(u64::from(index));
    enc.tag(u8::from(deleted));

    enc.into_vec()
}
