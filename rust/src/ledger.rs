//! The ledger a batch is validated against: what each sequence target
//! holds, advanced op by op as if the ops had applied.
//!
//! A text is a sequence of UTF-16 code units, an array a sequence of
//! elements, an XML node a sequence of children. The ledger keeps one
//! `Sequence` per target the batch addresses, initialised from the
//! document under a read transaction and spliced as the ops insert and
//! remove, so an op is checked against the sequence its predecessors
//! leave rather than against the document alone.
//!
//! For a text the sequence records which units are the high half of a
//! surrogate pair, because that is the one property of a position that
//! a length cannot express and that decides whether an index is
//! usable at all: yjs addresses text in UTF-16 units, a character
//! outside the Basic Multilingual Plane is two of them, and an index
//! between the two is inside a character. yrs rounds such an index to
//! the next character boundary when it splits a block but keeps the
//! caller's count as the block's declared length, so the update it
//! encodes describes a document a yjs peer reconstructs differently
//! from the one yrs holds; the two then diverge for good with no error
//! anywhere. The ledger refuses the index instead, as it refuses one
//! past the end.
//!
//! Each position also records the shared type the document holds
//! there, if any, so a removal can report which nested types it takes
//! out of the document. A later op of the same batch addressing one
//! of them by ref is refused as stale, as it would be had a peer
//! deleted the type before the batch arrived.

use yrs::branch::BranchPtr;
use yrs::types::text::YChange;
use yrs::types::TypeRef;
use yrs::{Any, Array, ArrayRef, Out, ReadTxn, Text, TextRef, XmlFragment, XmlFragmentRef};

use crate::error::{fail, Failure, OUT_OF_RANGE};
use crate::input::DeltaOp;
use crate::refs;

/// One position of a sequence target: a UTF-16 unit of a text, an
/// element of an array, a child of an XML node.
#[derive(Clone, Copy)]
struct Unit {
    /// The unit is the high half of a surrogate pair, so the boundary
    /// after it falls inside a character. Always false outside a text.
    high: bool,
    /// The shared type the document holds at this position: an embed
    /// in a text, an element of an array, a child of an XML node. None
    /// for a text unit, a scalar, or anything the batch itself inserts,
    /// which has no identity until it is integrated.
    branch: Option<BranchPtr>,
}

const SINGLE: Unit = Unit {
    high: false,
    branch: None,
};

fn holding(out: &Out) -> Unit {
    Unit {
        high: false,
        branch: refs::out_branch(out),
    }
}

/// A sequence target as the batch's earlier ops leave it.
#[derive(Default)]
pub struct Sequence {
    units: Vec<Unit>,
}

impl Sequence {
    /// The sequence a branch holds now: the UTF-16 units of a text's
    /// runs with an embed counting one, the elements of an array, the
    /// children of an XML element or fragment.
    pub fn of<T: ReadTxn>(txn: &T, branch: BranchPtr) -> Sequence {
        match branch.type_ref() {
            TypeRef::Text | TypeRef::XmlText => Sequence::of_text(txn, branch),
            TypeRef::Array => Sequence {
                units: ArrayRef::from(branch)
                    .iter(txn)
                    .map(|out| holding(&out))
                    .collect(),
            },
            _ => Sequence {
                units: XmlFragmentRef::from(branch)
                    .children(txn)
                    .map(|child| holding(&refs::xml_out(child)))
                    .collect(),
            },
        }
    }

    /// The UTF-16 units of a branch read as a text, whatever kind yrs
    /// records for it: a root learned from peers' updates and never
    /// written through carries no kind, and is read under the kind the
    /// caller asks for.
    pub fn of_text<T: ReadTxn>(txn: &T, branch: BranchPtr) -> Sequence {
        let mut seq = Sequence::default();
        for diff in TextRef::from(branch).diff(txn, YChange::identity) {
            match &diff.insert {
                Out::Any(Any::String(s)) => seq.units.extend(units_of(s)),
                other => seq.units.push(holding(other)),
            }
        }

        seq
    }

    pub fn len(&self) -> u64 {
        self.units.len() as u64
    }

    /// Whether `index` is a position an op may address, or a position
    /// may resolve to: at most the length, and not between the two
    /// halves of one character.
    pub fn boundary(&self, index: usize) -> bool {
        index == 0 || index > self.units.len() || !self.units[index - 1].high
    }

    /// Checks that `what` may start at `index`.
    fn at(&self, what: &str, index: u64) -> Result<usize, Failure> {
        if index > self.len() {
            return Err(fail(
                OUT_OF_RANGE,
                format!(
                    "{what} at index {index} is past the end of a target of length {}",
                    self.len()
                ),
            ));
        }

        let index = index as usize;
        if !self.boundary(index) {
            return Err(splits_pair(what, index as u64));
        }

        Ok(index)
    }

    /// Checks that `what` may cover `n` units from `index`.
    fn span(&self, what: &str, index: u64, n: u64) -> Result<(usize, usize), Failure> {
        let start = self.at(what, index)?;

        if index + n > self.len() {
            return Err(fail(
                OUT_OF_RANGE,
                format!(
                    "{what} of {n} at index {index} runs past the end of a target of length {}",
                    self.len()
                ),
            ));
        }

        let end = (index + n) as usize;
        if !self.boundary(end) {
            return Err(splits_pair(what, end as u64));
        }

        Ok((start, end))
    }

    /// Records the insertion of `text` at `index`.
    pub fn insert_str(&mut self, what: &str, index: u64, text: &str) -> Result<(), Failure> {
        let at = self.at(what, index)?;
        self.units.splice(at..at, units_of(text));

        Ok(())
    }

    /// Records the insertion of one unit - an embed, an element, a
    /// child - at `index`.
    pub fn insert_one(&mut self, what: &str, index: u64) -> Result<(), Failure> {
        let at = self.at(what, index)?;
        self.units.insert(at, SINGLE);

        Ok(())
    }

    /// Records the insertion of one unit at the end.
    pub fn push_one(&mut self) {
        self.units.push(SINGLE);
    }

    /// Records the removal of `n` units from `index` and returns the
    /// shared types the document holds in that range, which the
    /// removal takes out of the document.
    pub fn remove(&mut self, what: &str, index: u64, n: u64) -> Result<Vec<BranchPtr>, Failure> {
        let (start, end) = self.span(what, index, n)?;

        Ok(self
            .units
            .drain(start..end)
            .filter_map(|u| u.branch)
            .collect())
    }

    /// Checks a range that is formatted and otherwise left alone.
    pub fn format(&self, what: &str, index: u64, n: u64) -> Result<(), Failure> {
        self.span(what, index, n).map(|_| ())
    }

    /// Records a delta as yjs's `applyDelta` would apply it: the cursor
    /// starts at 0 and advances by what an insert adds and what a
    /// retain passes over; a delete removes at the cursor. A retain or
    /// delete that runs past the end, or lands inside a surrogate pair,
    /// is refused: yrs would panic in `remove` and stop short in
    /// `insert_format`, and an index past the end is a stale view the
    /// caller has to re-read. Returns the shared types the deletes take
    /// out of the document.
    pub fn apply_delta(&mut self, ops: &[DeltaOp]) -> Result<Vec<BranchPtr>, Failure> {
        let mut cursor: u64 = 0;
        let mut removed: Vec<BranchPtr> = Vec::new();

        for (i, op) in ops.iter().enumerate() {
            let what = format!("delta op {i}");

            match op {
                DeltaOp::Insert(text, _) => {
                    self.insert_str(&what, cursor, text)?;
                    cursor += utf16_len(text);
                }
                DeltaOp::Embed(_, _) => {
                    self.insert_one(&what, cursor)?;
                    cursor += 1;
                }
                DeltaOp::Retain(n, _) => {
                    let n = u64::from(*n);
                    self.format(&format!("{what} retaining"), cursor, n)?;
                    cursor += n;
                }
                DeltaOp::Delete(n) => {
                    removed.extend(self.remove(&format!("{what} deleting"), cursor, u64::from(*n))?);
                }
            }
        }

        Ok(removed)
    }
}

fn splits_pair(what: &str, index: u64) -> Failure {
    fail(
        OUT_OF_RANGE,
        format!("{what} at index {index} falls inside a surrogate pair"),
    )
}

/// The UTF-16 units of a string, each marked if it is a high
/// surrogate. The string is valid UTF-8, so every pair is complete.
fn units_of(s: &str) -> impl Iterator<Item = Unit> + '_ {
    s.encode_utf16().map(|u| Unit {
        high: (0xD800..=0xDBFF).contains(&u),
        branch: None,
    })
}

/// The length of `s` in UTF-16 code units, which is what every index
/// and length crossing the ABI counts.
pub fn utf16_len(s: &str) -> u64 {
    s.chars().map(|c| c.len_utf16() as u64).sum()
}
