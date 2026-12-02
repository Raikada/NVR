#!/bin/sh
# Refresh the UI bundle embedded in the recorder (internal/web/dist)
# from the Raikada client repository.
#
# The client (Rust core + web shell) lives in its own repository; the
# recorder only carries its built bundle. Usage:
#
#   scripts/embed-client.sh [path-to-raikada-client]
#
# The path defaults to $RAIKADA_CLIENT, then ../raikada-client. The
# client's own toolchain is required (see its README): Rust with the
# wasm32-unknown-unknown target, wasm-bindgen-cli, Node 20+.
#
# Commit the resulting internal/web/dist/ diff; the image build uses
# the committed bundle and does not build any UI itself.
set -eu
here="$(cd "$(dirname "$0")/.." && pwd)"
client="${1:-${RAIKADA_CLIENT:-$here/../raikada-client}}"
[ -x "$client/scripts/build-wasm.sh" ] || { echo "no Raikada client checkout at $client" >&2; exit 1; }
client="$(cd "$client" && pwd)"

(cd "$client" && cargo test -q -p raikada-core && scripts/build-wasm.sh)
(cd "$client/web" && npm ci --no-audit --no-fund && npx tsc --noEmit && npx vite build --sourcemap false)

rm -rf "$here/internal/web/dist"
cp -R "$client/web/dist" "$here/internal/web/dist"
rev="$(git -C "$client" rev-parse --short HEAD 2>/dev/null || echo unknown)"
if [ -n "$(git -C "$client" status --porcelain 2>/dev/null)" ]; then rev="$rev-dirty"; fi
printf '%s\n' "$rev" > "$here/internal/web/dist/CLIENT_REVISION"
echo "Embedded Raikada client $rev into internal/web/dist/."
