// Conformance test helper. Runs a real yjs Doc and exchanges newline-
// delimited JSON commands with the Go-side test process over stdio.
//
// Each line on stdin is a JSON object {id, cmd, ...}. Each line on stdout
// is a JSON object {id, ok: bool, ...} with a matching id. Errors come
// back as {id, ok: false, error: string}.
//
// Logging goes to stderr exclusively so it never collides with the
// protocol on stdout.

import * as Y from 'yjs'
import * as awarenessProtocol from 'y-protocols/awareness.js'
import readline from 'node:readline'
import { Buffer } from 'node:buffer'

const docs = new Map()
let nextDocId = 1

// Awareness handles are tracked separately so a test can hold an
// Awareness without also tracking a Doc. The shadow Doc is created
// implicitly because y-protocols.Awareness requires one to obtain the
// clientID.
const awarenesses = new Map()
let nextAwId = 1

function fail(id, err) {
  return { id, ok: false, error: String(err && err.stack ? err.stack : err) }
}

function ok(id, extra) {
  return Object.assign({ id, ok: true }, extra || {})
}

function getDoc(docId) {
  const d = docs.get(docId)
  if (!d) throw new Error(`unknown docId ${docId}`)
  return d
}

function decodeBase64(s) {
  if (typeof s !== 'string') throw new Error('expected base64 string')
  return new Uint8Array(Buffer.from(s, 'base64'))
}

function encodeBase64(u) {
  return Buffer.from(u).toString('base64')
}

// Walks a Yjs Map/Array tree into plain JSON-compatible structures. Used
// for state comparison. Yjs nested types become plain objects/arrays so
// that JSON.stringify-based comparison is order-independent for maps and
// order-sensitive for arrays — matching the data semantics.
function snapshot(v) {
  if (v instanceof Y.Map) {
    const out = {}
    for (const [k, vv] of v) out[k] = snapshot(vv)
    return out
  }
  if (v instanceof Y.Array) {
    return v.toArray().map(snapshot)
  }
  if (v instanceof Y.Text) {
    return { __ytext: v.toString() }
  }
  return v
}

const handlers = {
  ping(_msg) {
    return {}
  },

  newDoc(msg) {
    // gc: false keeps deleted content as items rather than replacing
    // it with GC structs, which is what decides whether a position
    // into deleted content still names something.
    const doc = new Y.Doc({ gc: msg.gc !== false })
    if (typeof msg.clientId === 'number') {
      doc.clientID = msg.clientId
    }
    const docId = nextDocId++
    docs.set(docId, doc)
    return { docId, clientId: doc.clientID }
  },

  destroyDoc(msg) {
    const d = getDoc(msg.docId)
    d.destroy()
    docs.delete(msg.docId)
    return {}
  },

  applyUpdateV1(msg) {
    const d = getDoc(msg.docId)
    Y.applyUpdate(d, decodeBase64(msg.update))
    return {}
  },

  applyUpdateV2(msg) {
    const d = getDoc(msg.docId)
    Y.applyUpdateV2(d, decodeBase64(msg.update))
    return {}
  },

  encodeStateV1(msg) {
    const d = getDoc(msg.docId)
    const sv = msg.sv ? decodeBase64(msg.sv) : undefined
    return { update: encodeBase64(Y.encodeStateAsUpdate(d, sv)) }
  },

  encodeStateV2(msg) {
    const d = getDoc(msg.docId)
    const sv = msg.sv ? decodeBase64(msg.sv) : undefined
    return { update: encodeBase64(Y.encodeStateAsUpdateV2(d, sv)) }
  },

  stateVectorV1(msg) {
    const d = getDoc(msg.docId)
    return { sv: encodeBase64(Y.encodeStateVector(d)) }
  },

  // Mutating helpers. The path is a list of (rootName, keyOrIndex, ...).
  // For ergonomics we only support a flat shape today: a single root and
  // a single key/index, which is enough for the conformance scenarios.
  mapSetString(msg) {
    const d = getDoc(msg.docId)
    const root = d.getMap(msg.root)
    root.set(msg.key, String(msg.value))
    return {}
  },

  mapSetJSON(msg) {
    // Recursively materializes msg.value as Y types under msg.root[msg.key].
    const d = getDoc(msg.docId)
    const root = d.getMap(msg.root)
    root.set(msg.key, materialize(msg.value))
    return {}
  },

  arrayPushString(msg) {
    const d = getDoc(msg.docId)
    const root = d.getArray(msg.root)
    root.push([String(msg.value)])
    return {}
  },

  arrayPushJSON(msg) {
    const d = getDoc(msg.docId)
    const root = d.getArray(msg.root)
    root.push([materialize(msg.value)])
    return {}
  },

  textInsert(msg) {
    const d = getDoc(msg.docId)
    const text = d.getText(msg.root)
    text.insert(msg.index | 0, String(msg.value))
    return {}
  },

  // Nests a Y.Text under root map key (a rich type the Go walk can reach).
  mapSetText(msg) {
    const d = getDoc(msg.docId)
    const root = d.getMap(msg.root)
    const text = new Y.Text()
    root.set(msg.key, text)
    text.insert(0, String(msg.value))
    return {}
  },

  // Snapshot helpers: produce a JSON-ready view of named roots.
  snapshotMap(msg) {
    const d = getDoc(msg.docId)
    return { value: snapshot(d.getMap(msg.root)) }
  },

  snapshotArray(msg) {
    const d = getDoc(msg.docId)
    return { value: snapshot(d.getArray(msg.root)) }
  },

  snapshotText(msg) {
    const d = getDoc(msg.docId)
    return { value: d.getText(msg.root).toString() }
  },

  // --- Rich types ---------------------------------------------------------
  //
  // A Y.XmlText is described as {attrs, delta}: attrs are set with
  // setAttribute, and delta is applied op by op - a string insert, an
  // {xmltext: spec} embed built recursively, or an {embed: json}
  // insertEmbed - each with its explicit attributes. The snapshot is the
  // inverse: getAttributes, length and toDelta, with embedded Y.XmlText
  // nodes wrapped as {xmltext: snapshot} and other embeds as {embed:
  // value}, so the Go side can compare its delta against yjs's.

  // Creates a Y.XmlText under root.key and fills it from msg.spec, in
  // one transaction.
  xmlTextSet(msg) {
    const d = getDoc(msg.docId)
    const root = d.getMap(msg.root)
    const text = new Y.XmlText()
    d.transact(() => {
      root.set(msg.key, text)
      buildXmlText(text, msg.spec)
    })
    return {}
  },

  // Creates a Y.Text - not a Y.XmlText - under root.key and fills it
  // from msg.spec, in one transaction. A Y.Text takes node attributes
  // the way a Y.XmlText does, so the spec is the same one.
  textSet(msg) {
    const d = getDoc(msg.docId)
    const root = d.getMap(msg.root)
    const text = new Y.Text()
    d.transact(() => {
      root.set(msg.key, text)
      buildXmlText(text, msg.spec)
    })
    return {}
  },

  xmlTextSnapshot(msg) {
    return { value: snapshotXmlText(xmlTextAt(msg)) }
  },

  // The UTF-16 index of msg.needle in the text, computed by yjs from
  // its own toDelta: a string op contributes String.length and an
  // embed one unit, which is how yjs counts. The Go side takes the
  // number back and uses it verbatim, so an offset unit the two
  // implementations disagree about lands the edit in the wrong place.
  // The needle must fall inside one op; index is -1 when it is not
  // found. textLength is the text's own length and needleLength the
  // needle's, both as yjs counts them.
  xmlTextIndexOf(msg) {
    let text = xmlTextAt(msg)
    if (typeof msg.block === 'number') text = embeddedBlock(text, msg.block)
    const needle = String(msg.needle)
    let index = -1
    let offset = 0
    for (const op of text.toDelta()) {
      if (typeof op.insert !== 'string') {
        offset += 1
        continue
      }
      if (index < 0) {
        const at = op.insert.indexOf(needle)
        if (at >= 0) index = offset + at
      }
      offset += op.insert.length
    }
    return { index, textLength: text.length, needleLength: needle.length }
  },

  xmlTextString(msg) {
    return { value: xmlTextAt(msg).toString() }
  },

  // Inserts plain text into the Y.XmlText under root.key, or into the
  // embedded Y.XmlText at delta op msg.block of it when block is given.
  xmlTextInsert(msg) {
    let text = xmlTextAt(msg)
    if (typeof msg.block === 'number') text = embeddedBlock(text, msg.block)
    text.insert(msg.index | 0, String(msg.value))
    return {}
  },

  xmlTextDelete(msg) {
    xmlTextAt(msg).delete(msg.index | 0, msg.length | 0)
    return {}
  },

  // The root Y.Text in the same snapshot shape as a Y.XmlText.
  textSnapshot(msg) {
    const d = getDoc(msg.docId)
    return { value: snapshotXmlText(d.getText(msg.root)) }
  },

  // Fills the root Y.XmlFragment from a list of child specs, each
  // {elem: {tag, attrs, children}} or {text: xmltext spec}.
  xmlFragmentSet(msg) {
    const d = getDoc(msg.docId)
    const frag = d.getXmlFragment(msg.root)
    d.transact(() => buildXmlChildren(frag, msg.children))
    return {}
  },

  xmlFragmentSnapshot(msg) {
    const d = getDoc(msg.docId)
    return { value: snapshotXmlChildren(d.getXmlFragment(msg.root)) }
  },

  // Pushes rich values onto the root Y.Array from child specs, in one
  // transaction, so the Go side can read a rich value yjs created at
  // an array index.
  arrayPushRich(msg) {
    const d = getDoc(msg.docId)
    const arr = d.getArray(msg.root)
    d.transact(() => {
      for (const spec of msg.children || []) {
        const made = makeXmlChild(spec)
        arr.push([made.node])
        made.fill()
      }
    })
    return {}
  },

  // The root Y.Array in the shape snapshotXmlChildren uses, so an
  // array of rich values compares the same way a fragment's children
  // do.
  arrayRichSnapshot(msg) {
    const d = getDoc(msg.docId)
    return { value: d.getArray(msg.root).toArray().map(snapshotRichItem) }
  },

  // Performs one native yjs write on the Y.XmlText under root.key - or
  // on the embedded Y.XmlText at delta op msg.block of it - so the Go
  // side can hold its own write to what yjs does for the same call.
  // msg.op names the method and the other fields are its arguments,
  // with the attribute name of setAttribute and removeAttribute in
  // "attr". An insert without "attributes" inherits, as
  // insert(index, text) does; an embed is {xmltext: spec} or {embed:
  // json}; applyDelta takes ops in yjs form with embeds wrapped the
  // same way.
  xmlTextWrite(msg) {
    const d = getDoc(msg.docId)
    let text = xmlTextAt(msg)
    if (typeof msg.block === 'number') text = embeddedBlock(text, msg.block)
    d.transact(() => {
      switch (msg.op) {
        case 'insert':
          if (msg.attributes === undefined) text.insert(msg.index | 0, String(msg.value))
          else text.insert(msg.index | 0, String(msg.value), msg.attributes)
          break
        case 'insertEmbed': {
          const [embed, spec] = embedOf(msg.value)
          text.insertEmbed(msg.index | 0, embed, msg.attributes || {})
          if (spec) buildXmlText(embed, spec)
          break
        }
        case 'delete':
          text.delete(msg.index | 0, msg.length | 0)
          break
        case 'format':
          text.format(msg.index | 0, msg.length | 0, msg.attributes || {})
          break
        case 'setAttribute':
          text.setAttribute(msg.attr, msg.value)
          break
        case 'removeAttribute':
          text.removeAttribute(msg.attr)
          break
        case 'applyDelta': {
          const pending = []
          const delta = msg.delta.map(op => {
            if (op.insert === undefined || typeof op.insert === 'string') return op
            const [embed, spec] = embedOf(op.insert)
            if (spec) pending.push([embed, spec])
            return Object.assign({}, op, { insert: embed })
          })
          text.applyDelta(delta)
          for (const [embed, spec] of pending) buildXmlText(embed, spec)
          break
        }
        default:
          throw new Error(`unknown xmlTextWrite op ${msg.op}`)
      }
    })
    return {}
  },

  // Performs one native yjs write on the root Y.XmlFragment, or on the
  // element reached by descending msg.path (child indices) from it:
  // insert child specs at an index, delete a range of children, set or
  // remove an attribute.
  xmlFragmentWrite(msg) {
    const d = getDoc(msg.docId)
    let node = d.getXmlFragment(msg.root)
    for (const i of msg.path || []) {
      node = node.get(i)
      if (!(node instanceof Y.XmlElement)) throw new Error(`child ${i} is not a Y.XmlElement`)
    }
    d.transact(() => {
      switch (msg.op) {
        case 'insert': {
          const made = (msg.children || []).map(makeXmlChild)
          node.insert(msg.index | 0, made.map(m => m.node))
          for (const m of made) m.fill()
          break
        }
        case 'delete':
          node.delete(msg.index | 0, msg.length | 0)
          break
        case 'setAttribute':
          node.setAttribute(msg.attr, msg.value)
          break
        case 'removeAttribute':
          node.removeAttribute(msg.attr)
          break
        default:
          throw new Error(`unknown xmlFragmentWrite op ${msg.op}`)
      }
    })
    return {}
  },

  // --- Relative positions -------------------------------------------------
  //
  // A position command names its shared type the way the text
  // commands do: the Y.Text or Y.XmlText under root.key, the root
  // named root - read as a Y.Text, a Y.Array or a Y.XmlFragment per
  // msg.kind - or the Y.XmlText embedded at delta op msg.block of
  // either. The two forms yjs defines for a position travel as base64
  // for the binary one and as the exact JSON.stringify output for the
  // JSON one, so the Go side compares bytes and strings rather than
  // re-parsed values.

  // createRelativePositionFromTypeIndex at an index, in both forms.
  positionCreate(msg) {
    const rp = Y.createRelativePositionFromTypeIndex(
      positionTypeAt(msg),
      msg.index | 0,
      msg.assoc | 0,
    )
    return positionForms(rp)
  },

  // Both forms of a position read from either form: what yjs makes of
  // what the Go side produced.
  positionConvert(msg) {
    return positionForms(readPosition(msg))
  },

  // createAbsolutePositionFromRelativePosition against the document,
  // with followUndoneDeletions off: nothing here undoes anything, and
  // that is the mode a position shared between peers is resolved in.
  // The answer names the type it landed in - the root's key, whether
  // the type is deleted, and whether it is the type the command
  // addressed - so the Go side can hold the type it resolved into to
  // yjs's and not only the offset.
  positionResolve(msg) {
    const d = getDoc(msg.docId)
    const abs = Y.createAbsolutePositionFromRelativePosition(readPosition(msg), d, false)
    if (abs === null) return { found: false }
    const type = abs.type
    const out = {
      found: true,
      index: abs.index,
      assoc: abs.assoc,
      root: type._item === null ? Y.findRootTypeKey(type) : null,
      deletedType: type._item !== null && type._item.deleted,
    }
    if (typeof type.length === 'number') out.length = type.length
    if (msg.root !== undefined) out.sameAsTarget = type === positionTypeAt(msg)
    return out
  },

  // --- Awareness protocol -------------------------------------------------

  awarenessNew(msg) {
    const doc = new Y.Doc()
    if (typeof msg.clientId === 'number') {
      doc.clientID = msg.clientId
    }
    const aw = new awarenessProtocol.Awareness(doc)
    const awId = nextAwId++
    awarenesses.set(awId, { aw, doc })
    return { awId, clientId: doc.clientID }
  },

  awarenessDestroy(msg) {
    const e = awarenesses.get(msg.awId)
    if (e) {
      e.aw.destroy()
      e.doc.destroy()
      awarenesses.delete(msg.awId)
    }
    return {}
  },

  awarenessSetLocalState(msg) {
    const e = getAw(msg.awId)
    // `msg.state === null` is encoded as JSON null and removes the
    // local state; an undefined `state` also resolves to null.
    e.aw.setLocalState(msg.state ?? null)
    return {}
  },

  awarenessSetLocalStateField(msg) {
    const e = getAw(msg.awId)
    e.aw.setLocalStateField(msg.field, msg.value)
    return {}
  },

  awarenessRemoveStates(msg) {
    const e = getAw(msg.awId)
    awarenessProtocol.removeAwarenessStates(e.aw, msg.clientIds, msg.origin ?? 'remote')
    return {}
  },

  awarenessEncode(msg) {
    const e = getAw(msg.awId)
    const clients = Array.from(e.aw.getStates().keys())
    const update = awarenessProtocol.encodeAwarenessUpdate(e.aw, clients)
    return { update: encodeBase64(update) }
  },

  awarenessEncodeUpdate(msg) {
    const e = getAw(msg.awId)
    const update = awarenessProtocol.encodeAwarenessUpdate(e.aw, msg.clientIds)
    return { update: encodeBase64(update) }
  },

  awarenessApplyUpdate(msg) {
    const e = getAw(msg.awId)
    awarenessProtocol.applyAwarenessUpdate(e.aw, decodeBase64(msg.update), msg.origin ?? 'remote')
    return {}
  },

  awarenessStates(msg) {
    const e = getAw(msg.awId)
    const out = {}
    // Keys are number clientIDs; JSON keys must be strings, so we
    // stringify on the way out. The Go side parses them back.
    for (const [cid, state] of e.aw.getStates()) {
      out[String(cid)] = state
    }
    return { states: out }
  },

  awarenessLocalState(msg) {
    const e = getAw(msg.awId)
    return { state: e.aw.getLocalState() }
  },

  awarenessMetaClock(msg) {
    const e = getAw(msg.awId)
    const meta = e.aw.meta.get(msg.clientId)
    if (meta === undefined) return { exists: false }
    return { exists: true, clock: meta.clock }
  },

  awarenessClientID(msg) {
    const e = getAw(msg.awId)
    return { clientId: e.aw.clientID }
  },
}

function getAw(awId) {
  const e = awarenesses.get(awId)
  if (!e) throw new Error(`unknown awId ${awId}`)
  return e
}

// materialize converts a plain JSON value into nested Yjs types. Objects
// become Y.Map, arrays become Y.Array, primitives are stored verbatim.
function materialize(v) {
  if (Array.isArray(v)) {
    const a = new Y.Array()
    a.push(v.map(materialize))
    return a
  }
  if (v && typeof v === 'object') {
    const m = new Y.Map()
    for (const k of Object.keys(v)) m.set(k, materialize(v[k]))
    return m
  }
  return v
}

// The text a command addresses: the Y.Text or Y.XmlText under
// root.key, or the root Y.Text named root when no key is given. A
// Y.XmlText is a Y.Text, and every text command here works on both.
function xmlTextAt(msg) {
  const d = getDoc(msg.docId)
  if (msg.key === undefined || msg.key === '') return d.getText(msg.root)
  const text = d.getMap(msg.root).get(msg.key)
  if (!(text instanceof Y.Text)) throw new Error(`${msg.root}.${msg.key} is not a Y.Text or Y.XmlText`)
  return text
}

function embeddedBlock(text, block) {
  const embedded = text.toDelta()[block].insert
  if (!(embedded instanceof Y.XmlText)) throw new Error(`op ${block} is not an embedded Y.XmlText`)
  return embedded
}

// An embed argument: {xmltext: spec} is a Y.XmlText to insert and then
// fill from spec, {embed: json} a plain insertEmbed value.
function embedOf(value) {
  if (value && value.xmltext) return [new Y.XmlText(), value.xmltext]
  return [value.embed, null]
}

// The shared type a position command addresses: the Y.Text or
// Y.XmlText under root.key, the root named root read as the kind the
// command asks for, and then the Y.XmlText embedded at delta op block
// of it when block is given.
function positionTypeAt(msg) {
  const d = getDoc(msg.docId)
  let type
  if (msg.key === undefined || msg.key === '') {
    switch (msg.kind || 'text') {
      case 'text': type = d.getText(msg.root); break
      case 'array': type = d.getArray(msg.root); break
      case 'xmlfragment': type = d.getXmlFragment(msg.root); break
      default: throw new Error(`unknown position type kind ${msg.kind}`)
    }
  } else {
    type = d.getMap(msg.root).get(msg.key)
  }
  if (!(type instanceof Y.AbstractType)) throw new Error(`${msg.root}.${msg.key} is not a shared type`)
  if (typeof msg.block === 'number') type = embeddedBlock(type, msg.block)
  return type
}

// A position in the two forms yjs encodes it in, plus the
// JSON.stringify of the RelativePosition itself - the spelling that
// reaches the wire when an application puts a position in its
// awareness state, where the absent anchors are null rather than
// missing.
function positionForms(rp) {
  return {
    binary: encodeBase64(Y.encodeRelativePosition(rp)),
    json: JSON.stringify(Y.relativePositionToJSON(rp)),
    instance: JSON.stringify(rp),
  }
}

// The position a command carries, in whichever of the two forms it
// was sent in.
function readPosition(msg) {
  if (typeof msg.binary === 'string') return Y.decodeRelativePosition(decodeBase64(msg.binary))
  if (typeof msg.json === 'string') return Y.createRelativePositionFromJSON(JSON.parse(msg.json))
  throw new Error('a position command carries neither binary nor json')
}

function buildXmlText(text, spec) {
  for (const [k, v] of Object.entries(spec.attrs || {})) text.setAttribute(k, v)
  let index = 0
  for (const op of spec.delta || []) {
    const attrs = op.attributes || {}
    if (typeof op.insert === 'string') {
      text.insert(index, op.insert, attrs)
      index += op.insert.length
    } else if (op.insert.xmltext) {
      const child = new Y.XmlText()
      text.insertEmbed(index, child, attrs)
      buildXmlText(child, op.insert.xmltext)
      index += 1
    } else {
      text.insertEmbed(index, op.insert.embed, attrs)
      index += 1
    }
  }
}

function snapshotXmlText(text) {
  const delta = text.toDelta().map(op => {
    const out = {}
    if (typeof op.insert === 'string') out.insert = op.insert
    else if (op.insert instanceof Y.XmlText) out.insert = { xmltext: snapshotXmlText(op.insert) }
    else out.insert = { embed: op.insert }
    if (op.attributes && Object.keys(op.attributes).length > 0) out.attributes = op.attributes
    return out
  })
  return { attrs: text.getAttributes(), length: text.length, delta }
}

// A child of a fragment, element or array from its spec - {text:
// xmltext spec}, {ytext: the same spec for a plain Y.Text} or {elem:
// {tag, attrs, children}} - as the node to insert and the fill to run
// once it is integrated.
function makeXmlChild(spec) {
  if (spec.text) {
    const t = new Y.XmlText()
    return { node: t, fill: () => buildXmlText(t, spec.text) }
  }
  if (spec.ytext) {
    const t = new Y.Text()
    return { node: t, fill: () => buildXmlText(t, spec.ytext) }
  }
  const e = new Y.XmlElement(spec.elem.tag)
  return {
    node: e,
    fill: () => {
      for (const [k, v] of Object.entries(spec.elem.attrs || {})) e.setAttribute(k, v)
      buildXmlChildren(e, spec.elem.children)
    },
  }
}

function buildXmlChildren(parent, specs) {
  for (const spec of specs || []) {
    const made = makeXmlChild(spec)
    parent.push([made.node])
    made.fill()
  }
}

// Elements carry their toString() so the Go side can pin RichString
// for KindXMLElem against yjs; a text's rendering is asked for
// separately, because yjs and yrs agree on it only when the text holds
// no embedded nodes.
function snapshotXmlChildren(parent) {
  return parent.toArray().map(snapshotRichItem)
}

// One rich value in the shape the Go side mirrors: a Y.XmlText as
// {text}, a plain Y.Text as {ytext}, a Y.XmlElement as {elem} with
// its rendering, anything else through the plain snapshot.
function snapshotRichItem(v) {
  if (v instanceof Y.XmlText) return { text: snapshotXmlText(v) }
  if (v instanceof Y.Text) return { ytext: snapshotXmlText(v) }
  if (v instanceof Y.XmlElement) {
    return {
      elem: {
        tag: v.nodeName,
        attrs: v.getAttributes(),
        string: v.toString(),
        children: snapshotXmlChildren(v),
      },
    }
  }
  return snapshot(v)
}

const rl = readline.createInterface({ input: process.stdin })
rl.on('line', (line) => {
  if (!line.trim()) return
  let msg
  try {
    msg = JSON.parse(line)
  } catch (err) {
    process.stdout.write(JSON.stringify(fail(null, `bad json: ${err.message}`)) + '\n')
    return
  }
  const handler = handlers[msg.cmd]
  if (!handler) {
    process.stdout.write(JSON.stringify(fail(msg.id, `unknown cmd: ${msg.cmd}`)) + '\n')
    return
  }
  try {
    const result = handler(msg)
    process.stdout.write(JSON.stringify(ok(msg.id, result)) + '\n')
  } catch (err) {
    process.stdout.write(JSON.stringify(fail(msg.id, err)) + '\n')
  }
})

rl.on('close', () => {
  process.exit(0)
})

// On SIGTERM let the readline drain.
process.on('SIGTERM', () => rl.close())
