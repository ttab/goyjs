#!/usr/bin/env sh
# Builds yrs.wasm from rust/ and places it at the repository root.
#
# The build runs inside the pinned Rust Docker image so that the same
# commit produces the same bytes on every machine, including the
# release workflow's runner: the compiler is pinned by
# rust/rust-toolchain.toml, the dependency by rust/Cargo.lock, and the
# source path is /w inside the container regardless of where the
# checkout lives. The registry cache and the target directory are
# Docker volumes, not directories in the tree, so nothing root-owned is
# left behind except the module itself.
#
# wasm-opt is deliberately not part of the build. It would shave some
# size off the module at the cost of a second pinned tool in the
# pipeline; opt-level "s", LTO and symbol stripping in Cargo.toml do the
# bulk of the work.
set -eu

root="$(cd "$(dirname "$0")/.." && pwd)"
image="${GOYJS_RUST_IMAGE:-rust:1-bookworm}"
out="$root/yrs.wasm"

docker run --rm \
  -v "$root/rust:/w" \
  -v goyjs-cargo-registry:/usr/local/cargo/registry \
  -v goyjs-cargo-target:/w/target \
  -w /w \
  "$image" \
  sh -c 'rustup target add wasm32-wasip1 \
    && cargo build --release --target wasm32-wasip1 \
    && cp target/wasm32-wasip1/release/goyjs_yrs.wasm /w/yrs.wasm.tmp'

# Copied through the shell rather than moved so the module is owned by
# whoever ran the script, not by the container's root. The previous
# module is removed first: it may be root-owned from an earlier run of
# the container, in which case it can be unlinked but not overwritten.
rm -f "$out"
cat "$root/rust/yrs.wasm.tmp" > "$out"
rm -f "$root/rust/yrs.wasm.tmp"

echo "build-wasm: wrote $out ($(wc -c < "$out") bytes)"
