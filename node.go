package goyjs

// ref is the identity of a shared type: a root, which has none beyond
// its name, or the Yjs ID - client and clock - of the item holding a
// nested type. A ref stays valid while the item lives, whatever peers
// insert or delete around it, which is what makes it the right way to
// address a block a human is editing concurrently: a path such as
// "the embed at offset 412" is invalidated by every keystroke before
// it.
type ref struct {
	nested bool
	client uint64
	clock  uint32
}

// Node is a handle to a rich shared type: a YText, YXmlText,
// YXmlElement or YXmlFragment. A root node comes from Doc.Text or
// Doc.XMLFragment and is addressed by name; a nested node comes from
// Value.Node and is addressed by the ID of the item holding it, so it
// keeps naming the same node while peers edit around it. A Node
// touches nothing until it is read.
type Node struct {
	doc  *Doc
	root rootRef
	ref  ref
}

// Text returns a handle to the root YText with the given name. Reading
// creates nothing: a root the document has never seen reads as an
// empty text and stays absent. A root Y.XmlText or Y.XmlElement, which
// yjs allows and yrs cannot name, is not addressable by root name; it
// is reached through the value that holds it.
func (d *Doc) Text(name string) *Node {
	return &Node{doc: d, root: rootRef{kind: rootText, name: name}}
}

// XMLFragment returns a handle to the root YXmlFragment with the given
// name. See Text.
func (d *Doc) XMLFragment(name string) *Node {
	return &Node{doc: d, root: rootRef{kind: rootXMLFrag, name: name}}
}

// Value reads the node's whole subtree under t: for a text, its delta,
// attributes and rendering; for an XML node, its tag, attributes and
// children, recursively. The Value is a snapshot, as every Value is.
//
// ok is false when a nested node is gone: deleted, or never integrated
// into this document. That is a normal outcome of concurrent editing -
// a peer removed the block, or a lost concurrent create replaced the
// field holding it - and the response is to re-read the parent. A root
// node is never gone; it reads as an empty value of its kind when the
// document has never seen it.
//
// t may be nil, in which case the read goes through the Doc's open
// ReadTxn if there is one, else under a transaction of its own.
func (n *Node) Value(t *ReadTxn) (Value, bool) {
	if !n.ref.nested {
		return n.doc.rootValue(t, n.root.kind, n.root.name), true
	}

	v := n.doc.nodeValue(t, n.ref)

	return v, v.kind != KindUndefined
}

// Run is one op of a read delta: a text run or an embedded value,
// never both, with the format attributes in force over it. It is what
// yjs's toDelta() yields as {insert, attributes}, with the same
// packing: adjacent text with equal attributes is one run and an embed
// is always its own run.
type Run struct {
	// Text is the run's text. Empty for an embed.
	Text string
	// Embed is the embedded value, or nil for a text run. A JSON kind
	// is an insertEmbed; a shared kind - KindXMLText for a block a
	// yjs editor nested in the text, but any shared kind is possible -
	// carries its whole subtree, and Embed.Node() addresses it.
	Embed *Value
	// Attributes are the format attributes over the run: bold, a
	// link, whatever the editor's marks are. The values are always
	// JSON kinds, because yjs stores format attributes as JSON. A run
	// with no formatting has an empty map.
	Attributes map[string]Value
}

// UTF16Len returns the length of s in UTF-16 code units, which is the
// unit every index and length in this package counts, because it is
// the unit yjs counts: a character outside the Basic Multilingual
// Plane, such as an emoji, is two units, and every other character is
// one. It is what String.prototype.length reports for the same text in
// a browser, so an index derived from it lands where an editor would
// put it.
func UTF16Len(s string) int {
	n := 0

	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}

	return n
}
