package goyjs

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// nodeHelper is a long-running yjs subprocess driven over newline-
// delimited JSON. Tests share a single instance (booted by TestMain)
// and each test calls newDoc to get its own document handle.
type nodeHelper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner

	mu      sync.Mutex
	nextID  atomic.Int64
	pending map[int64]chan helperReply
	stopped chan struct{}
}

type helperReply struct {
	raw map[string]any
	err error
}

var helper *nodeHelper

// startHelper spawns the Node helper from testdata/node/. The helper
// module imports yjs from node_modules in the same directory, so it
// requires `make node-deps` to have run.
func startHelper() (*nodeHelper, error) {
	cwd, err := filepath.Abs("testdata/node")
	if err != nil {
		return nil, fmt.Errorf("locate testdata/node: %w", err)
	}

	if _, err := os.Stat(filepath.Join(cwd, "node_modules")); err != nil {
		return nil, fmt.Errorf("testdata/node/node_modules missing; run `make node-deps`: %w", err)
	}

	cmd := exec.Command("node", "helper.mjs")
	cmd.Dir = cwd
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start node helper: %w", err)
	}

	scanner := bufio.NewScanner(stdout)
	// yjs updates can be reasonably large; raise the line buffer.
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	h := &nodeHelper{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  scanner,
		pending: make(map[int64]chan helperReply),
		stopped: make(chan struct{}),
	}
	go h.readLoop()

	return h, nil
}

func (h *nodeHelper) readLoop() {
	defer close(h.stopped)

	for h.stdout.Scan() {
		line := h.stdout.Bytes()
		if len(line) == 0 {
			continue
		}

		var msg map[string]any
		if err := json.Unmarshal(line, &msg); err != nil {
			fmt.Fprintf(os.Stderr, "helper: bad reply: %v: %s\n", err, line)

			continue
		}

		idF, _ := msg["id"].(float64)
		id := int64(idF)

		h.mu.Lock()
		ch, ok := h.pending[id]
		delete(h.pending, id)
		h.mu.Unlock()

		if !ok {
			fmt.Fprintf(os.Stderr, "helper: orphan reply: %s\n", line)

			continue
		}

		ch <- helperReply{raw: msg}
	}

	if err := h.stdout.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "helper: stdout closed: %v\n", err)
	}
}

func (h *nodeHelper) stop() {
	_ = h.stdin.Close()
	<-h.stopped
	_ = h.cmd.Wait()
}

// call sends a command and awaits the reply. Returns the entire reply
// map (caller decodes the fields it cares about) or an error if the
// helper signaled ok=false.
func (h *nodeHelper) call(t *testing.T, cmd string, args map[string]any) map[string]any {
	t.Helper()

	id := h.nextID.Add(1)

	msg := map[string]any{"id": id, "cmd": cmd}
	for k, v := range args {
		msg[k] = v
	}

	payload, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("helper: marshal %s: %v", cmd, err)
	}

	payload = append(payload, '\n')
	ch := make(chan helperReply, 1)

	h.mu.Lock()
	h.pending[id] = ch
	h.mu.Unlock()

	if _, err := h.stdin.Write(payload); err != nil {
		t.Fatalf("helper: write %s: %v", cmd, err)
	}

	reply := <-ch
	if reply.err != nil {
		t.Fatalf("helper: %s: %v", cmd, reply.err)
	}

	if ok, _ := reply.raw["ok"].(bool); !ok {
		t.Fatalf("helper: %s: %v", cmd, reply.raw["error"])
	}

	return reply.raw
}

func (h *nodeHelper) newDoc(t *testing.T, clientID uint64) int {
	t.Helper()

	return h.newDocWithGC(t, clientID, true)
}

// newDocWithGC creates a document with yjs's garbage collection on or
// off. With it off, deleted content stays in the store as items
// instead of becoming GC structs, which is what decides whether a
// position anchored in deleted content still names anything.
func (h *nodeHelper) newDocWithGC(t *testing.T, clientID uint64, gc bool) int {
	t.Helper()

	args := map[string]any{}
	if clientID != 0 {
		args["clientId"] = clientID
	}

	if !gc {
		args["gc"] = false
	}

	r := h.call(t, "newDoc", args)
	id, _ := r["docId"].(float64)

	return int(id)
}

func (h *nodeHelper) destroyDoc(t *testing.T, docID int) {
	t.Helper()
	h.call(t, "destroyDoc", map[string]any{"docId": docID})
}

func (h *nodeHelper) applyUpdateV1(t *testing.T, docID int, update []byte) {
	t.Helper()
	h.call(t, "applyUpdateV1", map[string]any{
		"docId":  docID,
		"update": base64.StdEncoding.EncodeToString(update),
	})
}

func (h *nodeHelper) applyUpdateV2(t *testing.T, docID int, update []byte) {
	t.Helper()
	h.call(t, "applyUpdateV2", map[string]any{
		"docId":  docID,
		"update": base64.StdEncoding.EncodeToString(update),
	})
}

func (h *nodeHelper) encodeStateV1(t *testing.T, docID int, sv []byte) []byte {
	t.Helper()

	args := map[string]any{"docId": docID}
	if len(sv) > 0 {
		args["sv"] = base64.StdEncoding.EncodeToString(sv)
	}

	r := h.call(t, "encodeStateV1", args)

	b, err := base64.StdEncoding.DecodeString(r["update"].(string))
	if err != nil {
		t.Fatalf("decode update: %v", err)
	}

	return b
}

func (h *nodeHelper) encodeStateV2(t *testing.T, docID int, sv []byte) []byte {
	t.Helper()

	args := map[string]any{"docId": docID}
	if len(sv) > 0 {
		args["sv"] = base64.StdEncoding.EncodeToString(sv)
	}

	r := h.call(t, "encodeStateV2", args)

	b, err := base64.StdEncoding.DecodeString(r["update"].(string))
	if err != nil {
		t.Fatalf("decode update: %v", err)
	}

	return b
}

func (h *nodeHelper) stateVectorV1(t *testing.T, docID int) []byte {
	t.Helper()
	r := h.call(t, "stateVectorV1", map[string]any{"docId": docID})

	b, err := base64.StdEncoding.DecodeString(r["sv"].(string))
	if err != nil {
		t.Fatalf("decode sv: %v", err)
	}

	return b
}

func (h *nodeHelper) mapSetString(t *testing.T, docID int, root, key, value string) {
	t.Helper()
	h.call(t, "mapSetString", map[string]any{
		"docId": docID, "root": root, "key": key, "value": value,
	})
}

func (h *nodeHelper) mapSetJSON(t *testing.T, docID int, root, key string, value any) {
	t.Helper()
	h.call(t, "mapSetJSON", map[string]any{
		"docId": docID, "root": root, "key": key, "value": value,
	})
}

func (h *nodeHelper) arrayPushString(t *testing.T, docID int, root, value string) {
	t.Helper()
	h.call(t, "arrayPushString", map[string]any{
		"docId": docID, "root": root, "value": value,
	})
}

func (h *nodeHelper) arrayPushJSON(t *testing.T, docID int, root string, value any) {
	t.Helper()
	h.call(t, "arrayPushJSON", map[string]any{
		"docId": docID, "root": root, "value": value,
	})
}

func (h *nodeHelper) textInsert(t *testing.T, docID int, root string, index int, value string) {
	t.Helper()
	h.call(t, "textInsert", map[string]any{
		"docId": docID, "root": root, "index": index, "value": value,
	})
}

func (h *nodeHelper) mapSetText(t *testing.T, docID int, root, key, value string) {
	t.Helper()
	h.call(t, "mapSetText", map[string]any{
		"docId": docID, "root": root, "key": key, "value": value,
	})
}

func (h *nodeHelper) snapshotMap(t *testing.T, docID int, root string) map[string]any {
	t.Helper()
	r := h.call(t, "snapshotMap", map[string]any{"docId": docID, "root": root})
	v, _ := r["value"].(map[string]any)

	return v
}

func (h *nodeHelper) snapshotArray(t *testing.T, docID int, root string) []any {
	t.Helper()
	r := h.call(t, "snapshotArray", map[string]any{"docId": docID, "root": root})
	v, _ := r["value"].([]any)

	return v
}

// --- Awareness ---

type nodeAwareness struct {
	id       int
	clientID uint64
}

func (h *nodeHelper) awarenessNew(t *testing.T, clientID uint64) nodeAwareness {
	t.Helper()

	args := map[string]any{}
	if clientID != 0 {
		args["clientId"] = clientID
	}

	r := h.call(t, "awarenessNew", args)
	awF, _ := r["awId"].(float64)
	cidF, _ := r["clientId"].(float64)

	return nodeAwareness{id: int(awF), clientID: uint64(cidF)}
}

func (h *nodeHelper) awarenessDestroy(t *testing.T, aw nodeAwareness) {
	t.Helper()
	h.call(t, "awarenessDestroy", map[string]any{"awId": aw.id})
}

func (h *nodeHelper) awarenessSetLocalState(t *testing.T, aw nodeAwareness, state any) {
	t.Helper()
	h.call(t, "awarenessSetLocalState", map[string]any{
		"awId":  aw.id,
		"state": state,
	})
}

func (h *nodeHelper) awarenessRemoveStates(t *testing.T, aw nodeAwareness, clientIDs []uint64) {
	t.Helper()

	cids := make([]uint64, len(clientIDs))
	copy(cids, clientIDs)
	h.call(t, "awarenessRemoveStates", map[string]any{
		"awId":      aw.id,
		"clientIds": cids,
	})
}

func (h *nodeHelper) awarenessEncode(t *testing.T, aw nodeAwareness) []byte {
	t.Helper()
	r := h.call(t, "awarenessEncode", map[string]any{"awId": aw.id})

	b, err := base64.StdEncoding.DecodeString(r["update"].(string))
	if err != nil {
		t.Fatalf("decode awareness update: %v", err)
	}

	return b
}

func (h *nodeHelper) awarenessEncodeUpdate(t *testing.T, aw nodeAwareness, clientIDs []uint64) []byte {
	t.Helper()

	cids := make([]uint64, len(clientIDs))
	copy(cids, clientIDs)
	r := h.call(t, "awarenessEncodeUpdate", map[string]any{
		"awId":      aw.id,
		"clientIds": cids,
	})

	b, err := base64.StdEncoding.DecodeString(r["update"].(string))
	if err != nil {
		t.Fatalf("decode awareness update: %v", err)
	}

	return b
}

func (h *nodeHelper) awarenessApplyUpdate(t *testing.T, aw nodeAwareness, update []byte) {
	t.Helper()
	h.call(t, "awarenessApplyUpdate", map[string]any{
		"awId":   aw.id,
		"update": base64.StdEncoding.EncodeToString(update),
	})
}

// awarenessStates returns the Node-side state map keyed by clientID
// as a Go uint64 → JSON-parsed any.
func (h *nodeHelper) awarenessStates(t *testing.T, aw nodeAwareness) map[uint64]any {
	t.Helper()
	r := h.call(t, "awarenessStates", map[string]any{"awId": aw.id})
	raw, _ := r["states"].(map[string]any)

	out := make(map[uint64]any, len(raw))
	for k, v := range raw {
		cid := parseUint64(t, k)
		out[cid] = v
	}

	return out
}

func (h *nodeHelper) awarenessMetaClock(t *testing.T, aw nodeAwareness, clientID uint64) (uint64, bool) {
	t.Helper()
	r := h.call(t, "awarenessMetaClock", map[string]any{
		"awId":     aw.id,
		"clientId": clientID,
	})

	exists, _ := r["exists"].(bool)
	if !exists {
		return 0, false
	}

	clockF, _ := r["clock"].(float64)

	return uint64(clockF), true
}

func parseUint64(t *testing.T, s string) uint64 {
	t.Helper()

	var v uint64
	if _, err := fmt.Sscan(s, &v); err != nil {
		t.Fatalf("parse uint64 %q: %v", s, err)
	}

	return v
}

func (h *nodeHelper) snapshotText(t *testing.T, docID int, root string) string {
	t.Helper()
	r := h.call(t, "snapshotText", map[string]any{"docId": docID, "root": root})
	v, _ := r["value"].(string)

	return v
}

// jsonEqual compares two JSON-decoded values structurally. It is a thin
// wrapper around encoding/json so that maps with different key order
// still compare equal.
func jsonEqual(a, b any) bool {
	ab, _ := json.Marshal(a)

	bb, _ := json.Marshal(b)
	if string(ab) == string(bb) {
		return true
	}
	// Re-decode both sides and compare canonicalized form to be robust
	// against key ordering inside nested maps.
	var av, bv any

	_ = json.Unmarshal(ab, &av)
	_ = json.Unmarshal(bb, &bv)
	ab2, _ := json.Marshal(av)
	bb2, _ := json.Marshal(bv)

	return string(ab2) == string(bb2)
}

// --- Rich types ---

// xmlTextSpec describes a Y.XmlText for the helper's xmlTextSet: node
// attributes and a delta of ops, each {"insert": string | {"xmltext":
// spec} | {"embed": json}, "attributes": {...}}. It is also the shape
// xmlTextSnapshot returns, plus "length".
type xmlTextSpec = map[string]any

func (h *nodeHelper) xmlTextSet(t *testing.T, docID int, root, key string, spec xmlTextSpec) {
	t.Helper()
	h.call(t, "xmlTextSet", map[string]any{
		"docId": docID, "root": root, "key": key, "spec": spec,
	})
}

func (h *nodeHelper) xmlTextSnapshot(t *testing.T, docID int, root, key string) map[string]any {
	t.Helper()
	r := h.call(t, "xmlTextSnapshot", map[string]any{"docId": docID, "root": root, "key": key})
	v, _ := r["value"].(map[string]any)

	return v
}

func (h *nodeHelper) xmlTextString(t *testing.T, docID int, root, key string) string {
	t.Helper()
	r := h.call(t, "xmlTextString", map[string]any{"docId": docID, "root": root, "key": key})
	v, _ := r["value"].(string)

	return v
}

// xmlTextInsert inserts plain text at a UTF-16 index into the
// Y.XmlText under root.key, or, when block is non-negative, into the
// embedded Y.XmlText at that delta op of it.
func (h *nodeHelper) xmlTextInsert(t *testing.T, docID int, root, key string, block, index int, value string) {
	t.Helper()

	args := map[string]any{
		"docId": docID, "root": root, "key": key, "index": index, "value": value,
	}
	if block >= 0 {
		args["block"] = block
	}

	h.call(t, "xmlTextInsert", args)
}

func (h *nodeHelper) xmlTextDelete(t *testing.T, docID int, root, key string, index, length int) {
	t.Helper()
	h.call(t, "xmlTextDelete", map[string]any{
		"docId": docID, "root": root, "key": key, "index": index, "length": length,
	})
}

// textSet creates a plain Y.Text - not a Y.XmlText - under root.key
// and fills it from the spec.
func (h *nodeHelper) textSet(t *testing.T, docID int, root, key string, spec xmlTextSpec) {
	t.Helper()
	h.call(t, "textSet", map[string]any{
		"docId": docID, "root": root, "key": key, "spec": spec,
	})
}

// yjsIndex is what yjs answers about an offset: the index of a needle
// in a text, the text's length and the needle's, every number counted
// by yjs itself.
type yjsIndex struct {
	index        int
	textLength   int
	needleLength int
}

// xmlTextIndexOf asks yjs where a needle sits in the text at, so the
// Go side can write at an index it did not compute.
func (h *nodeHelper) xmlTextIndexOf(t *testing.T, docID int, at textAt, needle string) yjsIndex {
	t.Helper()

	msg := map[string]any{
		"docId": docID, "root": at.root, "key": at.key, "needle": needle,
	}
	if at.block >= 0 {
		msg["block"] = at.block
	}

	r := h.call(t, "xmlTextIndexOf", msg)

	index, _ := r["index"].(float64)
	textLength, _ := r["textLength"].(float64)
	needleLength, _ := r["needleLength"].(float64)

	if index < 0 {
		t.Fatalf("yjs does not find %q in %s.%s", needle, at.root, at.key)
	}

	return yjsIndex{
		index:        int(index),
		textLength:   int(textLength),
		needleLength: int(needleLength),
	}
}

// arrayPushRich appends rich values to the root Y.Array from child
// specs, each {"text": xmlTextSpec}, {"ytext": xmlTextSpec} or
// {"elem": {"tag", "attrs", "children"}}.
func (h *nodeHelper) arrayPushRich(t *testing.T, docID int, root string, children []any) {
	t.Helper()
	h.call(t, "arrayPushRich", map[string]any{
		"docId": docID, "root": root, "children": children,
	})
}

func (h *nodeHelper) arrayRichSnapshot(t *testing.T, docID int, root string) []any {
	t.Helper()
	r := h.call(t, "arrayRichSnapshot", map[string]any{"docId": docID, "root": root})
	v, _ := r["value"].([]any)

	return v
}

func (h *nodeHelper) textSnapshot(t *testing.T, docID int, root string) map[string]any {
	t.Helper()
	r := h.call(t, "textSnapshot", map[string]any{"docId": docID, "root": root})
	v, _ := r["value"].(map[string]any)

	return v
}

// xmlFragmentSet fills the root Y.XmlFragment from child specs, each
// {"elem": {"tag", "attrs", "children"}} or {"text": xmlTextSpec}.
func (h *nodeHelper) xmlFragmentSet(t *testing.T, docID int, root string, children []any) {
	t.Helper()
	h.call(t, "xmlFragmentSet", map[string]any{"docId": docID, "root": root, "children": children})
}

func (h *nodeHelper) xmlFragmentSnapshot(t *testing.T, docID int, root string) []any {
	t.Helper()
	r := h.call(t, "xmlFragmentSnapshot", map[string]any{"docId": docID, "root": root})
	v, _ := r["value"].([]any)

	return v
}

// textAt names a text for the helper's commands: the Y.Text or
// Y.XmlText under root.key, the root Y.Text named root when key is
// empty, or the embedded Y.XmlText at delta op block of the former
// when block is non-negative.
type textAt struct {
	root, key string
	block     int
}

// xmlTextWrite performs one native yjs write on the Y.XmlText at. op
// names the yjs method; args are its arguments as the helper's
// xmlTextWrite reads them.
func (h *nodeHelper) xmlTextWrite(t *testing.T, docID int, at textAt, op string, args map[string]any) {
	t.Helper()

	msg := map[string]any{"docId": docID, "root": at.root, "key": at.key, "op": op}
	if at.block >= 0 {
		msg["block"] = at.block
	}

	for k, v := range args {
		msg[k] = v
	}

	h.call(t, "xmlTextWrite", msg)
}

// fragmentAt names a Y.XmlFragment or Y.XmlElement for the helper's
// write commands: the root fragment, or the element reached by
// descending path from it.
type fragmentAt struct {
	root string
	path []int
}

// xmlFragmentWrite performs one native yjs write on the node at.
func (h *nodeHelper) xmlFragmentWrite(t *testing.T, docID int, at fragmentAt, op string, args map[string]any) {
	t.Helper()

	msg := map[string]any{"docId": docID, "root": at.root, "op": op, "path": at.path}
	for k, v := range args {
		msg[k] = v
	}

	h.call(t, "xmlFragmentWrite", msg)
}

// --- Positions ---

// positionAt names the shared type a position command addresses: the
// Y.Text or Y.XmlText under root.key, the root named root read as
// kind ("text", "array" or "xmlfragment", defaulting to text when
// empty), or the Y.XmlText embedded at delta op block of either when
// block is non-negative.
type positionAt struct {
	root, key, kind string
	block           int
}

func (at positionAt) args() map[string]any {
	msg := map[string]any{"root": at.root, "key": at.key}
	if at.kind != "" {
		msg["kind"] = at.kind
	}

	if at.block >= 0 {
		msg["block"] = at.block
	}

	return msg
}

// yjsPosition is a position in the two forms yjs encodes it in - the
// bytes of encodeRelativePosition and the exact JSON.stringify of
// relativePositionToJSON - plus the JSON.stringify of the
// RelativePosition itself, which is the spelling that reaches the
// wire when an application carries a position in its awareness state.
type yjsPosition struct {
	binary   []byte
	json     string
	instance string
}

// posForm is one of those two forms on its way to the helper, which
// reads whichever field is set.
type posForm struct {
	field string
	value string
}

func binaryForm(b []byte) posForm {
	return posForm{"binary", base64.StdEncoding.EncodeToString(b)}
}

func jsonForm(b []byte) posForm {
	return posForm{"json", string(b)}
}

func (f posForm) args() map[string]any {
	return map[string]any{f.field: f.value}
}

// yjsResolved is what yjs makes of a position against a document:
// createAbsolutePositionFromRelativePosition's answer, with the type
// it landed in named.
type yjsResolved struct {
	// found is false when yjs answered null, which is its single
	// answer for content the document has not received and for an
	// anchor whose struct has been garbage-collected.
	found bool
	// index is the offset, in the units of the type: UTF-16 code
	// units for a text, elements for an array, children for an XML
	// node.
	index int
	assoc int
	// root is the key the type is stored under in doc.share, empty
	// for a nested type.
	root string
	// deletedType reports that the position resolved into a type that
	// has itself been deleted, which yjs answers as offset 0 in it.
	deletedType bool
	// length is the type's own length, absent for a type that has
	// none; sameAsTarget reports that the type yjs landed in is the
	// one the command addressed, and is false when it addressed none.
	length       int
	sameAsTarget bool
}

func (h *nodeHelper) positionCreate(t *testing.T, docID int, at positionAt, index int, assoc Assoc) yjsPosition {
	t.Helper()

	msg := at.args()
	msg["docId"] = docID
	msg["index"] = index
	msg["assoc"] = int(assoc)

	return decodePositionForms(t, h.call(t, "positionCreate", msg))
}

// positionConvert returns both forms of a position yjs read from the
// form given, which is how a form produced in Go is held to yjs's
// reading of it.
func (h *nodeHelper) positionConvert(t *testing.T, f posForm) yjsPosition {
	t.Helper()

	return decodePositionForms(t, h.call(t, "positionConvert", f.args()))
}

func decodePositionForms(t *testing.T, r map[string]any) yjsPosition {
	t.Helper()

	s, _ := r["binary"].(string)

	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decode position bytes: %v", err)
	}

	js, _ := r["json"].(string)
	instance, _ := r["instance"].(string)

	return yjsPosition{binary: b, json: js, instance: instance}
}

// positionResolve resolves a position against the helper's document.
// at names the type the answer is compared against for sameAsTarget
// and may be the zero positionAt with a negative block, which asks
// for no comparison.
func (h *nodeHelper) positionResolve(t *testing.T, docID int, at positionAt, f posForm) yjsResolved {
	t.Helper()

	msg := map[string]any{"docId": docID}
	if at.root != "" {
		msg = at.args()
		msg["docId"] = docID
	}

	for k, v := range f.args() {
		msg[k] = v
	}

	r := h.call(t, "positionResolve", msg)
	if found, _ := r["found"].(bool); !found {
		return yjsResolved{}
	}

	index, _ := r["index"].(float64)
	assoc, _ := r["assoc"].(float64)
	length, _ := r["length"].(float64)
	root, _ := r["root"].(string)
	deleted, _ := r["deletedType"].(bool)
	same, _ := r["sameAsTarget"].(bool)

	return yjsResolved{
		found:        true,
		index:        int(index),
		assoc:        int(assoc),
		root:         root,
		deletedType:  deleted,
		length:       int(length),
		sameAsTarget: same,
	}
}
