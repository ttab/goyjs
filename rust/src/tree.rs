//! The tree encoding: the one format in which document content crosses
//! the ABI, in both directions. `export` and `export_ref` produce it
//! from a yrs subtree; `write_batch` consumes it as the values to write.
//! docs/abi.md §"Tree encoding" is the specification; this file is the
//! implementation and must agree with it byte for byte.
//!
//! A value is a tag byte followed by a payload whose shape the tag
//! fixes. Variable-length payloads carry a lib0 varuint - a byte length
//! for strings and bytes, an element count for containers, attribute
//! maps and deltas. Nothing else is framed: because the module and the
//! Go binding ship in one commit, a decoder never meets a tag it does
//! not know, and the format spends no bytes on skipping unknown nodes.
//!
//! Every shared type carries a ref - the ID of the item holding it, or
//! a marker for a root - and the rich types carry their structure: node
//! attributes, a delta of runs and embeds for the text kinds, tag and
//! children for the XML kinds. The rendered string comes first in a
//! rich payload so the binding answers `RichString` from the same bytes.

use std::collections::HashMap;
use std::sync::Arc;

use yrs::branch::Branch;
use yrs::types::text::{Diff, YChange};
use yrs::types::Attrs;
use yrs::{Any, Array, BranchID, GetString, Map, Out, ReadTxn, Text, Xml, XmlFragment, XmlTextRef};

use crate::error::{fail, Failure, INVALID_ARGUMENT};
use crate::input::{DeltaOp, Input, NodeAttrs};
use crate::ledger::Sequence;
use crate::refs::xml_out;

// Tags. The numbering follows goyjs.Kind so the Go decoder can convert
// by cast, but that is a convenience, not a contract: the Go side
// switches on the tag explicitly.

/// No value: an absent key, an out-of-range index, or a reference to a
/// shared type the document does not know. No payload.
pub const UNDEFINED: u8 = 0;
/// JSON null. No payload.
pub const NULL: u8 = 1;
/// One byte, 0 or 1.
pub const BOOL: u8 = 2;
/// An i64, little-endian, 8 bytes. yrs `Any::BigInt`.
pub const INT: u8 = 3;
/// An f64, little-endian IEEE 754, 8 bytes. yrs `Any::Number`, which is
/// also what a JavaScript integer decodes to.
pub const FLOAT: u8 = 4;
/// varuint byte length, then that many bytes of UTF-8.
pub const STRING: u8 = 5;
/// varuint byte length, then that many bytes.
pub const BYTES: u8 = 6;
/// A JSON array stored as one value: varuint count, then count values,
/// none of which is a shared type.
pub const JSON_ARRAY: u8 = 7;
/// A JSON object stored as one value: varuint count, then count pairs
/// of (varuint key length, key bytes, value).
pub const JSON_MAP: u8 = 8;
/// A YArray: ref, varuint count, then count values.
pub const ARRAY: u8 = 9;
/// A YMap: ref, varuint count, then count pairs of (varuint key length,
/// key bytes, value). Order is unspecified.
pub const MAP: u8 = 10;
/// A YText: ref, rendered plain string, varuint length in UTF-16 code
/// units, node attributes, delta.
pub const TEXT: u8 = 11;
/// A YXmlElement: ref, rendered XML string, tag string, node
/// attributes, varuint count, then count children.
pub const XML_ELEM: u8 = 12;
/// A YXmlText: ref, rendered string, varuint length in UTF-16 code
/// units, node attributes, delta.
pub const XML_TEXT: u8 = 13;
/// A YXmlFragment: ref, varuint count, then count children.
pub const XML_FRAG: u8 = 14;
/// A subdocument. Opaque; no payload.
pub const DOC: u8 = 15;
/// A weak link. Opaque; no payload.
pub const WEAK: u8 = 16;

/// Ref marker: no identity - a root type, or a value being written.
pub const REF_ROOT: u8 = 0;
/// Ref marker: followed by varuint client and varuint clock, the ID of
/// the item holding the nested type.
pub const REF_NESTED: u8 = 1;

/// Delta op: a text run - string, then format attributes.
pub const OP_TEXT: u8 = 0;
/// Delta op: an embedded value - value, then format attributes.
pub const OP_EMBED: u8 = 1;
/// Delta op, input only: retain varuint n units, formatting them with
/// the attributes that follow.
pub const OP_RETAIN: u8 = 2;
/// Delta op, input only: delete varuint n units.
pub const OP_DELETE: u8 = 3;

/// Deepest nesting the encoding carries, in both directions. The
/// decoder refuses a deeper input so a corrupt buffer becomes an error
/// rather than a stack overflow, which would trap the whole instance;
/// the encoder refuses a deeper subtree for the same reason, since a
/// peer can nest shared types as deep as it likes and the export
/// recurses once per level. No legitimate document approaches the
/// limit; the Go decoder holds the same one.
pub const MAX_DEPTH: usize = 256;

/// Builds an encoded tree.
pub struct Encoder {
    buf: Vec<u8>,
}

impl Encoder {
    pub fn new() -> Self {
        Encoder { buf: Vec::new() }
    }

    pub fn into_vec(self) -> Vec<u8> {
        self.buf
    }

    pub fn tag(&mut self, t: u8) {
        self.buf.push(t);
    }

    pub fn varuint(&mut self, mut v: u64) {
        while v >= 0x80 {
            self.buf.push((v as u8 & 0x7f) | 0x80);
            v >>= 7;
        }
        self.buf.push(v as u8);
    }

    /// A length-prefixed byte string; used for STRING, BYTES, the
    /// rendered rich types and map keys alike.
    pub fn bytes(&mut self, b: &[u8]) {
        self.varuint(b.len() as u64);
        self.buf.extend_from_slice(b);
    }

    pub fn str(&mut self, s: &str) {
        self.bytes(s.as_bytes());
    }

    /// The identity of a shared type: the ID of the item holding it,
    /// or the root marker for a named root.
    pub fn branch_ref(&mut self, branch: &Branch) {
        match branch.id() {
            BranchID::Nested(id) => {
                self.tag(REF_NESTED);
                self.varuint(id.client.get());
                self.varuint(u64::from(id.clock));
            }
            BranchID::Root(_) => self.tag(REF_ROOT),
        }
    }

    /// Encodes a yrs value and, for shared types, everything under it:
    /// a container's children, a text's attributes and delta, an XML
    /// node's attributes and children. Rich types are also rendered to
    /// strings here, on the side that still has the document, so the
    /// Go binding never needs a second call to read one. A subtree
    /// nesting deeper than `MAX_DEPTH` is `INVALID_ARGUMENT`; the
    /// buffer is then incomplete and must not be handed out.
    pub fn out<T: ReadTxn>(&mut self, out: &Out, txn: &T) -> Result<(), Failure> {
        self.out_at(out, txn, 0)
    }

    /// `out` at a nesting depth, counted as `decode_value` counts it:
    /// the top value is 0, every value inside another - a container's
    /// element, an attribute's value, an embed, a child - one more.
    fn out_at<T: ReadTxn>(&mut self, out: &Out, txn: &T, depth: usize) -> Result<(), Failure> {
        if depth > MAX_DEPTH {
            return Err(too_deep());
        }

        match out {
            Out::Any(a) => self.any(a, depth)?,
            Out::YText(t) => {
                self.tag(TEXT);
                self.rich_text(t.as_ref(), &t.get_string(txn), txn, depth)?;
            }
            Out::YXmlText(x) => {
                self.tag(XML_TEXT);
                self.rich_text(x.as_ref(), &x.get_string(txn), txn, depth)?;
            }
            Out::YArray(a) => {
                // Collected first so the count written is the count of
                // values that follow, whatever len() says.
                let items: Vec<Out> = a.iter(txn).collect();
                self.tag(ARRAY);
                self.branch_ref(a.as_ref());
                self.varuint(items.len() as u64);
                for item in &items {
                    self.out_at(item, txn, depth + 1)?;
                }
            }
            Out::YMap(m) => {
                let entries: Vec<(&str, Out)> = m.iter(txn).collect();
                self.tag(MAP);
                self.branch_ref(m.as_ref());
                self.varuint(entries.len() as u64);
                for (k, v) in &entries {
                    self.str(k);
                    self.out_at(v, txn, depth + 1)?;
                }
            }
            Out::YXmlElement(x) => {
                let children: Vec<Out> = x.children(txn).map(xml_out).collect();
                self.tag(XML_ELEM);
                self.branch_ref(x.as_ref());
                self.str(&x.get_string(txn));
                self.str(x.tag());
                self.node_attrs(x.as_ref(), txn, depth)?;
                self.children(&children, txn, depth)?;
            }
            Out::YXmlFragment(f) => {
                let children: Vec<Out> = f.children(txn).map(xml_out).collect();
                self.tag(XML_FRAG);
                self.branch_ref(f.as_ref());
                self.children(&children, txn, depth)?;
            }
            Out::YDoc(_) => self.tag(DOC),
            #[cfg(feature = "weak")]
            Out::YWeakLink(_) => self.tag(WEAK),
            Out::UndefinedRef(_) => self.tag(UNDEFINED),
        }

        Ok(())
    }

    /// The payload shared by TEXT and XML_TEXT after the tag: ref,
    /// rendered string, UTF-16 length, node attributes, delta. The
    /// rendering differs between the two kinds, so the caller passes it.
    fn rich_text<T: ReadTxn>(
        &mut self,
        branch: &Branch,
        rendered: &str,
        txn: &T,
        depth: usize,
    ) -> Result<(), Failure> {
        // A YText's attributes and delta are read through the XML
        // wrapper, which exposes the branch map either kind keeps them
        // in; the text operations are the same for both.
        let text = XmlTextRef::from(yrs::branch::BranchPtr::from(branch));
        let diffs: Vec<Diff<YChange>> = text.diff(txn, YChange::identity);

        self.branch_ref(branch);
        self.str(rendered);
        self.varuint(u64::from(text.len(txn)));
        self.node_attrs(branch, txn, depth)?;
        self.delta(&diffs, txn, depth)
    }

    fn node_attrs<T: ReadTxn>(
        &mut self,
        branch: &Branch,
        txn: &T,
        depth: usize,
    ) -> Result<(), Failure> {
        let node = XmlTextRef::from(yrs::branch::BranchPtr::from(branch));
        let attrs: Vec<(&str, Out)> = node.attributes(txn).collect();

        self.varuint(attrs.len() as u64);
        for (k, v) in &attrs {
            self.str(k);
            self.out_at(v, txn, depth + 1)?;
        }

        Ok(())
    }

    /// A read delta: only text runs and embeds, packed as yrs's diff
    /// assembler packs them, which is how yjs's `toDelta` packs them.
    fn delta<T: ReadTxn>(
        &mut self,
        diffs: &[Diff<YChange>],
        txn: &T,
        depth: usize,
    ) -> Result<(), Failure> {
        self.varuint(diffs.len() as u64);
        for d in diffs {
            match &d.insert {
                Out::Any(Any::String(s)) => {
                    self.tag(OP_TEXT);
                    self.str(s);
                }
                other => {
                    self.tag(OP_EMBED);
                    self.out_at(other, txn, depth + 1)?;
                }
            }
            self.format_attrs(d.attributes.as_deref(), depth)?;
        }

        Ok(())
    }

    fn format_attrs(&mut self, attrs: Option<&Attrs>, depth: usize) -> Result<(), Failure> {
        match attrs {
            None => self.varuint(0),
            Some(attrs) => {
                self.varuint(attrs.len() as u64);
                for (k, v) in attrs {
                    self.str(k);
                    self.any(v, depth + 1)?;
                }
            }
        }

        Ok(())
    }

    fn children<T: ReadTxn>(
        &mut self,
        children: &[Out],
        txn: &T,
        depth: usize,
    ) -> Result<(), Failure> {
        self.varuint(children.len() as u64);
        for child in children {
            self.out_at(child, txn, depth + 1)?;
        }

        Ok(())
    }

    fn any(&mut self, a: &Any, depth: usize) -> Result<(), Failure> {
        if depth > MAX_DEPTH {
            return Err(too_deep());
        }

        match a {
            Any::Null => self.tag(NULL),
            Any::Undefined => self.tag(UNDEFINED),
            Any::Bool(b) => {
                self.tag(BOOL);
                self.buf.push(u8::from(*b));
            }
            Any::Number(f) => {
                self.tag(FLOAT);
                self.buf.extend_from_slice(&f.to_le_bytes());
            }
            Any::BigInt(i) => {
                self.tag(INT);
                self.buf.extend_from_slice(&i.to_le_bytes());
            }
            Any::String(s) => {
                self.tag(STRING);
                self.str(s);
            }
            Any::Buffer(b) => {
                self.tag(BYTES);
                self.bytes(b);
            }
            Any::Array(items) => {
                self.tag(JSON_ARRAY);
                self.varuint(items.len() as u64);
                for item in items.iter() {
                    self.any(item, depth + 1)?;
                }
            }
            Any::Map(entries) => {
                self.tag(JSON_MAP);
                self.varuint(entries.len() as u64);
                for (k, v) in entries.iter() {
                    self.str(k);
                    self.any(v, depth + 1)?;
                }
            }
        }

        Ok(())
    }
}

/// Reads an encoded tree. Every read is bounds-checked and a short
/// buffer is `INVALID_ARGUMENT`, never a panic.
pub struct Decoder<'a> {
    buf: &'a [u8],
    pos: usize,
}

impl<'a> Decoder<'a> {
    pub fn new(buf: &'a [u8]) -> Self {
        Decoder { buf, pos: 0 }
    }

    pub fn remaining(&self) -> usize {
        self.buf.len() - self.pos
    }

    pub fn u8(&mut self) -> Result<u8, Failure> {
        let b = *self
            .buf
            .get(self.pos)
            .ok_or_else(|| truncated("tag or byte"))?;
        self.pos += 1;

        Ok(b)
    }

    pub fn varuint(&mut self) -> Result<u64, Failure> {
        let mut v: u64 = 0;
        let mut shift = 0;

        loop {
            let b = self.u8().map_err(|_| truncated("varuint"))?;

            if shift == 63 && b > 1 {
                return Err(fail(INVALID_ARGUMENT, "varuint overflows 64 bits"));
            }

            v |= u64::from(b & 0x7f) << shift;

            if b & 0x80 == 0 {
                return Ok(v);
            }

            shift += 7;

            if shift > 63 {
                return Err(fail(INVALID_ARGUMENT, "varuint overflows 64 bits"));
            }
        }
    }

    /// A varuint that has to fit an index, a length or a clock.
    pub fn u32(&mut self, what: &str) -> Result<u32, Failure> {
        let v = self.varuint()?;

        u32::try_from(v).map_err(|_| fail(INVALID_ARGUMENT, format!("{what} {v} exceeds u32")))
    }

    pub fn take(&mut self, n: usize) -> Result<&'a [u8], Failure> {
        if n > self.remaining() {
            return Err(truncated("length-prefixed payload"));
        }

        let out = &self.buf[self.pos..self.pos + n];
        self.pos += n;

        Ok(out)
    }

    pub fn bytes(&mut self) -> Result<&'a [u8], Failure> {
        let n = self.varuint()?;
        let n = usize::try_from(n).map_err(|_| truncated("length-prefixed payload"))?;

        self.take(n)
    }

    pub fn str(&mut self) -> Result<&'a str, Failure> {
        std::str::from_utf8(self.bytes()?)
            .map_err(|e| fail(INVALID_ARGUMENT, format!("string is not UTF-8: {e}")))
    }

    fn i64(&mut self) -> Result<i64, Failure> {
        let b: [u8; 8] = self.take(8)?.try_into().expect("take returned 8 bytes");

        Ok(i64::from_le_bytes(b))
    }

    fn f64(&mut self) -> Result<f64, Failure> {
        let b: [u8; 8] = self.take(8)?.try_into().expect("take returned 8 bytes");

        Ok(f64::from_le_bytes(b))
    }

    /// A count that is about to drive a preallocation. Capped by what
    /// the buffer can possibly still hold, so a corrupt count cannot
    /// reserve gigabytes before the first element read fails.
    pub fn count(&mut self) -> Result<(usize, usize), Failure> {
        let n = self.varuint()?;
        let n = usize::try_from(n).map_err(|_| truncated("container elements"))?;

        Ok((n, n.min(self.remaining())))
    }

    /// The ref of a shared type being written, which must be the root
    /// marker: a value carrying an identity is an export echoed back
    /// as input, which is not a way to copy a node.
    fn input_ref(&mut self) -> Result<(), Failure> {
        match self.u8()? {
            REF_ROOT => Ok(()),
            REF_NESTED => Err(fail(
                INVALID_ARGUMENT,
                "an input value carries a ref; exports cannot be written back as input",
            )),
            other => Err(fail(
                INVALID_ARGUMENT,
                format!("unknown ref marker {other}"),
            )),
        }
    }

    /// A field only the module can fill, which an input leaves empty.
    fn empty_str(&mut self, what: &str) -> Result<(), Failure> {
        if !self.bytes()?.is_empty() {
            return Err(fail(
                INVALID_ARGUMENT,
                format!("an input value carries a {what}; exports cannot be written back as input"),
            ));
        }

        Ok(())
    }

    fn zero(&mut self, what: &str) -> Result<(), Failure> {
        if self.varuint()? != 0 {
            return Err(fail(
                INVALID_ARGUMENT,
                format!("an input value carries a {what}; exports cannot be written back as input"),
            ));
        }

        Ok(())
    }
}

fn truncated(what: &str) -> Failure {
    fail(
        INVALID_ARGUMENT,
        format!("encoded tree ends inside a {what}"),
    )
}

/// Decodes one input value from a batch: an op's payload, an embed in
/// a delta, an attribute value.
pub fn decode_value(dec: &mut Decoder, depth: usize) -> Result<Input, Failure> {
    if depth > MAX_DEPTH {
        return Err(too_deep());
    }

    let tag = dec.u8()?;

    match tag {
        ARRAY => {
            dec.input_ref()?;
            let (n, cap) = dec.count()?;
            let mut items: Vec<Input> = Vec::with_capacity(cap);
            for _ in 0..n {
                items.push(decode_value(dec, depth + 1)?);
            }

            Ok(Input::Array(items))
        }
        MAP => {
            dec.input_ref()?;
            let (n, cap) = dec.count()?;
            let mut entries: Vec<(Arc<str>, Input)> = Vec::with_capacity(cap);
            for _ in 0..n {
                let key: Arc<str> = Arc::from(dec.str()?);
                entries.push((key, decode_value(dec, depth + 1)?));
            }

            Ok(Input::Map(entries))
        }
        TEXT | XML_TEXT => {
            dec.input_ref()?;
            dec.empty_str("rendered string")?;
            dec.zero("length")?;
            let attrs = decode_node_attrs(dec, depth)?;
            let delta = decode_delta(dec, depth)?;

            // A fresh node starts empty, so a retain or delete may only
            // address what earlier ops of the same delta inserted.
            Sequence::default().apply_delta(&delta)?;

            if tag == TEXT {
                Ok(Input::Text { attrs, delta })
            } else {
                Ok(Input::XmlText { attrs, delta })
            }
        }
        XML_ELEM => {
            dec.input_ref()?;
            dec.empty_str("rendered string")?;
            let tag: Arc<str> = Arc::from(dec.str()?);
            let attrs = decode_node_attrs(dec, depth)?;
            let children = decode_children(dec, depth)?;

            Ok(Input::XmlElement {
                tag,
                attrs,
                children,
            })
        }
        XML_FRAG => {
            dec.input_ref()?;
            let children = decode_children(dec, depth)?;

            Ok(Input::XmlFragment { children })
        }
        DOC | WEAK => Err(fail(
            INVALID_ARGUMENT,
            format!("input tag {tag} is read-only; it cannot be written through the ABI"),
        )),
        _ => Ok(Input::Any(decode_any_tagged(dec, tag, depth)?)),
    }
}

fn decode_children(dec: &mut Decoder, depth: usize) -> Result<Vec<Input>, Failure> {
    let (n, cap) = dec.count()?;
    let mut children: Vec<Input> = Vec::with_capacity(cap);

    for i in 0..n {
        let child = decode_value(dec, depth + 1)?;
        if !child.is_xml_node() {
            return Err(fail(
                INVALID_ARGUMENT,
                format!("XML child {i} is not an XML_TEXT, XML_ELEM or XML_FRAG value"),
            ));
        }

        children.push(child);
    }

    Ok(children)
}

/// Node attributes: any input value except `UNDEFINED`, which yjs
/// stores but reads as absent, so writing one is a caller bug.
pub fn decode_node_attrs(dec: &mut Decoder, depth: usize) -> Result<NodeAttrs, Failure> {
    let (n, cap) = dec.count()?;
    let mut attrs: NodeAttrs = Vec::with_capacity(cap);

    for _ in 0..n {
        let key: Arc<str> = Arc::from(dec.str()?);
        let value = decode_value(dec, depth + 1)?;

        if matches!(value, Input::Any(Any::Undefined)) {
            return Err(fail(
                INVALID_ARGUMENT,
                format!("attribute {key:?} is UNDEFINED, which yjs reads as absent"),
            ));
        }

        attrs.push((key, value));
    }

    Ok(attrs)
}

/// Format attributes: JSON values only. A shared type cannot be a
/// format attribute in yjs (`ContentFormat` writes JSON), and
/// `UNDEFINED` reads as absent.
pub fn decode_format_attrs(dec: &mut Decoder, depth: usize) -> Result<Attrs, Failure> {
    let (n, cap) = dec.count()?;
    let mut attrs = Attrs::with_capacity(cap);

    for _ in 0..n {
        let key: Arc<str> = Arc::from(dec.str()?);
        let tag = dec.u8()?;

        match tag {
            UNDEFINED => {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!("format attribute {key:?} is UNDEFINED, which yjs reads as absent"),
                ))
            }
            ARRAY | MAP | TEXT | XML_ELEM | XML_TEXT | XML_FRAG | DOC | WEAK => {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!("format attribute {key:?} has shared-type tag {tag}; only JSON values format text"),
                ))
            }
            _ => {}
        }

        attrs.insert(key, decode_any_tagged(dec, tag, depth + 1)?);
    }

    Ok(attrs)
}

/// A write delta in yjs `applyDelta` form.
pub fn decode_delta(dec: &mut Decoder, depth: usize) -> Result<Vec<DeltaOp>, Failure> {
    let (n, cap) = dec.count()?;
    let mut ops: Vec<DeltaOp> = Vec::with_capacity(cap);

    for i in 0..n {
        let op = match dec.u8()? {
            OP_TEXT => {
                let text = dec.str()?.to_owned();
                let attrs = decode_format_attrs(dec, depth)?;

                DeltaOp::Insert(text, attrs)
            }
            OP_EMBED => {
                let value = decode_value(dec, depth + 1)?;
                if matches!(value, Input::Any(Any::Undefined)) {
                    return Err(fail(
                        INVALID_ARGUMENT,
                        format!("delta op {i} embeds UNDEFINED, which yjs reads as absent"),
                    ));
                }

                let attrs = decode_format_attrs(dec, depth)?;

                DeltaOp::Embed(value, attrs)
            }
            OP_RETAIN => {
                let n = dec.u32("retain count")?;
                let attrs = decode_format_attrs(dec, depth)?;

                DeltaOp::Retain(n, attrs)
            }
            OP_DELETE => DeltaOp::Delete(dec.u32("delete count")?),
            other => {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!("delta op {i} has unknown kind {other}"),
                ))
            }
        };

        ops.push(op);
    }

    Ok(ops)
}

fn decode_any(dec: &mut Decoder, depth: usize) -> Result<Any, Failure> {
    if depth > MAX_DEPTH {
        return Err(too_deep());
    }

    let tag = dec.u8()?;

    decode_any_tagged(dec, tag, depth)
}

/// The JSON-shaped half of the tag set, after the tag has been read.
fn decode_any_tagged(dec: &mut Decoder, tag: u8, depth: usize) -> Result<Any, Failure> {
    match tag {
        UNDEFINED => Ok(Any::Undefined),
        NULL => Ok(Any::Null),
        BOOL => match dec.u8()? {
            0 => Ok(Any::Bool(false)),
            1 => Ok(Any::Bool(true)),
            b => Err(fail(
                INVALID_ARGUMENT,
                format!("bool payload {b} is not 0 or 1"),
            )),
        },
        INT => Ok(Any::BigInt(dec.i64()?)),
        FLOAT => Ok(Any::Number(dec.f64()?)),
        STRING => Ok(Any::String(Arc::from(dec.str()?))),
        BYTES => Ok(Any::Buffer(Arc::from(dec.bytes()?))),
        JSON_ARRAY => {
            let (n, cap) = dec.count()?;
            let mut items: Vec<Any> = Vec::with_capacity(cap);
            for _ in 0..n {
                items.push(decode_any(dec, depth + 1)?);
            }

            Ok(Any::Array(Arc::from(items)))
        }
        JSON_MAP => {
            let (n, cap) = dec.count()?;
            let mut entries: HashMap<String, Any> = HashMap::with_capacity(cap);
            for _ in 0..n {
                let key = dec.str()?.to_owned();
                entries.insert(key, decode_any(dec, depth + 1)?);
            }

            Ok(Any::Map(Arc::new(entries)))
        }
        ARRAY | MAP | TEXT | XML_ELEM | XML_TEXT | XML_FRAG | DOC | WEAK => Err(fail(
            INVALID_ARGUMENT,
            format!("shared type tag {tag} cannot be nested inside a JSON value"),
        )),
        other => Err(fail(INVALID_ARGUMENT, format!("unknown tree tag {other}"))),
    }
}

fn too_deep() -> Failure {
    fail(
        INVALID_ARGUMENT,
        format!("the tree nests deeper than the {MAX_DEPTH} levels the encoding carries"),
    )
}

/// The encoding of an empty root of the given kind, for a root the
/// document has never seen: the same layout the root would have with
/// nothing in it.
pub fn empty_root(tag: u8) -> Vec<u8> {
    let mut enc = Encoder::new();
    enc.tag(tag);
    enc.tag(REF_ROOT);

    match tag {
        TEXT | XML_TEXT => {
            enc.str(""); // rendered
            enc.varuint(0); // length
            enc.varuint(0); // node attributes
            enc.varuint(0); // delta
        }
        _ => enc.varuint(0), // children or entries
    }

    enc.into_vec()
}

/// The encoding of "no value".
pub fn undefined() -> Vec<u8> {
    vec![UNDEFINED]
}
