//! Linear-memory conventions shared by every export: how Go hands the
//! module bytes and how the module hands bytes back.
//!
//! A buffer crosses the boundary as a (pointer, length) pair packed
//! into one u64 - pointer in the high 32 bits, length in the low 32 -
//! because a wasm export returns a single value. A successful result is
//! never empty, so 0 unambiguously means "no buffer": failure for the
//! result-returning exports, "nothing recorded" for `last_error`.
//!
//! Every allocation the module hands out has alignment 1 and is exactly
//! `len` bytes, so `mem_free(ptr, len)` can reconstruct the layout
//! without a header. The names carry a `mem_` prefix because bare
//! `free` is a libc symbol in the wasi sysroot the module links
//! against, and a second definition is a link-time clash.

use std::alloc::{alloc, dealloc, Layout};

pub fn pack(ptr: u32, len: u32) -> u64 {
    ((ptr as u64) << 32) | len as u64
}

/// Returns a byte slice over caller-owned linear memory. A zero length
/// yields an empty slice regardless of the pointer.
///
/// # Safety
///
/// `ptr`/`len` must describe memory the caller wrote and has not freed.
pub unsafe fn bytes<'a>(ptr: u32, len: u32) -> &'a [u8] {
    if len == 0 {
        return &[];
    }

    std::slice::from_raw_parts(ptr as *const u8, len as usize)
}

/// Gives ownership of a result buffer to the caller.
pub fn leak(v: Vec<u8>) -> u64 {
    if v.is_empty() {
        return 0;
    }

    // into_boxed_slice shrinks the allocation to exactly len bytes,
    // which is the layout mem_free reconstructs.
    let boxed = v.into_boxed_slice();
    let len = boxed.len() as u32;
    let ptr = Box::into_raw(boxed) as *mut u8 as u32;

    pack(ptr, len)
}

/// Allocates `len` bytes for the caller to write into. Returns 0 for a
/// zero length or when the allocation fails.
#[no_mangle]
pub extern "C" fn mem_alloc(len: u32) -> u32 {
    if len == 0 {
        return 0;
    }

    let Ok(layout) = Layout::from_size_align(len as usize, 1) else {
        return 0;
    };

    // SAFETY: the layout has a non-zero size.
    let p = unsafe { alloc(layout) };

    p as u32
}

/// Frees a buffer obtained from `mem_alloc` or returned by an export.
/// `len` must be the length the buffer was handed out with. A zero
/// pointer or length is a no-op.
#[no_mangle]
pub extern "C" fn mem_free(ptr: u32, len: u32) {
    if ptr == 0 || len == 0 {
        return;
    }

    // SAFETY: every buffer the module hands out is len bytes at
    // alignment 1, which is the layout reconstructed here; the caller
    // promises not to free a buffer twice.
    unsafe {
        dealloc(
            ptr as *mut u8,
            Layout::from_size_align_unchecked(len as usize, 1),
        );
    }
}
