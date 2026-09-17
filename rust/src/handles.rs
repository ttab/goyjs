//! The document handle table.
//!
//! Handles are small non-zero integers indexing a table of live
//! documents; 0 is never a handle. Slots are reused after
//! `doc_destroy`, so a handle held past destruction may alias a newer
//! document - the Go binding owns exactly one handle per `Doc` and
//! drops it in `Close`, which is what keeps that from happening.
//!
//! The table is thread-local because a wasm instance is single-threaded
//! and `RefCell` is enough; nothing in the module runs concurrently.

use std::cell::RefCell;

use yrs::Doc;

use crate::error::{fail, Failure, BAD_HANDLE};

thread_local! {
    static DOCS: RefCell<Vec<Option<Doc>>> = const { RefCell::new(Vec::new()) };
}

/// Stores a document and returns its handle.
pub fn insert(doc: Doc) -> u32 {
    DOCS.with(|docs| {
        let mut docs = docs.borrow_mut();

        if let Some(i) = docs.iter().position(Option::is_none) {
            docs[i] = Some(doc);

            return (i + 1) as u32;
        }

        docs.push(Some(doc));

        docs.len() as u32
    })
}

/// Removes a document from the table, dropping it.
pub fn remove(handle: u32) -> Result<(), Failure> {
    DOCS.with(|docs| {
        let mut docs = docs.borrow_mut();

        match handle
            .checked_sub(1)
            .and_then(|i| docs.get_mut(i as usize))
        {
            Some(slot @ Some(_)) => {
                *slot = None;

                Ok(())
            }
            _ => Err(unknown(handle)),
        }
    })
}

/// Returns the document behind a handle. `Doc` is a cheap `Arc` clone,
/// so the table's borrow is released before any yrs work runs.
pub fn get(handle: u32) -> Result<Doc, Failure> {
    DOCS.with(|docs| {
        docs.borrow()
            .get(handle.checked_sub(1).ok_or_else(|| unknown(handle))? as usize)
            .and_then(Option::clone)
            .ok_or_else(|| unknown(handle))
    })
}

fn unknown(handle: u32) -> Failure {
    fail(BAD_HANDLE, format!("unknown document handle {handle}"))
}
