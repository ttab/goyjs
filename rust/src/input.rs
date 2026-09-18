//! A value to be written into the document, as the tree encoding's
//! input subset describes it, and the way it becomes yrs content.
//!
//! `Input` is the crate's own tree rather than yrs's `In` because a
//! rich node carries what yrs's prelims cannot express: node attributes
//! whose values are any tree value (yrs's `XmlDeltaPrelim` and
//! `XmlElementPrelim` hold strings only) and a delta whose embeds are
//! again rich nodes. Implementing yrs's `Prelim` for it makes one type
//! usable in every position a value can be written to - a map entry, an
//! array element, an embed in a text, a child of an XML node, an
//! attribute - and lets yrs integrate the node before this crate fills
//! it: `into_content` creates the empty branch, `integrate` sets the
//! attributes, applies the delta and pushes the children, recursively,
//! inside the transaction that created the node.

use std::sync::Arc;

use yrs::block::{EmbedPrelim, ItemContent, Prelim};
use yrs::branch::{Branch, BranchPtr};
use yrs::types::xml::XmlPrelim;
use yrs::types::{Attrs, Delta, TypeRef};
use yrs::{
    Any, Array, ArrayRef, Map, MapRef, Out, Text, TransactionMut, Xml, XmlElementRef, XmlFragment,
    XmlFragmentRef, XmlTextRef,
};

use crate::error::{fail, Failure, OUT_OF_RANGE};

/// Node attributes: yjs `setAttribute` values, which may be any tree
/// value including a shared type.
pub type NodeAttrs = Vec<(Arc<str>, Input)>;

/// One decoded input value.
pub enum Input {
    /// A scalar or a JSON value, stored as one item.
    Any(Any),
    /// A YArray with its elements.
    Array(Vec<Input>),
    /// A YMap with its entries.
    Map(Vec<(Arc<str>, Input)>),
    /// A YText: node attributes, then a delta applied to the empty
    /// text.
    Text {
        attrs: NodeAttrs,
        delta: Vec<DeltaOp>,
    },
    /// A YXmlText, shaped as `Text`.
    XmlText {
        attrs: NodeAttrs,
        delta: Vec<DeltaOp>,
    },
    /// A YXmlElement: tag, node attributes, children in order.
    XmlElement {
        tag: Arc<str>,
        attrs: NodeAttrs,
        children: Vec<Input>,
    },
    /// A YXmlFragment with its children in order.
    XmlFragment { children: Vec<Input> },
}

impl Input {
    /// Whether the value may be a child of a YXmlElement or
    /// YXmlFragment: yjs allows exactly the three XML kinds there.
    pub fn is_xml_node(&self) -> bool {
        matches!(
            self,
            Input::XmlText { .. } | Input::XmlElement { .. } | Input::XmlFragment { .. }
        )
    }

    fn type_ref(&self) -> Option<TypeRef> {
        match self {
            Input::Any(_) => None,
            Input::Array(_) => Some(TypeRef::Array),
            Input::Map(_) => Some(TypeRef::Map),
            Input::Text { .. } => Some(TypeRef::Text),
            Input::XmlText { .. } => Some(TypeRef::XmlText),
            Input::XmlElement { tag, .. } => Some(TypeRef::XmlElement(tag.clone())),
            Input::XmlFragment { .. } => Some(TypeRef::XmlFragment),
        }
    }
}

impl Prelim for Input {
    type Return = Out;

    fn into_content(self, _txn: &mut TransactionMut) -> (ItemContent, Option<Self>) {
        match self.type_ref() {
            None => match self {
                Input::Any(any) => (ItemContent::Any(vec![any]), None),
                _ => unreachable!("only Input::Any has no type ref"),
            },
            Some(type_ref) => (ItemContent::Type(Branch::new(type_ref)), Some(self)),
        }
    }

    fn integrate(self, txn: &mut TransactionMut, inner_ref: BranchPtr) {
        match self {
            Input::Any(_) => {}
            Input::Array(items) => {
                let array = ArrayRef::from(inner_ref);
                for item in items {
                    array.push_back(txn, item);
                }
            }
            Input::Map(entries) => {
                let map = MapRef::from(inner_ref);
                for (key, value) in entries {
                    map.insert(txn, key, value);
                }
            }
            Input::Text { attrs, delta } | Input::XmlText { attrs, delta } => {
                // A YText's attributes live in the same branch map a
                // YXmlText's do; the XML wrapper is how yrs exposes
                // them for either.
                let text = XmlTextRef::from(inner_ref);
                set_attributes(&text, txn, attrs);
                text.apply_delta(txn, delta.into_iter().map(DeltaOp::into_delta));
            }
            Input::XmlElement {
                attrs, children, ..
            } => {
                let elem = XmlElementRef::from(inner_ref);
                set_attributes(&elem, txn, attrs);
                for child in children {
                    elem.push_back(txn, child);
                }
            }
            Input::XmlFragment { children } => {
                let frag = XmlFragmentRef::from(inner_ref);
                for child in children {
                    frag.push_back(txn, child);
                }
            }
        }
    }
}

fn set_attributes<X: Xml>(node: &X, txn: &mut TransactionMut, attrs: NodeAttrs) {
    for (key, value) in attrs {
        node.insert_attribute(txn, key, value);
    }
}

/// Children of YXmlElement and YXmlFragment go through yrs's
/// `XmlFragment::insert`, which asks for this marker. The decoder has
/// already checked that such a child is one of the XML kinds.
impl XmlPrelim for Input {}

/// An `Input` inserted into a text. A JSON value becomes an embed
/// (yjs `ContentEmbed`, what `insertEmbed(index, {...})` stores) rather
/// than the plain item a map or array entry would be; a shared type is
/// integrated as itself.
impl From<Input> for EmbedPrelim<Input> {
    fn from(value: Input) -> Self {
        match value {
            Input::Any(any) => EmbedPrelim::Primitive(any),
            other => EmbedPrelim::Shared(other),
        }
    }
}

/// One op of a write delta, in yjs `applyDelta` form. Every count is in
/// UTF-16 code units.
pub enum DeltaOp {
    /// Insert a text run with exactly these format attributes.
    Insert(String, Attrs),
    /// Insert an embedded value with these format attributes.
    Embed(Input, Attrs),
    /// Skip `n` units, formatting them with the attributes if any.
    Retain(u32, Attrs),
    /// Delete `n` units at the cursor.
    Delete(u32),
}

impl DeltaOp {
    /// The yrs form. A text run travels as `Any::String`, which yrs's
    /// delta application turns into string content; an embed keeps its
    /// `Input` and is integrated as `Prelim` describes.
    pub fn into_delta(self) -> Delta<Input> {
        match self {
            DeltaOp::Insert(text, attrs) => Delta::Inserted(
                Input::Any(Any::String(Arc::from(text))),
                Some(Box::new(attrs)),
            ),
            DeltaOp::Embed(value, attrs) => Delta::Inserted(value, Some(Box::new(attrs))),
            DeltaOp::Retain(n, attrs) => Delta::Retain(n, Some(Box::new(attrs))),
            DeltaOp::Delete(n) => Delta::Deleted(n),
        }
    }
}

/// The length of `s` in UTF-16 code units, which is what every index
/// and length crossing the ABI counts.
pub fn utf16_len(s: &str) -> u64 {
    s.chars().map(|c| c.len_utf16() as u64).sum()
}

/// Walks a delta against a text of length `len`, as applying it would,
/// and returns the length afterwards. A retain or delete that runs past
/// the end is `OUT_OF_RANGE`: yrs would panic in `remove` and stop
/// short in `insert_format`, and an index past the end is a stale view
/// the caller has to re-read.
pub fn check_delta(ops: &[DeltaOp], mut len: u64) -> Result<u64, Failure> {
    let mut cursor: u64 = 0;

    for (i, op) in ops.iter().enumerate() {
        match op {
            DeltaOp::Insert(text, _) => {
                let n = utf16_len(text);
                cursor += n;
                len += n;
            }
            DeltaOp::Embed(_, _) => {
                cursor += 1;
                len += 1;
            }
            DeltaOp::Retain(n, _) => {
                let n = u64::from(*n);
                if cursor + n > len {
                    return Err(fail(
                        OUT_OF_RANGE,
                        format!(
                            "delta op {i} retains {n} units at {cursor} in a text of length {len}"
                        ),
                    ));
                }

                cursor += n;
            }
            DeltaOp::Delete(n) => {
                let n = u64::from(*n);
                if cursor + n > len {
                    return Err(fail(
                        OUT_OF_RANGE,
                        format!(
                            "delta op {i} deletes {n} units at {cursor} in a text of length {len}"
                        ),
                    ));
                }

                len -= n;
            }
        }
    }

    Ok(len)
}
