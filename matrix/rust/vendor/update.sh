#!/bin/sh
# Replace the vendored matrix-mcp files with those of another commit:
#   rust/vendor/update.sh <commit>
# Then update the commit in ../../NOTICE, build and test (make test).
set -eu
rev=${1:?usage: update.sh <commit of github.com/BierDav/matrix-mcp>}
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git clone --quiet https://github.com/BierDav/matrix-mcp.git "$tmp/src"
git -C "$tmp/src" checkout --quiet "$rev"
for f in "$here"/matrix-mcp/src/*.rs; do
	cp "$tmp/src/src/$(basename "$f")" "$f"
done
cp "$tmp/src/LICENSE" "$here/matrix-mcp/LICENSE"
cp "$tmp/src/Cargo.toml" "$here/matrix-mcp/Cargo.toml.upstream"
echo "vendored matrix-mcp $(git -C "$tmp/src" rev-parse HEAD); compare Cargo.toml.upstream with ../Cargo.toml"
