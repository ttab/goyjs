//! Native tests of the encodings and the write path against a real yrs
//! document. They run with `cargo test` on the host target inside the
//! pinned image; the Go conformance suite is what proves the wasm build
//! against the reference yjs.

use std::sync::Arc;

use yrs::types::text::YChange;
use yrs::updates::decoder::Decode;
use yrs::{Any, Array, GetString, Map, Out, ReadTxn, Text, Transact, Xml, XmlFragment};

use crate::error::{Failure, INVALID_ARGUMENT, OUT_OF_RANGE, STALE_REF};
use crate::tree::{self, Encoder};
use crate::write::{self, Op};
use crate::{new_doc, refs};

/// Builds a batch, one op at a time. Each `op_*` call writes the op
/// header and the caller appends the payload through the encoder.
struct Batch {
    enc: Encoder,
    count: u64,
}

impl Batch {
    fn new() -> Self {
        Batch {
            enc: Encoder::new(),
            count: 0,
        }
    }

    fn root(&mut self, kind: u8, root_kind: u8, name: &str) -> &mut Encoder {
        self.count += 1;
        self.enc.tag(kind);
        self.enc.tag(write::TARGET_ROOT);
        self.enc.tag(root_kind);
        self.enc.str(name);

        &mut self.enc
    }

    fn by_ref(&mut self, kind: u8, client: u64, clock: u32) -> &mut Encoder {
        self.count += 1;
        self.enc.tag(kind);
        self.enc.tag(write::TARGET_REF);
        self.enc.varuint(client);
        self.enc.varuint(u64::from(clock));

        &mut self.enc
    }

    fn finish(self) -> Vec<u8> {
        let mut out = Encoder::new();
        out.varuint(self.count);
        let mut bytes = out.into_vec();
        bytes.extend(self.enc.into_vec());

        bytes
    }

    fn apply(self, doc: &yrs::Doc) -> Result<(), Failure> {
        let ops: Vec<Op> = write::decode(&self.finish())?;

        write::apply(doc, ops, &[])
    }
}

fn string(enc: &mut Encoder, s: &str) {
    enc.tag(tree::STRING);
    enc.str(s);
}

fn no_attrs(enc: &mut Encoder) {
    enc.varuint(0);
}

fn bold(enc: &mut Encoder) {
    enc.varuint(1);
    enc.str("bold");
    enc.tag(tree::BOOL);
    enc.tag(1);
}

/// A TEXT_INSERT payload with the given attribute marker and, for
/// marker 1, no attributes.
fn text_insert(enc: &mut Encoder, index: u32, text: &str, explicit: bool) {
    enc.varuint(u64::from(index));
    enc.str(text);
    if explicit {
        enc.tag(1);
        no_attrs(enc);
    } else {
        enc.tag(0);
    }
}

fn runs<T: ReadTxn>(txn: &T, text: &impl Text) -> Vec<(String, Option<Vec<(String, Any)>>)> {
    text.diff(txn, YChange::identity)
        .into_iter()
        .map(|d| {
            let run = match d.insert {
                Out::Any(Any::String(s)) => s.to_string(),
                other => format!("<{other:?}>"),
            };
            let attrs = d.attributes.map(|a| {
                let mut v: Vec<(String, Any)> =
                    a.iter().map(|(k, v)| (k.to_string(), v.clone())).collect();
                v.sort_by(|a, b| a.0.cmp(&b.0));
                v
            });

            (run, attrs)
        })
        .collect()
}

fn state(doc: &yrs::Doc) -> Vec<u8> {
    doc.transact()
        .encode_state_as_update_v1(&Default::default())
}

#[test]
fn indices_are_utf16_code_units() {
    let doc = new_doc(1);

    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        0,
        "Hä★🇸🇪",
        true,
    );
    b.apply(&doc).unwrap();

    let text = doc.get_or_insert_text("t");
    assert_eq!(text.len(&doc.transact()), 7, "H=1 ä=1 ★=1 flag=4");

    // Between ä and ★, which in UTF-8 bytes would be offset 3.
    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        2,
        "!",
        true,
    );
    b.apply(&doc).unwrap();
    assert_eq!(text.get_string(&doc.transact()), "Hä!★🇸🇪");

    // Delete the star: one unit at index 3.
    let mut b = Batch::new();
    let enc = b.root(write::TEXT_DELETE, write::ROOT_TEXT, "t");
    enc.varuint(3);
    enc.varuint(1);
    b.apply(&doc).unwrap();
    assert_eq!(text.get_string(&doc.transact()), "Hä!🇸🇪");
    assert_eq!(text.len(&doc.transact()), 7);
}

#[test]
fn rich_value_under_a_map_key() {
    let doc = new_doc(1);

    // document.body = XML_TEXT{type: "core/text", properties: {}}
    //   delta: [embed XML_TEXT{id: "b1"}[ "Hej " | "värld"(bold) ], "x"]
    let mut b = Batch::new();
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "document");
    enc.str("body");
    enc.tag(tree::XML_TEXT);
    enc.tag(tree::REF_ROOT);
    enc.str(""); // rendered
    enc.varuint(0); // length
    enc.varuint(2); // node attributes
    enc.str("type");
    string(enc, "core/text");
    enc.str("properties");
    enc.tag(tree::JSON_MAP);
    enc.varuint(0);
    enc.varuint(2); // delta
    enc.tag(tree::OP_EMBED);
    enc.tag(tree::XML_TEXT);
    enc.tag(tree::REF_ROOT);
    enc.str("");
    enc.varuint(0);
    enc.varuint(1);
    enc.str("id");
    string(enc, "b1");
    enc.varuint(2);
    enc.tag(tree::OP_TEXT);
    enc.str("Hej ");
    no_attrs(enc);
    enc.tag(tree::OP_TEXT);
    enc.str("värld");
    bold(enc);
    no_attrs(enc); // the embed's own format attributes
    enc.tag(tree::OP_TEXT);
    enc.str("x");
    no_attrs(enc);
    b.apply(&doc).unwrap();

    let map = doc.get_or_insert_map("document");
    let txn = doc.transact();

    let Some(Out::YXmlText(body)) = map.get(&txn, "body") else {
        panic!("body is not a YXmlText");
    };

    assert_eq!(
        body.get_attribute(&txn, "type"),
        Some(Out::Any(Any::String(Arc::from("core/text"))))
    );
    assert!(matches!(
        body.get_attribute(&txn, "properties"),
        Some(Out::Any(Any::Map(_)))
    ));
    assert_eq!(body.len(&txn), 2, "one embed and one character");

    let diffs = body.diff(&txn, YChange::identity);
    assert_eq!(diffs.len(), 2);

    let Out::YXmlText(block) = &diffs[0].insert else {
        panic!("first op is not an embedded YXmlText");
    };
    assert_eq!(
        block.get_attribute(&txn, "id"),
        Some(Out::Any(Any::String(Arc::from("b1"))))
    );
    assert_eq!(block.len(&txn), 9);
    assert_eq!(
        runs(&txn, block),
        vec![
            ("Hej ".to_string(), None),
            (
                "värld".to_string(),
                Some(vec![("bold".to_string(), Any::Bool(true))])
            ),
        ]
    );

    // The export carries the structure back: a root map, a nested
    // XML_TEXT with a ref, its attributes and its delta.
    let mut enc = Encoder::new();
    enc.out(&Out::YMap(map.clone()), &txn).unwrap();
    let bytes = enc.into_vec();
    assert_eq!(&bytes[..3], &[tree::MAP, tree::REF_ROOT, 1]);

    let tree = read_export(&bytes);
    let Tree::Map(entries) = tree else {
        panic!("export is not a map");
    };
    let Tree::Rich {
        tag,
        nested,
        rendered: _,
        len,
        attrs,
        delta,
        ..
    } = &entries[0].1
    else {
        panic!("body is not rich");
    };
    assert_eq!(*tag, tree::XML_TEXT);
    assert!(nested, "a nested type carries its item ID");
    assert_eq!(*len, 2);
    assert_eq!(attrs.len(), 2);
    let mut keys: Vec<&str> = attrs.iter().map(|(k, _)| k.as_str()).collect();
    keys.sort_unstable();
    assert_eq!(keys, ["properties", "type"]);
    for (key, value) in attrs {
        match (key.as_str(), value) {
            ("type", Tree::Scalar(tag)) => assert_eq!(*tag, tree::STRING),
            ("properties", Tree::Map(entries)) => assert!(entries.is_empty()),
            other => panic!("unexpected attribute {other:?}"),
        }
    }
    assert_eq!(delta.len(), 2);
    let Tree::Rich {
        tag: inner_tag,
        len: inner_len,
        delta: inner_delta,
        ..
    } = &delta[0].0
    else {
        panic!("first delta op is not an embedded rich value");
    };
    assert_eq!(*inner_tag, tree::XML_TEXT);
    assert_eq!(*inner_len, 9);
    assert_eq!(inner_delta.len(), 2);
    assert_eq!(inner_delta[1].1.len(), 1, "värld carries bold");
}

#[test]
fn xml_element_and_fragment_export() {
    let doc = new_doc(1);

    let mut b = Batch::new();
    let enc = b.root(write::XML_PUSH, write::ROOT_XML_FRAGMENT, "prosemirror");
    enc.tag(tree::XML_ELEM);
    enc.tag(tree::REF_ROOT);
    enc.str(""); // rendered
    enc.str("paragraph");
    enc.varuint(1);
    enc.str("align");
    string(enc, "left");
    enc.varuint(1); // children
    enc.tag(tree::XML_TEXT);
    enc.tag(tree::REF_ROOT);
    enc.str("");
    enc.varuint(0);
    enc.varuint(0);
    enc.varuint(1);
    enc.tag(tree::OP_TEXT);
    enc.str("hello");
    no_attrs(enc);
    b.apply(&doc).unwrap();

    let frag = doc.get_or_insert_xml_fragment("prosemirror");
    let txn = doc.transact();
    assert_eq!(frag.len(&txn), 1);
    assert_eq!(
        frag.get_string(&txn),
        "<paragraph align=\"left\">hello</paragraph>"
    );

    let mut enc = Encoder::new();
    enc.out(&Out::YXmlFragment(frag.clone()), &txn).unwrap();
    let Tree::Children(tag, nested, children) = read_export(&enc.into_vec()) else {
        panic!("export is not a fragment");
    };
    assert_eq!(tag, tree::XML_FRAG);
    assert!(!nested, "a root carries no item ID");
    assert_eq!(children.len(), 1);
    let Tree::Rich {
        tag,
        nested,
        rendered,
        elem_tag,
        attrs,
        children: elem_children,
        ..
    } = &children[0]
    else {
        panic!("child is not an element");
    };
    assert_eq!(*tag, tree::XML_ELEM);
    assert!(nested);
    assert_eq!(rendered, "<paragraph align=\"left\">hello</paragraph>");
    assert_eq!(elem_tag, "paragraph");
    assert_eq!(attrs.len(), 1);
    assert_eq!(elem_children.len(), 1);
}

#[test]
fn a_refused_batch_changes_nothing() {
    let doc = new_doc(1);

    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        0,
        "abc",
        true,
    );
    b.apply(&doc).unwrap();
    let before = state(&doc);

    // Op 0 is fine, op 1 is past the end after op 0 has run.
    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        3,
        "d",
        true,
    );
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        5,
        "e",
        true,
    );
    let err = b.apply(&doc).unwrap_err();
    assert_eq!(err.code, OUT_OF_RANGE);
    assert_eq!(err.index, 1);
    assert_eq!(state(&doc), before, "nothing of the batch applied");

    // A text op on a map root.
    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_MAP, "m"),
        0,
        "x",
        true,
    );
    let err = b.apply(&doc).unwrap_err();
    assert_eq!(err.code, INVALID_ARGUMENT);
    assert_eq!(err.index, 0);

    // A delete running past the end, and a format that does.
    let mut b = Batch::new();
    let enc = b.root(write::TEXT_DELETE, write::ROOT_TEXT, "t");
    enc.varuint(2);
    enc.varuint(2);
    assert_eq!(b.apply(&doc).unwrap_err().code, OUT_OF_RANGE);

    let mut b = Batch::new();
    let enc = b.root(write::TEXT_FORMAT, write::ROOT_TEXT, "t");
    enc.varuint(1);
    enc.varuint(3);
    bold(enc);
    assert_eq!(b.apply(&doc).unwrap_err().code, OUT_OF_RANGE);

    // An export echoed back as input.
    let mut b = Batch::new();
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "m");
    enc.str("k");
    enc.tag(tree::MAP);
    enc.tag(tree::REF_NESTED);
    enc.varuint(1);
    enc.varuint(0);
    enc.varuint(0);
    let err = b.apply(&doc).unwrap_err();
    assert_eq!(err.code, INVALID_ARGUMENT);
    assert!(err.message.contains("ref"), "{}", err.message);

    // A shared type as a format attribute.
    let mut b = Batch::new();
    let enc = b.root(write::TEXT_FORMAT, write::ROOT_TEXT, "t");
    enc.varuint(0);
    enc.varuint(1);
    enc.varuint(1);
    enc.str("mark");
    enc.tag(tree::MAP);
    enc.tag(tree::REF_ROOT);
    enc.varuint(0);
    assert_eq!(b.apply(&doc).unwrap_err().code, INVALID_ARGUMENT);

    assert_eq!(state(&doc), before);
}

#[test]
fn refs_address_nested_types_until_they_are_deleted() {
    let doc = new_doc(1);

    let mut b = Batch::new();
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "document");
    enc.str("body");
    enc.tag(tree::TEXT);
    enc.tag(tree::REF_ROOT);
    enc.str("");
    enc.varuint(0);
    enc.varuint(0);
    enc.varuint(1);
    enc.tag(tree::OP_TEXT);
    enc.str("ab");
    no_attrs(enc);
    b.apply(&doc).unwrap();

    let map = doc.get_or_insert_map("document");
    let (client, clock) = {
        let txn = doc.transact();
        let Some(Out::YText(t)) = map.get(&txn, "body") else {
            panic!("body is not a YText");
        };
        let branch: &yrs::branch::Branch = t.as_ref();
        let yrs::BranchID::Nested(id) = branch.id() else {
            panic!("nested type has no item ID");
        };

        // The export carries the same ID.
        let mut enc = Encoder::new();
        enc.out(&Out::YText(t.clone()), &txn).unwrap();
        let Tree::Rich { nested, .. } = read_export(&enc.into_vec()) else {
            panic!("not rich");
        };
        assert!(nested);

        (id.client.get(), id.clock)
    };

    let mut b = Batch::new();
    text_insert(b.by_ref(write::TEXT_INSERT, client, clock), 2, "c", false);
    b.apply(&doc).unwrap();
    {
        let txn = doc.transact();
        let Some(Out::YText(t)) = map.get(&txn, "body") else {
            panic!("body is not a YText");
        };
        assert_eq!(t.get_string(&txn), "abc");
        assert!(refs::lookup(&txn, client, clock).is_ok());
    }

    // Replacing the key deletes the text; the ref goes stale.
    let mut b = Batch::new();
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "document");
    enc.str("body");
    string(enc, "plain");
    b.apply(&doc).unwrap();

    let txn = doc.transact();
    assert_eq!(
        refs::lookup(&txn, client, clock).unwrap_err().code,
        STALE_REF
    );
    assert_eq!(refs::lookup(&txn, 99, 0).unwrap_err().code, STALE_REF);
    drop(txn);

    let mut b = Batch::new();
    text_insert(b.by_ref(write::TEXT_INSERT, client, clock), 0, "x", false);
    let err = b.apply(&doc).unwrap_err();
    assert_eq!(err.code, STALE_REF);
    assert_eq!(err.index, 0);
}

#[test]
fn apply_delta_is_yjs_apply_delta() {
    let doc = new_doc(1);

    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        0,
        "abc",
        true,
    );
    b.apply(&doc).unwrap();

    // retain 1 (bold), delete 1, insert "Z" unformatted.
    let mut b = Batch::new();
    let enc = b.root(write::TEXT_APPLY_DELTA, write::ROOT_TEXT, "t");
    enc.varuint(3);
    enc.tag(tree::OP_RETAIN);
    enc.varuint(1);
    bold(enc);
    enc.tag(tree::OP_DELETE);
    enc.varuint(1);
    enc.tag(tree::OP_TEXT);
    enc.str("Z");
    no_attrs(enc);
    b.apply(&doc).unwrap();

    let text = doc.get_or_insert_text("t");
    let txn = doc.transact();
    assert_eq!(text.get_string(&txn), "aZc");
    assert_eq!(
        runs(&txn, &text),
        vec![
            (
                "a".to_string(),
                Some(vec![("bold".to_string(), Any::Bool(true))])
            ),
            ("Zc".to_string(), None),
        ]
    );
    drop(txn);

    // A delta that runs past the end is refused whole.
    let mut b = Batch::new();
    let enc = b.root(write::TEXT_APPLY_DELTA, write::ROOT_TEXT, "t");
    enc.varuint(2);
    enc.tag(tree::OP_TEXT);
    enc.str("Q");
    no_attrs(enc);
    enc.tag(tree::OP_DELETE);
    enc.varuint(4);
    let err = b.apply(&doc).unwrap_err();
    assert_eq!(err.code, OUT_OF_RANGE);
    assert_eq!(text.get_string(&doc.transact()), "aZc");
}

#[test]
fn plain_insert_inherits_and_explicit_insert_does_not() {
    let doc = new_doc(1);

    let mut b = Batch::new();
    let enc = b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t");
    enc.varuint(0);
    enc.str("ab");
    enc.tag(1);
    bold(enc);
    b.apply(&doc).unwrap();

    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        2,
        "c",
        false,
    );
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        3,
        "d",
        true,
    );
    b.apply(&doc).unwrap();

    let text = doc.get_or_insert_text("t");
    let txn = doc.transact();
    assert_eq!(
        runs(&txn, &text),
        vec![
            (
                "abc".to_string(),
                Some(vec![("bold".to_string(), Any::Bool(true))])
            ),
            ("d".to_string(), None),
        ]
    );
}

#[test]
fn text_embeds_and_attributes() {
    let doc = new_doc(1);

    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        0,
        "ab",
        true,
    );
    let enc = b.root(write::TEXT_INSERT_EMBED, write::ROOT_TEXT, "t");
    enc.varuint(1);
    enc.tag(tree::JSON_MAP);
    enc.varuint(1);
    enc.str("image");
    string(enc, "x.png");
    no_attrs(enc);
    let enc = b.root(write::ATTR_SET, write::ROOT_TEXT, "t");
    enc.str("lang");
    string(enc, "sv");
    b.apply(&doc).unwrap();

    let text = doc.get_or_insert_text("t");
    let txn = doc.transact();
    assert_eq!(text.len(&txn), 3);

    let diffs = text.diff(&txn, YChange::identity);
    assert_eq!(diffs.len(), 3);
    assert!(matches!(diffs[1].insert, Out::Any(Any::Map(_))));

    let branch: &yrs::branch::Branch = text.as_ref();
    let attrs = yrs::XmlTextRef::from(yrs::branch::BranchPtr::from(branch));
    assert_eq!(
        attrs.get_attribute(&txn, "lang"),
        Some(Out::Any(Any::String(Arc::from("sv"))))
    );
    drop(txn);

    let mut b = Batch::new();
    b.root(write::ATTR_REMOVE, write::ROOT_TEXT, "t")
        .str("lang");
    b.apply(&doc).unwrap();
    assert_eq!(attrs.get_attribute(&doc.transact(), "lang"), None);
}

#[test]
fn absent_roots_encode_empty() {
    assert_eq!(
        tree::empty_root(tree::MAP),
        vec![tree::MAP, tree::REF_ROOT, 0]
    );
    assert_eq!(
        tree::empty_root(tree::TEXT),
        vec![tree::TEXT, tree::REF_ROOT, 0, 0, 0, 0]
    );
    assert_eq!(
        tree::empty_root(tree::XML_FRAG),
        vec![tree::XML_FRAG, tree::REF_ROOT, 0]
    );
}

/// A decoded export, enough to assert on structure.
#[derive(Debug)]
enum Tree {
    Scalar(u8),
    Map(Vec<(String, Tree)>),
    Children(u8, bool, Vec<Tree>),
    Rich {
        tag: u8,
        nested: bool,
        rendered: String,
        len: u64,
        elem_tag: String,
        attrs: Vec<(String, Tree)>,
        delta: Vec<(Tree, Vec<(String, Tree)>)>,
        children: Vec<Tree>,
    },
}

fn read_export(buf: &[u8]) -> Tree {
    let mut dec = tree::Decoder::new(buf);
    let t = read_tree(&mut dec);
    assert_eq!(dec.remaining(), 0, "trailing bytes");

    t
}

fn read_ref(dec: &mut tree::Decoder) -> bool {
    match dec.u8().unwrap() {
        tree::REF_ROOT => false,
        tree::REF_NESTED => {
            dec.varuint().unwrap();
            dec.varuint().unwrap();

            true
        }
        other => panic!("bad ref marker {other}"),
    }
}

fn read_attrs(dec: &mut tree::Decoder) -> Vec<(String, Tree)> {
    let n = dec.varuint().unwrap();
    (0..n)
        .map(|_| {
            let k = dec.str().unwrap().to_owned();
            (k, read_tree(dec))
        })
        .collect()
}

fn read_list(dec: &mut tree::Decoder) -> Vec<Tree> {
    let n = dec.varuint().unwrap();
    (0..n).map(|_| read_tree(dec)).collect()
}

fn read_tree(dec: &mut tree::Decoder) -> Tree {
    let tag = dec.u8().unwrap();
    match tag {
        tree::UNDEFINED | tree::NULL => Tree::Scalar(tag),
        tree::BOOL => {
            dec.u8().unwrap();
            Tree::Scalar(tag)
        }
        tree::INT | tree::FLOAT => {
            dec.take(8).unwrap();
            Tree::Scalar(tag)
        }
        tree::STRING | tree::BYTES => {
            dec.bytes().unwrap();
            Tree::Scalar(tag)
        }
        tree::JSON_ARRAY => Tree::Children(tag, false, read_list(dec)),
        tree::JSON_MAP => Tree::Map(read_attrs(dec)),
        tree::ARRAY => {
            let nested = read_ref(dec);
            Tree::Children(tag, nested, read_list(dec))
        }
        tree::MAP => {
            read_ref(dec);
            Tree::Map(read_attrs(dec))
        }
        tree::TEXT | tree::XML_TEXT => {
            let nested = read_ref(dec);
            let rendered = dec.str().unwrap().to_owned();
            let len = dec.varuint().unwrap();
            let attrs = read_attrs(dec);
            let n = dec.varuint().unwrap();
            let delta = (0..n)
                .map(|_| {
                    let value = match dec.u8().unwrap() {
                        tree::OP_TEXT => {
                            dec.str().unwrap();
                            Tree::Scalar(tree::STRING)
                        }
                        tree::OP_EMBED => read_tree(dec),
                        other => panic!("op {other} in an export"),
                    };
                    (value, read_attrs(dec))
                })
                .collect();

            Tree::Rich {
                tag,
                nested,
                rendered,
                len,
                elem_tag: String::new(),
                attrs,
                delta,
                children: Vec::new(),
            }
        }
        tree::XML_ELEM => {
            let nested = read_ref(dec);
            let rendered = dec.str().unwrap().to_owned();
            let elem_tag = dec.str().unwrap().to_owned();
            let attrs = read_attrs(dec);
            let children = read_list(dec);

            Tree::Rich {
                tag,
                nested,
                rendered,
                len: 0,
                elem_tag,
                attrs,
                delta: Vec::new(),
                children,
            }
        }
        tree::XML_FRAG => {
            let nested = read_ref(dec);
            Tree::Children(tag, nested, read_list(dec))
        }
        other => panic!("unexpected tag {other}"),
    }
}

#[test]
fn indices_inside_a_surrogate_pair_are_refused() {
    let doc = new_doc(1);

    // 😀 is two UTF-16 units, so index 1 is inside it.
    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        0,
        "😀abc",
        true,
    );
    b.apply(&doc).unwrap();
    let before = state(&doc);

    let refused = |b: Batch, what: &str| {
        let err = b.apply(&doc).unwrap_err();
        assert_eq!(err.code, OUT_OF_RANGE, "{what}: {}", err.message);
        assert!(
            err.message.contains("surrogate pair"),
            "{what}: {}",
            err.message
        );
        assert_eq!(state(&doc), before, "{what} changed the document");
    };

    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        1,
        "X",
        false,
    );
    refused(b, "insert");

    let mut b = Batch::new();
    let enc = b.root(write::TEXT_INSERT_EMBED, write::ROOT_TEXT, "t");
    enc.varuint(1);
    enc.tag(tree::JSON_MAP);
    enc.varuint(0);
    no_attrs(enc);
    refused(b, "embed");

    let mut b = Batch::new();
    let enc = b.root(write::TEXT_DELETE, write::ROOT_TEXT, "t");
    enc.varuint(1);
    enc.varuint(1);
    refused(b, "delete starting inside");

    let mut b = Batch::new();
    let enc = b.root(write::TEXT_DELETE, write::ROOT_TEXT, "t");
    enc.varuint(0);
    enc.varuint(1);
    refused(b, "delete ending inside");

    let mut b = Batch::new();
    let enc = b.root(write::TEXT_FORMAT, write::ROOT_TEXT, "t");
    enc.varuint(1);
    enc.varuint(2);
    bold(enc);
    refused(b, "format");

    // A delta whose retain lands inside the pair, and one whose delete
    // does.
    let mut b = Batch::new();
    let enc = b.root(write::TEXT_APPLY_DELTA, write::ROOT_TEXT, "t");
    enc.varuint(2);
    enc.tag(tree::OP_RETAIN);
    enc.varuint(1);
    no_attrs(enc);
    enc.tag(tree::OP_TEXT);
    enc.str("X");
    no_attrs(enc);
    refused(b, "delta retain");

    let mut b = Batch::new();
    let enc = b.root(write::TEXT_APPLY_DELTA, write::ROOT_TEXT, "t");
    enc.varuint(1);
    enc.tag(tree::OP_DELETE);
    enc.varuint(1);
    refused(b, "delta delete");

    // A pair the batch itself inserts is a pair too: "😀abc" + "😀" at
    // 5 makes index 6 fall inside the new one.
    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        5,
        "😀",
        false,
    );
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        6,
        "X",
        false,
    );
    let err = b.apply(&doc).unwrap_err();
    assert_eq!(err.code, OUT_OF_RANGE);
    assert_eq!(err.index, 1);
    assert_eq!(state(&doc), before);

    // The boundary after the pair is fine.
    let mut b = Batch::new();
    text_insert(
        b.root(write::TEXT_INSERT, write::ROOT_TEXT, "t"),
        2,
        "X",
        false,
    );
    b.apply(&doc).unwrap();

    let text = doc.get_or_insert_text("t");
    let txn = doc.transact();
    assert_eq!(text.get_string(&txn), "😀Xabc");
    assert_eq!(text.len(&txn), 6);
}

/// The item ID of a nested shared type.
fn nested_id(out: &Out) -> (u64, u32) {
    let branch = refs::out_branch(out).expect("a shared type");
    let yrs::BranchID::Nested(id) = branch.id() else {
        panic!("nested type has no item ID");
    };

    (id.client.get(), id.clock)
}

#[test]
fn a_target_removed_earlier_in_the_batch_is_stale() {
    let doc = new_doc(1);

    // document.body = XML_TEXT{meta: MAP{}}[embed XML_TEXT{id: "b1"}["Hej"], "x"]
    // list = ARRAY[MAP{}]
    let mut b = Batch::new();
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "document");
    enc.str("body");
    enc.tag(tree::XML_TEXT);
    enc.tag(tree::REF_ROOT);
    enc.str("");
    enc.varuint(0);
    enc.varuint(1); // node attributes
    enc.str("meta");
    enc.tag(tree::MAP);
    enc.tag(tree::REF_ROOT);
    enc.varuint(0);
    enc.varuint(2); // delta
    enc.tag(tree::OP_EMBED);
    enc.tag(tree::XML_TEXT);
    enc.tag(tree::REF_ROOT);
    enc.str("");
    enc.varuint(0);
    enc.varuint(1);
    enc.str("id");
    string(enc, "b1");
    enc.varuint(1);
    enc.tag(tree::OP_TEXT);
    enc.str("Hej");
    no_attrs(enc);
    no_attrs(enc);
    enc.tag(tree::OP_TEXT);
    enc.str("x");
    no_attrs(enc);
    let enc = b.root(write::ARRAY_PUSH, write::ROOT_ARRAY, "list");
    enc.tag(tree::MAP);
    enc.tag(tree::REF_ROOT);
    enc.varuint(0);
    b.apply(&doc).unwrap();

    let map = doc.get_or_insert_map("document");
    let list = doc.get_or_insert_array("list");
    let (body, block, meta, elem) = {
        let txn = doc.transact();
        let body_out = map.get(&txn, "body").expect("body");
        let Out::YXmlText(body_ref) = &body_out else {
            panic!("body is not a YXmlText");
        };
        let block = nested_id(&body_ref.diff(&txn, YChange::identity)[0].insert);
        let meta = nested_id(&body_ref.get_attribute(&txn, "meta").expect("meta"));
        let elem = nested_id(&list.get(&txn, 0).expect("element"));

        (nested_id(&body_out), block, meta, elem)
    };
    let before = state(&doc);

    let stale = |b: Batch, what: &str| {
        let err = b.apply(&doc).unwrap_err();
        assert_eq!(err.code, STALE_REF, "{what}: {}", err.message);
        assert_eq!(err.index, 1, "{what}");
        assert!(err.message.contains("op 0"), "{what}: {}", err.message);
        assert_eq!(state(&doc), before, "{what} changed the document");
    };

    // The key is replaced, then its old value written into.
    let mut b = Batch::new();
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "document");
    enc.str("body");
    string(enc, "plain");
    text_insert(b.by_ref(write::TEXT_INSERT, body.0, body.1), 0, "X", false);
    stale(b, "map set then insert");

    // The key is deleted, then its old value deleted from: yrs would
    // panic removing from a deleted type.
    let mut b = Batch::new();
    b.root(write::MAP_DELETE, write::ROOT_MAP, "document")
        .str("body");
    let enc = b.by_ref(write::TEXT_DELETE, body.0, body.1);
    enc.varuint(0);
    enc.varuint(2);
    stale(b, "map delete then delete");

    // The embed is deleted, then written into.
    let mut b = Batch::new();
    let enc = b.by_ref(write::TEXT_DELETE, body.0, body.1);
    enc.varuint(0);
    enc.varuint(1);
    let enc = b.by_ref(write::ATTR_SET, block.0, block.1);
    enc.str("id");
    string(enc, "b2");
    stale(b, "embed deleted then attribute set");

    // The same through a delta's delete.
    let mut b = Batch::new();
    let enc = b.by_ref(write::TEXT_APPLY_DELTA, body.0, body.1);
    enc.varuint(1);
    enc.tag(tree::OP_DELETE);
    enc.varuint(1);
    text_insert(b.by_ref(write::TEXT_INSERT, block.0, block.1), 0, "X", false);
    stale(b, "delta delete then insert");

    // The key is replaced, then a type nested two levels under its old
    // value written into.
    let mut b = Batch::new();
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "document");
    enc.str("body");
    string(enc, "plain");
    text_insert(b.by_ref(write::TEXT_INSERT, block.0, block.1), 0, "X", false);
    stale(b, "map set then insert into a grandchild");

    // An attribute is replaced, then the shared type it held written to.
    let mut b = Batch::new();
    let enc = b.by_ref(write::ATTR_SET, body.0, body.1);
    enc.str("meta");
    string(enc, "s");
    let enc = b.by_ref(write::MAP_SET, meta.0, meta.1);
    enc.str("k");
    string(enc, "v");
    stale(b, "attribute set then map set");

    // An array range is deleted, then an element in it written to.
    let mut b = Batch::new();
    let enc = b.root(write::ARRAY_DELETE, write::ROOT_ARRAY, "list");
    enc.varuint(0);
    enc.varuint(1);
    let enc = b.by_ref(write::MAP_SET, elem.0, elem.1);
    enc.str("k");
    string(enc, "v");
    stale(b, "array delete then map set");

    // The order the ops are recorded in decides: writing into the
    // value and then replacing the key is applied.
    let mut b = Batch::new();
    text_insert(b.by_ref(write::TEXT_INSERT, block.0, block.1), 0, "X", false);
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "document");
    enc.str("body");
    string(enc, "plain");
    b.apply(&doc).unwrap();

    let txn = doc.transact();
    assert_eq!(
        map.get(&txn, "body"),
        Some(Out::Any(Any::String(Arc::from("plain"))))
    );
    assert_eq!(refs::lookup(&txn, body.0, body.1).unwrap_err().code, STALE_REF);
}

#[test]
fn exports_deeper_than_the_encoding_carries_are_refused() {
    let doc = new_doc(1);

    // A fragment nested MAX_DEPTH levels deep is the deepest input a
    // batch takes; a second batch under the deepest node doubles it.
    fn nested(enc: &mut Encoder, levels: usize) {
        for _ in 0..levels {
            enc.tag(tree::XML_FRAG);
            enc.tag(tree::REF_ROOT);
            enc.varuint(1);
        }
        enc.tag(tree::XML_FRAG);
        enc.tag(tree::REF_ROOT);
        enc.varuint(0);
    }

    let mut b = Batch::new();
    nested(
        b.root(write::XML_PUSH, write::ROOT_XML_FRAGMENT, "deep"),
        tree::MAX_DEPTH - 2,
    );
    b.apply(&doc).unwrap();

    let frag = doc.get_or_insert_xml_fragment("deep");
    let (client, clock) = {
        let txn = doc.transact();
        let mut node = refs::xml_out(frag.get(&txn, 0).expect("child"));
        loop {
            let Out::YXmlFragment(f) = &node else {
                panic!("not a fragment");
            };
            match f.get(&txn, 0) {
                Some(child) => node = refs::xml_out(child),
                None => break,
            }
        }

        // The whole tree still encodes: MAX_DEPTH levels is the limit,
        // not past it.
        let mut enc = Encoder::new();
        enc.out(&Out::YXmlFragment(frag.clone()), &txn).unwrap();

        nested_id(&node)
    };

    let mut b = Batch::new();
    nested(b.by_ref(write::XML_PUSH, client, clock), 8);
    b.apply(&doc).unwrap();

    let txn = doc.transact();
    let mut enc = Encoder::new();
    let err = enc.out(&Out::YXmlFragment(frag.clone()), &txn).unwrap_err();
    assert_eq!(err.code, INVALID_ARGUMENT);
    assert!(err.message.contains("deeper"), "{}", err.message);

    // The deepest node's own subtree is shallow and still reads.
    let mut enc = Encoder::new();
    let deepest = refs::lookup(&txn, client, clock).unwrap();
    enc.out(&refs::branch_out(deepest), &txn).unwrap();
}

#[test]
fn a_root_reads_only_under_its_own_kind() {
    let doc = new_doc(1);
    let map = doc.get_or_insert_map("document");
    let branch = refs::branch_of(&map);

    assert!(crate::root_out("document", branch, write::ROOT_MAP).is_ok());

    let err = crate::root_out("document", branch, write::ROOT_TEXT).unwrap_err();
    assert_eq!(err.code, INVALID_ARGUMENT);
    assert!(
        err.message.contains("YMap") && err.message.contains("YText"),
        "{}",
        err.message
    );

    // A root learned from a peer's update has no kind of its own until
    // something is written through it, and reads under whichever kind
    // is asked - as yjs reads a root it has only seen as an abstract
    // type.
    let mut b = Batch::new();
    let enc = b.root(write::MAP_SET, write::ROOT_MAP, "document");
    enc.str("k");
    string(enc, "v");
    b.apply(&doc).unwrap();

    let peer = new_doc(2);
    {
        let mut txn = peer.transact_mut();
        txn.apply_update(yrs::Update::decode_v1(&state(&doc)).unwrap())
            .unwrap();
    }

    let txn = peer.transact();
    let learned = yrs::BranchID::get_root(&txn, "document").expect("the root arrived");
    assert_eq!(*learned.type_ref(), yrs::types::TypeRef::Undefined);
    assert!(crate::root_out("document", learned, write::ROOT_MAP).is_ok());
    assert!(crate::root_out("document", learned, write::ROOT_TEXT).is_ok());
}
