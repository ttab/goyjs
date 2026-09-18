//! The write path behind `write_batch`: a batch of ops validated whole
//! and applied as one yrs transaction.
//!
//! ```text
//! batch   := varuint count, count × wop
//! wop     := kind:u8, target, payload
//! target  := 0x00 root_kind:u8, string name      a named root, created if absent
//!          | 0x01 varuint client, varuint clock   a nested type by ref
//! ```
//!
//! `apply` runs in three phases. Root targets are created first,
//! because yrs needs the store to itself to create a root and creating
//! one writes nothing. Then, under a read transaction, every ref is
//! resolved, every target checked against the kind its op needs, and
//! every index and length checked against a ledger (`ledger.rs`) of
//! what each target holds, initialised from the document and advanced
//! op by op as if the ops had applied. Only then does one
//! `transact_mut` open, apply the ops in order and commit. A refused
//! batch has changed nothing, and the failure names the op that was
//! refused.
//!
//! Every index and length is in UTF-16 code units, which is what the
//! document is configured to count and what yjs counts. An index that
//! falls between the two units of a surrogate pair is refused as one
//! past the end is: yrs would place the edit on a character boundary
//! but count it where the caller said, and the update would describe
//! a document no yjs peer reconstructs the same way.
//!
//! The validation also follows what the ops remove. A map set or
//! delete takes out the shared type the key held, an attribute set or
//! remove the one the attribute held, a range delete every shared type
//! in the range - each with everything nested under it. A later op of
//! the same batch whose target is among them is refused as stale, as
//! it would be had a peer deleted the type first: yrs would otherwise
//! integrate the write into a deleted type, where no peer can see it,
//! or panic removing from one.

use std::collections::HashMap;
use std::sync::Arc;

use yrs::branch::{Branch, BranchPtr};
use yrs::types::text::YChange;
use yrs::types::{Attrs, TypeRef};
use yrs::{
    Array, ArrayRef, Doc, Map, MapRef, ReadTxn, Text, TextRef, Transact, TransactionMut, Xml,
    XmlElementRef, XmlFragment, XmlFragmentRef, XmlTextRef,
};

use crate::error::{fail, Failure, INVALID_ARGUMENT, STALE_REF};
use crate::input::{DeltaOp, Input};
use crate::ledger::Sequence;
use crate::refs::{self, branch_of, out_branch};
use crate::tree::{self, Decoder};

/// Root kind: a YMap.
pub const ROOT_MAP: u8 = 0;
/// Root kind: a YArray.
pub const ROOT_ARRAY: u8 = 1;
/// Root kind: a YText.
pub const ROOT_TEXT: u8 = 2;
/// Root kind: a YXmlFragment.
pub const ROOT_XML_FRAGMENT: u8 = 3;

pub const TARGET_ROOT: u8 = 0;
pub const TARGET_REF: u8 = 1;

pub const MAP_SET: u8 = 0;
pub const MAP_DELETE: u8 = 1;
pub const ARRAY_INSERT: u8 = 2;
pub const ARRAY_PUSH: u8 = 3;
pub const ARRAY_DELETE: u8 = 4;
pub const TEXT_INSERT: u8 = 5;
pub const TEXT_INSERT_EMBED: u8 = 6;
pub const TEXT_DELETE: u8 = 7;
pub const TEXT_FORMAT: u8 = 8;
pub const TEXT_APPLY_DELTA: u8 = 9;
pub const ATTR_SET: u8 = 10;
pub const ATTR_REMOVE: u8 = 11;
pub const XML_INSERT: u8 = 12;
pub const XML_PUSH: u8 = 13;
pub const XML_DELETE: u8 = 14;

/// What an op is applied to.
pub enum Target {
    Root { kind: u8, name: String },
    Ref { client: u64, clock: u32 },
}

/// What an op does. Indices and counts are UTF-16 units for texts and
/// element counts for arrays and XML nodes.
pub enum Action {
    MapSet {
        key: Arc<str>,
        value: Input,
    },
    MapDelete {
        key: Arc<str>,
    },
    ArrayInsert {
        index: u32,
        value: Input,
    },
    ArrayPush {
        value: Input,
    },
    ArrayDelete {
        index: u32,
        n: u32,
    },
    /// `attrs` None inherits the formatting in force at `index`; Some
    /// sets exactly those attributes, an empty map meaning unformatted.
    TextInsert {
        index: u32,
        text: String,
        attrs: Option<Attrs>,
    },
    TextInsertEmbed {
        index: u32,
        value: Input,
        attrs: Attrs,
    },
    TextDelete {
        index: u32,
        n: u32,
    },
    TextFormat {
        index: u32,
        n: u32,
        attrs: Attrs,
    },
    TextApplyDelta {
        delta: Vec<DeltaOp>,
    },
    AttrSet {
        key: Arc<str>,
        value: Input,
    },
    AttrRemove {
        key: Arc<str>,
    },
    XmlInsert {
        index: u32,
        value: Input,
    },
    XmlPush {
        value: Input,
    },
    XmlDelete {
        index: u32,
        n: u32,
    },
}

pub struct Op {
    pub target: Target,
    pub action: Action,
}

/// Decodes a batch. A failure inside op `i` is attributed to `i`;
/// a batch that does not frame at all is attributed to no op.
pub fn decode(buf: &[u8]) -> Result<Vec<Op>, Failure> {
    let mut dec = Decoder::new(buf);
    let (n, cap) = dec.count()?;
    let mut ops: Vec<Op> = Vec::with_capacity(cap);

    for i in 0..n {
        ops.push(decode_op(&mut dec).map_err(|e| e.at(i))?);
    }

    if dec.remaining() != 0 {
        return Err(fail(
            INVALID_ARGUMENT,
            format!("batch has {} trailing bytes after its ops", dec.remaining()),
        ));
    }

    Ok(ops)
}

/// Decodes a target standing alone in a buffer, which is how
/// `position_at` takes the sequence it anchors into. Trailing bytes
/// are `INVALID_ARGUMENT`, as they are after a batch.
pub fn decode_target_alone(buf: &[u8]) -> Result<Target, Failure> {
    let mut dec = Decoder::new(buf);
    let target = decode_target(&mut dec)?;

    if dec.remaining() != 0 {
        return Err(fail(
            INVALID_ARGUMENT,
            format!("target has {} trailing bytes", dec.remaining()),
        ));
    }

    Ok(target)
}

fn decode_target(dec: &mut Decoder) -> Result<Target, Failure> {
    match dec.u8()? {
        TARGET_ROOT => {
            let root_kind = dec.u8()?;
            if root_kind > ROOT_XML_FRAGMENT {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!("root kind {root_kind} is not map (0), array (1), text (2) or xml fragment (3)"),
                ));
            }

            Ok(Target::Root {
                kind: root_kind,
                name: dec.str()?.to_owned(),
            })
        }
        TARGET_REF => Ok(Target::Ref {
            client: dec.varuint()?,
            clock: dec.u32("ref clock")?,
        }),
        other => Err(fail(
            INVALID_ARGUMENT,
            format!("unknown target kind {other}"),
        )),
    }
}

fn decode_op(dec: &mut Decoder) -> Result<Op, Failure> {
    let kind = dec.u8()?;
    let target = decode_target(dec)?;

    let action = match kind {
        MAP_SET => Action::MapSet {
            key: Arc::from(dec.str()?),
            value: tree::decode_value(dec, 0)?,
        },
        MAP_DELETE => Action::MapDelete {
            key: Arc::from(dec.str()?),
        },
        ARRAY_INSERT => Action::ArrayInsert {
            index: dec.u32("index")?,
            value: tree::decode_value(dec, 0)?,
        },
        ARRAY_PUSH => Action::ArrayPush {
            value: tree::decode_value(dec, 0)?,
        },
        ARRAY_DELETE => Action::ArrayDelete {
            index: dec.u32("index")?,
            n: dec.u32("count")?,
        },
        TEXT_INSERT => {
            let index = dec.u32("index")?;
            let text = dec.str()?.to_owned();
            let attrs = match dec.u8()? {
                0 => None,
                1 => Some(tree::decode_format_attrs(dec, 0)?),
                other => {
                    return Err(fail(
                        INVALID_ARGUMENT,
                        format!("TEXT_INSERT attribute marker {other} is not 0 or 1"),
                    ))
                }
            };

            Action::TextInsert { index, text, attrs }
        }
        TEXT_INSERT_EMBED => {
            let index = dec.u32("index")?;
            let value = tree::decode_value(dec, 0)?;
            if matches!(value, Input::Any(yrs::Any::Undefined)) {
                return Err(fail(
                    INVALID_ARGUMENT,
                    "TEXT_INSERT_EMBED embeds UNDEFINED, which yjs reads as absent",
                ));
            }

            Action::TextInsertEmbed {
                index,
                value,
                attrs: tree::decode_format_attrs(dec, 0)?,
            }
        }
        TEXT_DELETE => Action::TextDelete {
            index: dec.u32("index")?,
            n: dec.u32("count")?,
        },
        TEXT_FORMAT => Action::TextFormat {
            index: dec.u32("index")?,
            n: dec.u32("count")?,
            attrs: tree::decode_format_attrs(dec, 0)?,
        },
        TEXT_APPLY_DELTA => Action::TextApplyDelta {
            delta: tree::decode_delta(dec, 0)?,
        },
        ATTR_SET => {
            let key: Arc<str> = Arc::from(dec.str()?);
            let value = tree::decode_value(dec, 0)?;
            if matches!(value, Input::Any(yrs::Any::Undefined)) {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!("attribute {key:?} is UNDEFINED, which yjs reads as absent"),
                ));
            }

            Action::AttrSet { key, value }
        }
        ATTR_REMOVE => Action::AttrRemove {
            key: Arc::from(dec.str()?),
        },
        XML_INSERT => {
            let index = dec.u32("index")?;
            let value = xml_child(tree::decode_value(dec, 0)?)?;

            Action::XmlInsert { index, value }
        }
        XML_PUSH => Action::XmlPush {
            value: xml_child(tree::decode_value(dec, 0)?)?,
        },
        XML_DELETE => Action::XmlDelete {
            index: dec.u32("index")?,
            n: dec.u32("count")?,
        },
        other => return Err(fail(INVALID_ARGUMENT, format!("unknown op kind {other}"))),
    };

    Ok(Op { target, action })
}

fn xml_child(value: Input) -> Result<Input, Failure> {
    if !value.is_xml_node() {
        return Err(fail(
            INVALID_ARGUMENT,
            "an XML child must be an XML_TEXT, XML_ELEM or XML_FRAG value",
        ));
    }

    Ok(value)
}

/// The kinds of target an action accepts.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Family {
    Map,
    Array,
    Text,
    Node,
    Xml,
}

impl Action {
    fn family(&self) -> Family {
        match self {
            Action::MapSet { .. } | Action::MapDelete { .. } => Family::Map,
            Action::ArrayInsert { .. } | Action::ArrayPush { .. } | Action::ArrayDelete { .. } => {
                Family::Array
            }
            Action::TextInsert { .. }
            | Action::TextInsertEmbed { .. }
            | Action::TextDelete { .. }
            | Action::TextFormat { .. }
            | Action::TextApplyDelta { .. } => Family::Text,
            Action::AttrSet { .. } | Action::AttrRemove { .. } => Family::Node,
            Action::XmlInsert { .. } | Action::XmlPush { .. } | Action::XmlDelete { .. } => {
                Family::Xml
            }
        }
    }

    fn name(&self) -> &'static str {
        match self {
            Action::MapSet { .. } => "MAP_SET",
            Action::MapDelete { .. } => "MAP_DELETE",
            Action::ArrayInsert { .. } => "ARRAY_INSERT",
            Action::ArrayPush { .. } => "ARRAY_PUSH",
            Action::ArrayDelete { .. } => "ARRAY_DELETE",
            Action::TextInsert { .. } => "TEXT_INSERT",
            Action::TextInsertEmbed { .. } => "TEXT_INSERT_EMBED",
            Action::TextDelete { .. } => "TEXT_DELETE",
            Action::TextFormat { .. } => "TEXT_FORMAT",
            Action::TextApplyDelta { .. } => "TEXT_APPLY_DELTA",
            Action::AttrSet { .. } => "ATTR_SET",
            Action::AttrRemove { .. } => "ATTR_REMOVE",
            Action::XmlInsert { .. } => "XML_INSERT",
            Action::XmlPush { .. } => "XML_PUSH",
            Action::XmlDelete { .. } => "XML_DELETE",
        }
    }
}

fn accepts(family: Family, type_ref: &TypeRef) -> bool {
    match family {
        Family::Map => matches!(type_ref, TypeRef::Map),
        Family::Array => matches!(type_ref, TypeRef::Array),
        Family::Text => matches!(type_ref, TypeRef::Text | TypeRef::XmlText),
        Family::Node => matches!(
            type_ref,
            TypeRef::Text | TypeRef::XmlText | TypeRef::XmlElement(_)
        ),
        Family::Xml => matches!(type_ref, TypeRef::XmlElement(_) | TypeRef::XmlFragment),
    }
}

pub fn type_name(type_ref: &TypeRef) -> &'static str {
    match type_ref {
        TypeRef::Array => "YArray",
        TypeRef::Map => "YMap",
        TypeRef::Text => "YText",
        TypeRef::XmlElement(_) => "YXmlElement",
        TypeRef::XmlFragment => "YXmlFragment",
        TypeRef::XmlText => "YXmlText",
        TypeRef::XmlHook => "YXmlHook",
        TypeRef::SubDoc => "a subdocument",
        #[cfg(feature = "weak")]
        TypeRef::WeakLink(_) => "a weak link",
        TypeRef::Undefined => "an unknown type",
    }
}

/// A root, created if absent. Creating one writes nothing to the
/// document; an update produced afterwards mentions the root only once
/// something has been inserted under it, which is how yjs behaves.
fn root(doc: &Doc, kind: u8, name: &str) -> BranchPtr {
    match kind {
        ROOT_MAP => branch_of(&doc.get_or_insert_map(name)),
        ROOT_ARRAY => branch_of(&doc.get_or_insert_array(name)),
        ROOT_TEXT => branch_of(&doc.get_or_insert_text(name)),
        _ => branch_of(&doc.get_or_insert_xml_fragment(name)),
    }
}

/// A branch's address, the key the ledger and the removed set use: a
/// root and a ref can never name the same type, and two refs to one
/// type share it.
fn key_of(branch: BranchPtr) -> usize {
    std::ptr::from_ref::<Branch>(&*branch) as usize
}

/// Advances the ledger by one sequence op, refusing any index or
/// length the target's current sequence cannot honour, and returns the
/// shared types the op takes out of the document.
fn check(action: &Action, seq: &mut Sequence) -> Result<Vec<BranchPtr>, Failure> {
    let kept = |r: Result<(), Failure>| r.map(|()| Vec::new());

    match action {
        Action::MapSet { .. }
        | Action::MapDelete { .. }
        | Action::AttrSet { .. }
        | Action::AttrRemove { .. } => Ok(Vec::new()),
        Action::ArrayInsert { index, .. } | Action::XmlInsert { index, .. } => {
            kept(seq.insert_one("insert", u64::from(*index)))
        }
        Action::ArrayPush { .. } | Action::XmlPush { .. } => {
            seq.push_one();

            Ok(Vec::new())
        }
        Action::ArrayDelete { index, n }
        | Action::XmlDelete { index, n }
        | Action::TextDelete { index, n } => {
            seq.remove("delete", u64::from(*index), u64::from(*n))
        }
        Action::TextInsert { index, text, .. } => {
            kept(seq.insert_str("insert", u64::from(*index), text))
        }
        Action::TextInsertEmbed { index, .. } => {
            kept(seq.insert_one("insert", u64::from(*index)))
        }
        Action::TextFormat { index, n, .. } => {
            kept(seq.format("format", u64::from(*index), u64::from(*n)))
        }
        Action::TextApplyDelta { delta } => seq.apply_delta(delta),
    }
}

/// The shared type a keyed op replaces or removes: the value the key
/// or attribute holds before the batch, when it is a shared type.
fn replaced<T: ReadTxn>(txn: &T, branch: BranchPtr, action: &Action) -> Option<BranchPtr> {
    let held = match action {
        Action::MapSet { key, .. } | Action::MapDelete { key } => {
            MapRef::from(branch).get(txn, key)
        }
        // Attributes live in the branch map for every node kind; the
        // XML text wrapper reads them for all three.
        Action::AttrSet { key, .. } | Action::AttrRemove { key } => {
            XmlTextRef::from(branch).get_attribute(txn, key)
        }
        _ => None,
    };

    out_branch(&held?)
}

/// The shared types directly under a branch: a map's and an array's
/// shared values, a text's embedded types and attribute values, an XML
/// node's children and attribute values.
fn nested_in<T: ReadTxn>(txn: &T, branch: BranchPtr) -> Vec<BranchPtr> {
    let mut found: Vec<BranchPtr> = Vec::new();

    let attributes = |found: &mut Vec<BranchPtr>| {
        found.extend(
            XmlTextRef::from(branch)
                .attributes(txn)
                .filter_map(|(_, v)| out_branch(&v)),
        );
    };

    let children = |found: &mut Vec<BranchPtr>| {
        found.extend(
            XmlFragmentRef::from(branch)
                .children(txn)
                .filter_map(|c| out_branch(&refs::xml_out(c))),
        );
    };

    match branch.type_ref() {
        TypeRef::Map => found.extend(
            MapRef::from(branch)
                .iter(txn)
                .filter_map(|(_, v)| out_branch(&v)),
        ),
        TypeRef::Array => found.extend(ArrayRef::from(branch).iter(txn).filter_map(|v| out_branch(&v))),
        TypeRef::Text | TypeRef::XmlText => {
            found.extend(
                TextRef::from(branch)
                    .diff(txn, YChange::identity)
                    .iter()
                    .filter_map(|d| out_branch(&d.insert)),
            );
            attributes(&mut found);
        }
        TypeRef::XmlElement(_) => {
            children(&mut found);
            attributes(&mut found);
        }
        TypeRef::XmlFragment => children(&mut found),
        _ => {}
    }

    found
}

/// Records that op `by` takes `branch` and everything nested under it
/// out of the document. Iterative, so a deep subtree costs heap, not
/// stack.
fn mark_removed<T: ReadTxn>(
    txn: &T,
    branch: BranchPtr,
    by: usize,
    removed: &mut HashMap<usize, usize>,
) {
    let mut pending = vec![branch];

    while let Some(b) = pending.pop() {
        if removed.contains_key(&key_of(b)) {
            continue;
        }

        removed.insert(key_of(b), by);
        pending.extend(nested_in(txn, b));
    }
}

/// Applies a batch as one transaction, or refuses it whole.
pub fn apply(doc: &Doc, ops: Vec<Op>, origin: &[u8]) -> Result<(), Failure> {
    // Phase 1: roots, before any transaction is open.
    let mut resolved: Vec<(Option<BranchPtr>, Action)> = Vec::with_capacity(ops.len());
    let mut pending: Vec<(usize, u64, u32)> = Vec::new();

    for (i, op) in ops.into_iter().enumerate() {
        match op.target {
            Target::Root { kind, name } => resolved.push((Some(root(doc, kind, &name)), op.action)),
            Target::Ref { client, clock } => {
                pending.push((i, client, clock));
                resolved.push((None, op.action));
            }
        }
    }

    // Phase 2: refs, kinds and the ledger, under a read transaction.
    {
        let txn = doc.transact();

        for (i, client, clock) in pending {
            resolved[i].0 = Some(refs::lookup(&txn, client, clock).map_err(|e| e.at(i))?);
        }

        let mut ledger: HashMap<usize, Sequence> = HashMap::new();

        // Shared types an earlier op takes out of the document, with
        // the index of the op that does. A ref resolves against the
        // document as it is before the batch, so this is the only way
        // a target the batch itself removes is found.
        let mut removed: HashMap<usize, usize> = HashMap::new();

        for (i, (branch, action)) in resolved.iter().enumerate() {
            let branch = branch.expect("every target is resolved by now");

            if let Some(by) = removed.get(&key_of(branch)) {
                return Err(fail(
                    STALE_REF,
                    format!(
                        "{} addresses a shared type that op {by} of the same batch removes",
                        action.name()
                    ),
                )
                .at(i));
            }

            if !accepts(action.family(), branch.type_ref()) {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!(
                        "{} cannot be applied to {}",
                        action.name(),
                        type_name(branch.type_ref())
                    ),
                )
                .at(i));
            }

            let taken: Vec<BranchPtr> = if matches!(action.family(), Family::Map | Family::Node) {
                replaced(&txn, branch, action).into_iter().collect()
            } else {
                let seq = ledger
                    .entry(key_of(branch))
                    .or_insert_with(|| Sequence::of(&txn, branch));

                check(action, seq).map_err(|e| e.at(i))?
            };

            for b in taken {
                mark_removed(&txn, b, i, &mut removed);
            }
        }
    }

    // Phase 3: one transaction. Nothing below can be refused: every
    // target is live and of the right kind, every index fits the
    // sequence its predecessors leave, and a panic here is a yrs bug
    // that traps the instance, which is then discarded.
    let mut txn = if origin.is_empty() {
        doc.transact_mut()
    } else {
        doc.transact_mut_with(origin)
    };

    for (branch, action) in resolved {
        perform(
            &mut txn,
            branch.expect("every target is resolved by now"),
            action,
        );
    }

    Ok(())
}

fn perform(txn: &mut TransactionMut, branch: BranchPtr, action: Action) {
    match action {
        Action::MapSet { key, value } => {
            MapRef::from(branch).insert(txn, key, value);
        }
        Action::MapDelete { key } => {
            MapRef::from(branch).remove(txn, &key);
        }
        Action::ArrayInsert { index, value } => {
            ArrayRef::from(branch).insert(txn, index, value);
        }
        Action::ArrayPush { value } => {
            ArrayRef::from(branch).push_back(txn, value);
        }
        Action::ArrayDelete { index, n } => {
            if n > 0 {
                ArrayRef::from(branch).remove_range(txn, index, n);
            }
        }
        Action::TextInsert { index, text, attrs } => {
            let t = TextRef::from(branch);
            match attrs {
                None => t.insert(txn, index, &text),
                Some(attrs) => t.insert_with_attributes(txn, index, &text, attrs),
            }
        }
        Action::TextInsertEmbed {
            index,
            value,
            attrs,
        } => {
            TextRef::from(branch).insert_embed_with_attributes(txn, index, value, attrs);
        }
        Action::TextDelete { index, n } => {
            if n > 0 {
                TextRef::from(branch).remove_range(txn, index, n);
            }
        }
        Action::TextFormat { index, n, attrs } => {
            // yjs's format returns without a change for a zero length.
            if n > 0 {
                TextRef::from(branch).format(txn, index, n, attrs);
            }
        }
        Action::TextApplyDelta { delta } => {
            TextRef::from(branch).apply_delta(txn, delta.into_iter().map(DeltaOp::into_delta));
        }
        Action::AttrSet { key, value } => {
            // Attributes live in the branch map for every node kind;
            // the XML wrappers are how yrs exposes them.
            if let TypeRef::XmlElement(_) = branch.type_ref() {
                XmlElementRef::from(branch).insert_attribute(txn, key, value);
            } else {
                XmlTextRef::from(branch).insert_attribute(txn, key, value);
            }
        }
        Action::AttrRemove { key } => {
            if let TypeRef::XmlElement(_) = branch.type_ref() {
                XmlElementRef::from(branch).remove_attribute(txn, &key);
            } else {
                XmlTextRef::from(branch).remove_attribute(txn, &key);
            }
        }
        Action::XmlInsert { index, value } => {
            XmlFragmentRef::from(branch).insert(txn, index, value);
        }
        Action::XmlPush { value } => {
            XmlFragmentRef::from(branch).push_back(txn, value);
        }
        Action::XmlDelete { index, n } => {
            if n > 0 {
                XmlFragmentRef::from(branch).remove_range(txn, index, n);
            }
        }
    }
}
