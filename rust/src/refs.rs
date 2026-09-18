//! Nested types by identity.
//!
//! Every shared type in an export carries a ref: the Yjs ID of the item
//! that holds it. A ref is how a write names a nested type and how
//! `export_ref` reads one, and it stays valid while the item lives,
//! whatever peers insert or delete around it. yrs resolves an ID back
//! to its branch with `BranchID::get_nested`; the deleted check is this
//! crate's, because `get_nested` still answers for a deleted item until
//! the transaction that deleted it has been garbage-collected.

use yrs::branch::BranchPtr;
use yrs::types::TypeRef;
use yrs::{
    ArrayRef, BranchID, ClientID, MapRef, Out, ReadTxn, TextRef, XmlElementRef, XmlFragmentRef,
    XmlTextRef, ID,
};

use crate::error::{fail, Failure, STALE_REF};

/// Resolves a ref to the branch it names. `STALE_REF` when the document
/// holds no such item, the item is not a shared type, or it has been
/// deleted.
pub fn lookup<T: ReadTxn>(txn: &T, client: u64, clock: u32) -> Result<BranchPtr, Failure> {
    let id = ID::new(ClientID::new(client), clock);

    let branch = BranchID::get_nested(txn, &id).ok_or_else(|| {
        fail(
            STALE_REF,
            format!("ref ({client}, {clock}) names no shared type in the document"),
        )
    })?;

    if branch.is_deleted() {
        return Err(fail(
            STALE_REF,
            format!("ref ({client}, {clock}) names a deleted shared type"),
        ));
    }

    Ok(branch)
}

/// The `Out` a branch is read as. The same dispatch yrs performs when it
/// hands out a nested type from a container, made explicit so a branch
/// found by ref can be encoded through the one tree encoder.
pub fn branch_out(branch: BranchPtr) -> Out {
    match branch.type_ref() {
        TypeRef::Array => Out::YArray(ArrayRef::from(branch)),
        TypeRef::Map => Out::YMap(MapRef::from(branch)),
        TypeRef::Text => Out::YText(TextRef::from(branch)),
        TypeRef::XmlElement(_) => Out::YXmlElement(XmlElementRef::from(branch)),
        TypeRef::XmlFragment => Out::YXmlFragment(XmlFragmentRef::from(branch)),
        TypeRef::XmlText => Out::YXmlText(XmlTextRef::from(branch)),
        TypeRef::SubDoc => match branch.as_subdoc() {
            Some(doc) => Out::YDoc(doc),
            None => Out::UndefinedRef(branch),
        },
        #[cfg(feature = "weak")]
        TypeRef::WeakLink(_) => Out::YWeakLink(yrs::WeakRef::from(branch)),
        TypeRef::XmlHook | TypeRef::Undefined => Out::UndefinedRef(branch),
    }
}
