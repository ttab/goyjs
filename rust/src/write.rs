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
//! every index and length checked against a ledger of lengths that
//! starts from the document and advances op by op as if the ops had
//! applied. Only then does one `transact_mut` open, apply the ops in
//! order and commit. A refused batch has changed nothing, and the
//! failure names the op that was refused.
//!
//! Every index and length is in UTF-16 code units, which is what the
//! document is configured to count and what yjs counts.

use std::collections::HashMap;
use std::sync::Arc;

use yrs::branch::{Branch, BranchPtr};
use yrs::types::{Attrs, TypeRef};
use yrs::{
    Array, ArrayRef, Doc, Map, MapRef, ReadTxn, Text, TextRef, Transact, TransactionMut, Xml,
    XmlElementRef, XmlFragment, XmlFragmentRef, XmlTextRef,
};

use crate::error::{fail, Failure, INVALID_ARGUMENT, OUT_OF_RANGE};
use crate::input::{check_delta, utf16_len, DeltaOp, Input};
use crate::refs;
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

fn decode_op(dec: &mut Decoder) -> Result<Op, Failure> {
    let kind = dec.u8()?;

    let target = match dec.u8()? {
        TARGET_ROOT => {
            let root_kind = dec.u8()?;
            if root_kind > ROOT_XML_FRAGMENT {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!("root kind {root_kind} is not map (0), array (1), text (2) or xml fragment (3)"),
                ));
            }

            Target::Root {
                kind: root_kind,
                name: dec.str()?.to_owned(),
            }
        }
        TARGET_REF => Target::Ref {
            client: dec.varuint()?,
            clock: dec.u32("ref clock")?,
        },
        other => {
            return Err(fail(
                INVALID_ARGUMENT,
                format!("unknown target kind {other}"),
            ))
        }
    };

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

fn type_name(type_ref: &TypeRef) -> &'static str {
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

/// The branch behind a typed ref. Spelled out because the text and XML
/// refs have more than one `AsRef` impl.
fn branch_of<R: AsRef<Branch>>(r: &R) -> BranchPtr {
    let branch: &Branch = r.as_ref();

    BranchPtr::from(branch)
}

/// The current length of a sequence target, in the units its ops use.
fn length<T: ReadTxn>(txn: &T, branch: BranchPtr) -> u64 {
    let len = match branch.type_ref() {
        TypeRef::Text | TypeRef::XmlText => TextRef::from(branch).len(txn),
        TypeRef::Array => ArrayRef::from(branch).len(txn),
        _ => XmlFragmentRef::from(branch).len(txn),
    };

    u64::from(len)
}

fn out_of_range(what: &str, index: u64, n: Option<u64>, len: u64) -> Failure {
    match n {
        Some(n) => fail(
            OUT_OF_RANGE,
            format!("{what} of {n} at index {index} runs past the end of a target of length {len}"),
        ),
        None => fail(
            OUT_OF_RANGE,
            format!("{what} at index {index} is past the end of a target of length {len}"),
        ),
    }
}

/// Advances the ledger by one op, refusing any index or length the
/// target's current length cannot honour.
fn check(action: &Action, len: &mut u64) -> Result<(), Failure> {
    let insert_at = |index: u32, added: u64, len: &mut u64| {
        let index = u64::from(index);
        if index > *len {
            return Err(out_of_range("insert", index, None, *len));
        }

        *len += added;

        Ok(())
    };

    let remove_at = |what: &str, index: u32, n: u32, len: &mut u64| {
        let (index, n) = (u64::from(index), u64::from(n));
        if index + n > *len {
            return Err(out_of_range(what, index, Some(n), *len));
        }

        Ok(())
    };

    match action {
        Action::MapSet { .. }
        | Action::MapDelete { .. }
        | Action::AttrSet { .. }
        | Action::AttrRemove { .. } => Ok(()),
        Action::ArrayInsert { index, .. } | Action::XmlInsert { index, .. } => {
            insert_at(*index, 1, len)
        }
        Action::ArrayPush { .. } | Action::XmlPush { .. } => {
            *len += 1;

            Ok(())
        }
        Action::ArrayDelete { index, n }
        | Action::XmlDelete { index, n }
        | Action::TextDelete { index, n } => {
            remove_at("delete", *index, *n, len)?;
            *len -= u64::from(*n);

            Ok(())
        }
        Action::TextInsert { index, text, .. } => insert_at(*index, utf16_len(text), len),
        Action::TextInsertEmbed { index, .. } => insert_at(*index, 1, len),
        Action::TextFormat { index, n, .. } => remove_at("format", *index, *n, len),
        Action::TextApplyDelta { delta } => {
            *len = check_delta(delta, *len)?;

            Ok(())
        }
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

        let mut ledger: HashMap<usize, u64> = HashMap::new();

        for (i, (branch, action)) in resolved.iter().enumerate() {
            let branch = branch.expect("every target is resolved by now");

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

            if matches!(action.family(), Family::Map | Family::Node) {
                continue;
            }

            // Keyed by the branch's address: a root and a ref can never
            // name the same type, and two refs to one type share it.
            let key = std::ptr::from_ref::<Branch>(&*branch) as usize;
            let len = ledger.entry(key).or_insert_with(|| length(&txn, branch));

            check(action, len).map_err(|e| e.at(i))?;
        }
    }

    // Phase 3: one transaction. Nothing below can be refused; a panic
    // here is a trap and the instance is discarded.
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
