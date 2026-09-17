//! The key path `export` descends before encoding.
//!
//! ```text
//! path    := varuint count, count × segment
//! segment := 0x00, varuint length, UTF-8 key      (a YMap key)
//!          | 0x01, varuint index                  (a YArray index)
//! ```
//!
//! An empty buffer is the empty path, which exports the root itself.

use crate::error::{fail, Failure, INVALID_ARGUMENT};
use crate::tree::Decoder;

pub enum Segment {
    Key(String),
    Index(u32),
}

const KEY: u8 = 0;
const INDEX: u8 = 1;

pub fn decode(buf: &[u8]) -> Result<Vec<Segment>, Failure> {
    if buf.is_empty() {
        return Ok(Vec::new());
    }

    let mut dec = Decoder::new(buf);
    let n = dec.varuint()?;
    let n = usize::try_from(n)
        .map_err(|_| fail(INVALID_ARGUMENT, "path segment count does not fit"))?;
    let mut segments = Vec::with_capacity(n.min(dec.remaining()));

    for _ in 0..n {
        let seg = match dec.u8()? {
            KEY => Segment::Key(dec.str()?.to_owned()),
            INDEX => {
                let i = dec.varuint()?;
                let i = u32::try_from(i).map_err(|_| {
                    fail(INVALID_ARGUMENT, format!("path index {i} exceeds u32"))
                })?;

                Segment::Index(i)
            }
            other => {
                return Err(fail(
                    INVALID_ARGUMENT,
                    format!("unknown path segment kind {other}"),
                ))
            }
        };

        segments.push(seg);
    }

    if dec.remaining() != 0 {
        return Err(fail(
            INVALID_ARGUMENT,
            format!(
                "path has {} trailing bytes after its segments",
                dec.remaining()
            ),
        ));
    }

    Ok(segments)
}
