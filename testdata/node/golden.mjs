// Produces the input updates of testdata/golden/utf16-offsets.json: three
// yjs updates with fixed client IDs whose content is rich text with
// multi-byte characters and a surrogate pair, so the bytes goyjs derives
// from them are sensitive to how the store counts text offsets.
//
// Run it from this directory, where yjs is installed:
//
//     node golden.mjs
//
// It prints {"updates": [...]} on stdout; that array is the fixture's
// "updates" field, and the bytes derived from it are recorded by
// golden_test.go, which says where from.
import * as Y from 'yjs'
import { Buffer } from 'node:buffer'

const b64 = u => Buffer.from(u).toString('base64')

const a = new Y.Doc()
a.clientID = 1001

a.transact(() => {
  const doc = a.getMap('document')
  doc.set('uuid', '9f0b0f4e-0f1a-4f3a-9a1e-000000000001')
  doc.set('title', 'Räksmörgås på Öland')

  const body = a.getText('body')
  body.insert(0, 'Räksmörgås ')
  body.insert(body.length, '★ 🇸🇪 är bäst', { bold: true })

  const collab = new Y.Map()
  doc.set('_collab', collab)

  const lede = new Y.XmlText()
  collab.set('lede', lede)

  const heading = new Y.XmlText()
  lede.insertEmbed(0, heading)
  heading.setAttribute('id', 'b1')
  heading.setAttribute('type', 'core/heading-1')
  heading.insert(0, 'Räksmörgås ')
  heading.insert(heading.length, '★ fet', { bold: true })

  const paragraph = new Y.XmlText()
  lede.insertEmbed(1, paragraph)
  paragraph.setAttribute('id', 'b2')
  paragraph.setAttribute('type', 'core/text')
  paragraph.insert(0, 'Hej 🇸🇪 värld')

  const items = a.getArray('items')
  items.push(['röd', 'grön', 'blå'])
})

const u1 = Y.encodeStateAsUpdate(a)
const sv1 = Y.encodeStateVector(a)

// A second batch on the same document: inserts and a format at offsets
// that fall after non-ASCII characters and after the flag emoji.
a.transact(() => {
  const body = a.getText('body')
  body.insert(body.toString().indexOf('★'), 'och ')
  body.format(0, 3, { italic: true })
  body.delete(body.toString().indexOf('bäst'), 4)

  const lede = a.getMap('document').get('_collab').get('lede')
  const paragraph = lede.toDelta()[1].insert
  paragraph.insert(paragraph.toString().indexOf('värld'), 'stora ')
  paragraph.setAttribute('class', 'block')
})

const u2 = Y.encodeStateAsUpdate(a, sv1)

// A concurrent batch from a second client that saw only the first.
const b = new Y.Doc()
b.clientID = 1002
Y.applyUpdate(b, u1)

b.transact(() => {
  b.getText('body').insert(0, '[B] ')
  b.getMap('document').set('language', 'sv')
  b.getArray('items').insert(1, ['gul'])
})

const u3 = Y.encodeStateAsUpdate(b, sv1)

process.stdout.write(JSON.stringify({ updates: [b64(u1), b64(u2), b64(u3)] }, null, 2) + '\n')
