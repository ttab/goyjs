//! The error path of the ABI.
//!
//! Every document export clears the recorded error on entry and records
//! one on failure. Exports that return a status return the code
//! directly; exports that return a buffer return 0 and leave the code to
//! `last_error_code`. Either way the message is fetched with
//! `last_error`, and for a refused `write_batch` the index of the op
//! that was refused with `last_error_index`. The memory and
//! introspection exports - `mem_alloc`, `mem_free`, `abi_version`,
//! `last_error_code`, `last_error`, `last_error_index` - leave the
//! state alone, so a caller can free a buffer or read the code and then
//! still read the message. See docs/abi.md §"Errors".

use std::cell::RefCell;

use crate::mem::pack;

/// The call succeeded.
pub const OK: i32 = 0;
/// The document handle is not one `doc_new` returned, or has been
/// destroyed.
pub const BAD_HANDLE: i32 = 1;
/// An argument was malformed: a name or key that is not UTF-8, a path
/// or input encoding that does not parse, an input tag that cannot be
/// written, an op applied to a target of the wrong kind.
pub const INVALID_ARGUMENT: i32 = 2;
/// An update or state vector could not be decoded. The message carries
/// the decoder's detail.
pub const DECODE: i32 = 3;
/// The update decoded but could not be integrated into the document.
pub const APPLY: i32 = 4;
/// An allocation failed.
pub const OUT_OF_MEMORY: i32 = 5;
/// A ref names an item the document does not hold, that is not a
/// shared type, or that has been deleted. A normal outcome of
/// concurrent editing: the caller re-reads.
pub const STALE_REF: i32 = 6;
/// An index or length falls outside the target's current length, or a
/// text index falls between the two UTF-16 units of a surrogate pair.
/// The caller's own arithmetic is wrong, or its view is stale.
pub const OUT_OF_RANGE: i32 = 7;
/// A position names an item `(client, clock)` at or beyond the
/// document's state for that client: the document has not received it.
/// The response is to sync and resolve again; distinct from
/// `STALE_REF`, which says the item was there and is gone.
pub const UNSEEN: i32 = 8;

/// The index `last_error_index` reports when a failure is not
/// attributable to one op of a batch.
pub const NO_INDEX: i64 = -1;

/// A failed call: the code the export returns, the message `last_error`
/// hands out, and the index of the op a `write_batch` refused, or
/// `NO_INDEX`.
#[derive(Debug)]
pub struct Failure {
    pub code: i32,
    pub message: String,
    pub index: i64,
}

impl Failure {
    /// Attributes the failure to op `index` of a batch. A failure that
    /// already names an op keeps it: the innermost attribution is the
    /// one made where the op was being read or checked.
    pub fn at(mut self, index: usize) -> Self {
        if self.index == NO_INDEX {
            self.index = i64::try_from(index).unwrap_or(NO_INDEX);
        }

        self
    }
}

pub fn fail(code: i32, message: impl Into<String>) -> Failure {
    Failure {
        code,
        message: message.into(),
        index: NO_INDEX,
    }
}

impl From<yrs::encoding::read::Error> for Failure {
    fn from(e: yrs::encoding::read::Error) -> Self {
        use yrs::encoding::read::Error;

        let code = match e {
            Error::NotEnoughMemory(_) => OUT_OF_MEMORY,
            _ => DECODE,
        };

        fail(code, e.to_string())
    }
}

impl From<yrs::error::UpdateError> for Failure {
    fn from(e: yrs::error::UpdateError) -> Self {
        fail(APPLY, e.to_string())
    }
}

thread_local! {
    static LAST: RefCell<(i32, String, i64)> = const { RefCell::new((OK, String::new(), NO_INDEX)) };
}

/// Forgets the previous call's error. Called on entry to every export
/// so a stale message is never read as this call's.
pub fn clear() {
    LAST.with(|l| {
        let mut l = l.borrow_mut();
        l.0 = OK;
        l.1.clear();
        l.2 = NO_INDEX;
    });
}

pub fn record(f: &Failure) {
    LAST.with(|l| {
        let mut l = l.borrow_mut();
        l.0 = f.code;
        l.1.clear();
        l.1.push_str(&f.message);
        l.2 = f.index;
    });
}

/// Runs a status-returning export body.
pub fn run_status(f: impl FnOnce() -> Result<(), Failure>) -> i32 {
    clear();
    match f() {
        Ok(()) => OK,
        Err(e) => {
            record(&e);
            e.code
        }
    }
}

/// Runs a buffer-returning export body. The buffer is handed to the
/// caller, who frees it with `mem_free`. On failure 0 is returned and
/// the code is available from `last_error_code`.
pub fn run_buffer(f: impl FnOnce() -> Result<Vec<u8>, Failure>) -> u64 {
    clear();
    match f() {
        Ok(buf) => crate::mem::leak(buf),
        Err(e) => {
            record(&e);
            0
        }
    }
}

/// Runs an export body that returns a plain integer, with `zero` as the
/// value that signals failure.
pub fn run_value<T>(zero: T, f: impl FnOnce() -> Result<T, Failure>) -> T {
    clear();
    match f() {
        Ok(v) => v,
        Err(e) => {
            record(&e);
            zero
        }
    }
}

/// The code of the last failed call, or `OK` if the last call
/// succeeded.
#[no_mangle]
pub extern "C" fn last_error_code() -> i32 {
    LAST.with(|l| l.borrow().0)
}

/// The message of the last failed call as a packed (pointer, length)
/// pair, or 0 if the last call succeeded. The bytes are owned by the
/// module and valid until the next document export call; they must not
/// be passed to `mem_free`.
#[no_mangle]
pub extern "C" fn last_error() -> u64 {
    LAST.with(|l| {
        let l = l.borrow();
        if l.1.is_empty() {
            return 0;
        }

        pack(l.1.as_ptr() as u32, l.1.len() as u32)
    })
}

/// The index of the op the last failed `write_batch` refused, or -1
/// when the last call succeeded or its failure is not attributable to
/// one op: a bad handle, a batch that does not parse at the top level,
/// a root name that is not UTF-8.
#[no_mangle]
pub extern "C" fn last_error_index() -> i64 {
    LAST.with(|l| l.borrow().2)
}
