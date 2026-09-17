// Package goyjs is a thin Go binding over yffi, the official C-FFI for the
// y-crdt Rust port of Yjs. The scope is bounded by what elephant-collab
// needs: Y.Doc lifecycle, transactions, update apply/encode (v1 and v2),
// state vector and diff computation, and a read-only tree walk over YMap
// and YArray for materializing Y.Doc state into NewsDoc.
//
// The binding does not expose YText, YXmlFragment or other rich Yjs types
// for direct manipulation; clients are responsible for producing updates
// that touch those types and the binding transports them as opaque update
// blobs.
//
// Build prerequisites:
//
//   - A working Rust toolchain (cargo).
//   - The bundled yffi staticlib must be built before `go build` or
//     `go test`. Run `make yffi` (or invoke scripts/build-yffi.sh directly)
//     from the repository root; this produces
//     goyjs/internal/yffi/libgoyjs_yffi.a, which cgo links against.
package goyjs

// #cgo CFLAGS: -I${SRCDIR}/internal/yffi
// #cgo LDFLAGS: -L${SRCDIR}/internal/yffi -lgoyjs_yffi -lm -ldl -lpthread
// #include <stdlib.h>
// #include "libyrs.h"
import "C"
