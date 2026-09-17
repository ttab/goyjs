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
    const doc = new Y.Doc()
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
