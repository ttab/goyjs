package goyjs

import (
	"context"
	"crypto/rand"
	_ "embed"
	"fmt"
	"math"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// yrsWasm is yrs compiled to wasm32-wasip1 behind the ABI in
// docs/abi.md. It is a committed build artifact produced by the
// yrs.wasm workflow from rust/; the binding is written against exactly
// the exports it carries, and abiVersion is the tripwire for a stale
// module.
//
//go:embed yrs.wasm
var yrsWasm []byte

// abiVersion is the abi_version() this binding is written against.
const abiVersion = 3

// ABI status codes, as docs/abi.md §"Errors" lists them.
const (
	codeOK              = 0
	codeBadHandle       = 1
	codeInvalidArgument = 2
	codeDecode          = 3
	codeApply           = 4
	codeOutOfMemory     = 5
	codeStaleRef        = 6
	codeOutOfRange      = 7
	codeUnseen          = 8
)

// Root kind argument to export: the four kinds yrs can name.
const (
	rootMap     rootKind = 0
	rootArray   rootKind = 1
	rootText    rootKind = 2
	rootXMLFrag rootKind = 3
)

type rootKind uint32

// stackSize is the widest export's parameter count, rounded up. The
// call stack is reused across calls so a replay of many updates does
// not allocate per call.
const stackSize = 16

// stderrTail is how much of the module's stderr is kept for a trap
// report: a panic message and its location fit comfortably.
const stderrTail = 4 << 10

// TrapError reports that the wasm instance behind a Doc trapped: yrs
// panicked, the module ran out of memory, or wazero terminated the
// call. The instance's state is undefined afterwards and the Doc is
// unusable; every later call fails with the same error, and Close is
// the only thing left to do with it.
//
// This is what a yrs panic looks like from Go: the module is built
// with panic = "abort", the abort is a trap, and the trap is an error
// from the call that caused it rather than the end of the process.
type TrapError struct {
	// Op is the export that trapped.
	Op string
	// Stderr is what the module wrote to its stderr, which for a yrs
	// panic is the panic message and its location.
	Stderr string
	// Err is wazero's report of the trap.
	Err error
}

func (e *TrapError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("goyjs: %s trapped: %v: %s", e.Op, e.Err, e.Stderr)
	}

	return fmt.Sprintf("goyjs: %s trapped: %v", e.Op, e.Err)
}

func (e *TrapError) Unwrap() error { return e.Err }

// moduleError is a failure the module reported through the ABI's
// error path for a call other than an update apply, which has
// ApplyError, or a write, which has WriteError. Its causes are
// arguments the module could not read - a root name that is not
// UTF-8 - and, in principle, a handle mismatch, which the binding
// never produces.
type moduleError struct {
	op      string
	code    int
	message string
}

func (e *moduleError) Error() string {
	return fmt.Sprintf("goyjs: %s failed (%s: %s)", e.op, codeName(e.code), e.message)
}

func codeName(code int) string {
	switch code {
	case codeOK:
		return "OK"
	case codeBadHandle:
		return "BAD_HANDLE"
	case codeInvalidArgument:
		return "INVALID_ARGUMENT"
	case codeDecode:
		return "DECODE"
	case codeApply:
		return "APPLY"
	case codeOutOfMemory:
		return "OUT_OF_MEMORY"
	case codeStaleRef:
		return "STALE_REF"
	case codeOutOfRange:
		return "OUT_OF_RANGE"
	case codeUnseen:
		return "UNSEEN"
	default:
		return fmt.Sprintf("code %d", code)
	}
}

// The compiled module is a process-wide singleton: compiling 400 KB of
// wasm is the expensive step, instantiating a compiled module is not.
var (
	moduleOnce sync.Once
	moduleRT   wazero.Runtime
	moduleCode wazero.CompiledModule
	moduleErr  error
)

// exportNames is every export the binding calls. A module missing one
// is refused at load rather than at the first call that needs it.
var exportNames = []string{
	"abi_version", "mem_alloc", "mem_free",
	"doc_new", "doc_destroy", "doc_client_id",
	"apply_v1", "apply_v2",
	"state_vector", "encode_state_v1", "encode_state_v2", "diff_v1", "diff_v2",
	"export", "export_ref", "write_batch",
	"position_at", "position_resolve",
	"last_error_code", "last_error", "last_error_index",
}

// compiledModule compiles the embedded module once and hands out the
// result. Everything it can fail at is a property of the module itself
// - it does not compile, or it is missing an export - so caching the
// failure for the life of the process is honest. Instantiation, which
// allocates and can fail for reasons that pass, is deliberately not
// done here: newInstance does it per document and a failure there is
// retryable.
func compiledModule() (wazero.Runtime, wazero.CompiledModule, error) {
	moduleOnce.Do(func() {
		ctx := context.Background()
		rt := wazero.NewRuntime(ctx)

		code, err := loadModule(ctx, rt)
		if err != nil {
			_ = rt.Close(ctx)
			moduleErr = err

			return
		}

		moduleRT = rt
		moduleCode = code
	})

	return moduleRT, moduleCode, moduleErr
}

func loadModule(ctx context.Context, rt wazero.Runtime) (wazero.CompiledModule, error) {
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return nil, fmt.Errorf("instantiate wasi: %w", err)
	}

	code, err := rt.CompileModule(ctx, yrsWasm)
	if err != nil {
		return nil, fmt.Errorf("compile yrs.wasm: %w", err)
	}

	exports := code.ExportedFunctions()
	for _, name := range exportNames {
		if _, ok := exports[name]; !ok {
			return nil, fmt.Errorf("yrs.wasm does not export %q; the module is stale", name)
		}
	}

	return code, nil
}

func moduleConfig(stderr *tailWriter) wazero.ModuleConfig {
	cfg := wazero.NewModuleConfig().
		// Anonymous, so any number of instances can coexist.
		WithName("").
		// A wasip1 reactor initialises through _initialize rather than
		// _start; wazero skips it when the module does not export one.
		WithStartFunctions("_initialize").
		// wazero's default random source is deterministic, which
		// would hand every Doc the same generated client ID. yrs
		// draws IDs from random_get, so this must be real entropy.
		WithRandSource(rand.Reader).
		WithSysWalltime().
		WithSysNanotime()

	if stderr != nil {
		cfg = cfg.WithStderr(stderr)
	}

	return cfg
}

// instance is one wasm instance holding one document: the module, its
// memory, the exports the binding calls, and the document's handle.
// Calls into it are serialised by the owning Doc's mutex; an instance
// is single-threaded and the exported functions are not
// goroutine-safe.
type instance struct {
	ctx    context.Context
	mod    api.Module
	mem    api.Memory
	stderr *tailWriter
	stack  []uint64
	handle uint32

	// trapped is set by the first call that traps and returned by
	// every call after it. Nothing is read from a trapped instance.
	trapped *TrapError

	abiVer                                                    api.Function
	memAlloc, memFree                                         api.Function
	docNew, docDestroy, docClientID                           api.Function
	applyV1, applyV2                                          api.Function
	stateVector, encodeStateV1, encodeStateV2, diffV1, diffV2 api.Function
	export, exportRef, writeBatch                             api.Function
	posAt, posResolve                                         api.Function
	lastErrorCode, lastError, lastErrorIndex                  api.Function
}

// newInstance instantiates the module and creates its document.
// clientID 0 asks yrs to generate one.
func newInstance(clientID uint64) (*instance, error) {
	rt, code, err := compiledModule()
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	stderr := &tailWriter{limit: stderrTail}

	mod, err := rt.InstantiateModule(ctx, code, moduleConfig(stderr))
	if err != nil {
		return nil, fmt.Errorf("instantiate yrs.wasm: %w", err)
	}

	in := &instance{
		ctx:    ctx,
		mod:    mod,
		mem:    mod.Memory(),
		stderr: stderr,
		stack:  make([]uint64, stackSize),
	}

	in.abiVer = mod.ExportedFunction("abi_version")
	in.memAlloc = mod.ExportedFunction("mem_alloc")
	in.memFree = mod.ExportedFunction("mem_free")
	in.docNew = mod.ExportedFunction("doc_new")
	in.docDestroy = mod.ExportedFunction("doc_destroy")
	in.docClientID = mod.ExportedFunction("doc_client_id")
	in.applyV1 = mod.ExportedFunction("apply_v1")
	in.applyV2 = mod.ExportedFunction("apply_v2")
	in.stateVector = mod.ExportedFunction("state_vector")
	in.encodeStateV1 = mod.ExportedFunction("encode_state_v1")
	in.encodeStateV2 = mod.ExportedFunction("encode_state_v2")
	in.diffV1 = mod.ExportedFunction("diff_v1")
	in.diffV2 = mod.ExportedFunction("diff_v2")
	in.export = mod.ExportedFunction("export")
	in.exportRef = mod.ExportedFunction("export_ref")
	in.writeBatch = mod.ExportedFunction("write_batch")
	in.posAt = mod.ExportedFunction("position_at")
	in.posResolve = mod.ExportedFunction("position_resolve")
	in.lastErrorCode = mod.ExportedFunction("last_error_code")
	in.lastError = mod.ExportedFunction("last_error")
	in.lastErrorIndex = mod.ExportedFunction("last_error_index")

	// Checked before the document exists, so a module that does not
	// speak this ABI fails with a message that says so rather than
	// misreading a tree in the first document that uses it.
	if err := in.checkABI(); err != nil {
		in.close()

		return nil, err
	}

	handle, err := in.call32("doc_new", in.docNew, clientID)
	if err != nil {
		in.close()

		return nil, err
	}

	if handle == 0 {
		err := in.failure("doc_new")
		in.close()

		return nil, err
	}

	in.handle = handle

	return in, nil
}

// checkABI refuses a module whose ABI is not the one this binding
// speaks. One wasm call per document, against an instance that had to
// be created anyway.
func (in *instance) checkABI() error {
	got, err := in.call32("abi_version", in.abiVer)
	if err != nil {
		return err
	}

	if got != abiVersion {
		return fmt.Errorf(
			"yrs.wasm has ABI version %d, this binding needs %d",
			got, abiVersion)
	}

	return nil
}

// close drops the instance. Dropping the instance is what returns its
// linear memory; doc_destroy would only free the document inside a
// memory that is going away anyway.
func (in *instance) close() {
	_ = in.mod.Close(in.ctx)
}

// call invokes an export. Any error from wazero is a trap: the
// instance is marked dead and the TrapError is returned by this and
// every later call.
func (in *instance) call(op string, fn api.Function, params ...uint64) (uint64, error) {
	if in.trapped != nil {
		return 0, in.trapped
	}

	copy(in.stack, params)

	if err := fn.CallWithStack(in.ctx, in.stack); err != nil {
		in.trapped = &TrapError{Op: op, Stderr: in.stderr.String(), Err: err}

		return 0, in.trapped
	}

	return in.stack[0], nil
}

// call32 is call for an export whose result is an i32. wazero leaves
// the high half of the result slot as it was - for a one-parameter
// export, the high bits of that parameter - so the slot must be
// truncated, not compared as a uint64.
func (in *instance) call32(op string, fn api.Function, params ...uint64) (uint32, error) {
	raw, err := in.call(op, fn, params...)

	return uint32(raw), err
}

// status invokes a status-returning export and turns a non-zero code
// into an error carrying the module's message.
func (in *instance) status(op string, fn api.Function, params ...uint64) error {
	code, err := in.call32(op, fn, params...)
	if err != nil {
		return err
	}

	if int32(code) != codeOK {
		return in.failure(op)
	}

	return nil
}

// buffer invokes a buffer-returning export and copies the result out
// of linear memory, freeing the module's copy.
func (in *instance) buffer(op string, fn api.Function, params ...uint64) ([]byte, error) {
	packed, err := in.call(op, fn, params...)
	if err != nil {
		return nil, err
	}

	if packed == 0 {
		return nil, in.failure(op)
	}

	ptr, n := unpack(packed)

	view, ok := in.mem.Read(ptr, n)
	if !ok {
		// The buffer is the module's to hand over and ours to release
		// even when we cannot read it, or a rejected result leaks it
		// for the life of the instance.
		in.free(ptr, n)

		return nil, fmt.Errorf("goyjs: %s returned %d bytes at %#x, outside the module's memory", op, n, ptr)
	}

	out := make([]byte, n)
	copy(out, view)
	in.free(ptr, n)

	// A free that traps leaves the instance dead. The bytes above are
	// already ours and are correct, but reporting success would hand
	// the caller a result from an instance that can no longer be used.
	if in.trapped != nil {
		return nil, in.trapped
	}

	return out, nil
}

// failure reads the error the last document export recorded.
func (in *instance) failure(op string) error {
	code, message, err := in.lastFailure()
	if err != nil {
		return err
	}

	return &moduleError{op: op, code: code, message: message}
}

// writeFailure reads the error a refused write_batch recorded,
// including the index of the op it refused.
func (in *instance) writeFailure() error {
	code, message, err := in.lastFailure()
	if err != nil {
		return err
	}

	index, err := in.call("last_error_index", in.lastErrorIndex)
	if err != nil {
		return err
	}

	return &WriteError{Index: int(int64(index)), Code: code, Message: message}
}

// lastFailure reads the code and message of the last failed export.
func (in *instance) lastFailure() (int, string, error) {
	code, err := in.call32("last_error_code", in.lastErrorCode)
	if err != nil {
		return 0, "", err
	}

	packed, err := in.call("last_error", in.lastError)
	if err != nil {
		return 0, "", err
	}

	var message string

	if packed != 0 {
		ptr, n := unpack(packed)
		// Module-owned; read but never freed.
		if view, ok := in.mem.Read(ptr, n); ok {
			message = string(view)
		}
	}

	return int(int32(code)), message, nil
}

// put copies b into a module buffer and returns its address. The
// caller frees it with free after the call that reads it. An empty
// slice is (0, 0), which every export reads as an empty value.
func (in *instance) put(b []byte) (uint32, uint32, error) {
	if len(b) == 0 {
		return 0, 0, nil
	}

	if len(b) > math.MaxUint32 {
		return 0, 0, fmt.Errorf("goyjs: %d bytes do not fit in a 32-bit buffer", len(b))
	}

	n := uint32(len(b))

	ptr, err := in.call32("mem_alloc", in.memAlloc, uint64(n))
	if err != nil {
		return 0, 0, err
	}

	if ptr == 0 {
		return 0, 0, fmt.Errorf("goyjs: the module could not allocate %d bytes", n)
	}

	if !in.mem.Write(ptr, b) {
		in.free(ptr, n)

		return 0, 0, fmt.Errorf("goyjs: mem_alloc returned %#x, outside the module's memory", ptr)
	}

	return ptr, n, nil
}

func (in *instance) free(ptr, n uint32) {
	if ptr == 0 || n == 0 {
		return
	}

	_, _ = in.call("mem_free", in.memFree, uint64(ptr), uint64(n))
}

// putString is put for a name or key.
func (in *instance) putString(s string) (uint32, uint32, error) {
	return in.put([]byte(s))
}

func unpack(packed uint64) (uint32, uint32) {
	return uint32(packed >> 32), uint32(packed)
}

// tailWriter keeps the first limit bytes written to it and drops the
// rest. It is the module's stderr, which only ever carries a panic
// message.
type tailWriter struct {
	limit int
	buf   []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	if room := w.limit - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}

	return len(p), nil
}

func (w *tailWriter) String() string {
	return string(w.buf)
}
