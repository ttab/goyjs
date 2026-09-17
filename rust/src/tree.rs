//! The tree encoding: the one format in which document content crosses
//! the ABI, in both directions. `export` produces it from a yrs
//! subtree; `map_set` and `array_push` consume it as the value to
//! write. docs/abi.md §"Tree encoding" is the specification; this file
//! is the implementation and must agree with it byte for byte.
//!
//! A value is a tag byte followed by a payload whose shape the tag
//! fixes. Variable-length payloads carry a lib0 varuint - a byte length
//! for strings and bytes, an element count for containers. Nothing else
//! is framed: because the module and the Go binding ship in one commit,
//! a decoder never meets a tag it does not know, and the format spends
//! no bytes on skipping unknown nodes.

use std::collections::HashMap;
use std::sync::Arc;

use yrs::types::text::TextPrelim;
use yrs::{Any, Array, ArrayPrelim, GetString, In, Map, MapPrelim, Out, ReadTxn};

use crate::error::{fail, Failure, INVALID_ARGUMENT};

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
/// A YArray: varuint count, then count values.
pub const ARRAY: u8 = 9;
/// A YMap: varuint count, then count pairs of (varuint key length, key
/// bytes, value). Order is unspecified.
pub const MAP: u8 = 10;
/// A YText, rendered to its plain string: varuint byte length, then
/// UTF-8.
pub const TEXT: u8 = 11;
/// A YXmlElement rendered to its XML serialisation: varuint byte
/// length, then UTF-8.
pub const XML_ELEM: u8 = 12;
/// A YXmlText rendered to its plain string: varuint byte length, then
/// UTF-8.
pub const XML_TEXT: u8 = 13;
/// A YXmlFragment. Opaque; no payload.
pub const XML_FRAG: u8 = 14;
/// A subdocument. Opaque; no payload.
pub const DOC: u8 = 15;
/// A weak link. Opaque; no payload.
pub const WEAK: u8 = 16;

/// Deepest nesting `decode_input` accepts. A Go `Input` never comes
/// close; the limit exists so a corrupt buffer becomes an error rather
/// than a stack overflow, which would trap the whole instance.
const MAX_INPUT_DEPTH: usize = 256;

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

    /// Encodes a yrs value and, for shared containers, everything under
    /// it. Rich types are rendered to strings here, on the side that
    /// still has the document, so the Go binding never needs a second
    /// call to read one.
    pub fn out<T: ReadTxn>(&mut self, out: &Out, txn: &T) {
        match out {
            Out::Any(a) => self.any(a),
            Out::YText(t) => {
                self.tag(TEXT);
                self.str(&t.get_string(txn));
            }
            Out::YArray(a) => {
                // Collected first so the count written is the count of
                // values that follow, whatever len() says.
                let items: Vec<Out> = a.iter(txn).collect();
                self.tag(ARRAY);
                self.varuint(items.len() as u64);
                for item in &items {
                    self.out(item, txn);
                }
            }
            Out::YMap(m) => {
                let entries: Vec<(&str, Out)> = m.iter(txn).collect();
                self.tag(MAP);
                self.varuint(entries.len() as u64);
                for (k, v) in &entries {
                    self.str(k);
                    self.out(v, txn);
                }
            }
            Out::YXmlElement(x) => {
                self.tag(XML_ELEM);
                self.str(&x.get_string(txn));
            }
            Out::YXmlText(x) => {
                self.tag(XML_TEXT);
                self.str(&x.get_string(txn));
            }
            Out::YXmlFragment(_) => self.tag(XML_FRAG),
            Out::YDoc(_) => self.tag(DOC),
            #[cfg(feature = "weak")]
            Out::YWeakLink(_) => self.tag(WEAK),
            Out::UndefinedRef(_) => self.tag(UNDEFINED),
        }
    }

    pub fn any(&mut self, a: &Any) {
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
                    self.any(item);
                }
            }
            Any::Map(entries) => {
                self.tag(JSON_MAP);
                self.varuint(entries.len() as u64);
                for (k, v) in entries.iter() {
                    self.str(k);
                    self.any(v);
                }
            }
        }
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
    fn count(&mut self) -> Result<(usize, usize), Failure> {
        let n = self.varuint()?;
        let n = usize::try_from(n).map_err(|_| truncated("container elements"))?;

        Ok((n, n.min(self.remaining())))
    }
}

fn truncated(what: &str) -> Failure {
    fail(
        INVALID_ARGUMENT,
        format!("encoded tree ends inside a {what}"),
    )
}

/// Decodes one complete input value. The buffer must hold exactly one
/// value; trailing bytes are an error, since they mean the two sides
/// disagree about the format.
pub fn decode_input(buf: &[u8]) -> Result<In, Failure> {
    let mut dec = Decoder::new(buf);
    let value = decode_in(&mut dec, 0)?;

    if dec.remaining() != 0 {
        return Err(fail(
            INVALID_ARGUMENT,
            format!(
                "encoded tree has {} trailing bytes after the value",
                dec.remaining()
            ),
        ));
    }

    Ok(value)
}

fn decode_in(dec: &mut Decoder, depth: usize) -> Result<In, Failure> {
    if depth > MAX_INPUT_DEPTH {
        return Err(too_deep());
    }

    let tag = dec.u8()?;

    match tag {
        ARRAY => {
            let (n, cap) = dec.count()?;
            let mut items: Vec<In> = Vec::with_capacity(cap);
            for _ in 0..n {
                items.push(decode_in(dec, depth + 1)?);
            }

            Ok(In::Array(ArrayPrelim::from(items)))
        }
        MAP => {
            let (n, cap) = dec.count()?;
            let mut entries: Vec<(Arc<str>, In)> = Vec::with_capacity(cap);
            for _ in 0..n {
                let key: Arc<str> = Arc::from(dec.str()?);
                entries.push((key, decode_in(dec, depth + 1)?));
            }

            Ok(In::Map(entries.into_iter().collect::<MapPrelim>()))
        }
        TEXT => Ok(In::from(TextPrelim::new(dec.str()?))),
        XML_ELEM | XML_TEXT | XML_FRAG | DOC | WEAK => Err(fail(
            INVALID_ARGUMENT,
            format!("input tag {tag} is read-only; it cannot be written through the ABI"),
        )),
        _ => Ok(In::Any(decode_any_tagged(dec, tag, depth)?)),
    }
}

fn decode_any(dec: &mut Decoder, depth: usize) -> Result<Any, Failure> {
    if depth > MAX_INPUT_DEPTH {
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
            b => Err(fail(INVALID_ARGUMENT, format!("bool payload {b} is not 0 or 1"))),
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
        ARRAY | MAP | TEXT => Err(fail(
            INVALID_ARGUMENT,
            format!("shared type tag {tag} cannot be nested inside a JSON value"),
        )),
        other => Err(fail(INVALID_ARGUMENT, format!("unknown tree tag {other}"))),
    }
}

fn too_deep() -> Failure {
    fail(
        INVALID_ARGUMENT,
        format!("encoded tree nests deeper than {MAX_INPUT_DEPTH} levels"),
    )
}

/// The encoding of an empty container of the given root kind, for a
/// root the document has never seen.
pub fn empty_container(tag: u8) -> Vec<u8> {
    let mut enc = Encoder::new();
    enc.tag(tag);
    enc.varuint(0);

    enc.into_vec()
}

/// The encoding of "no value".
pub fn undefined() -> Vec<u8> {
    vec![UNDEFINED]
}
