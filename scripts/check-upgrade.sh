#!/usr/bin/env bash
# Use the actual v0.6 schema, demo generator and HTTP server. Fetch full
# history first. No administrative credentials or runtime sockets are used.
set -euo pipefail
candidate=$(realpath "${1:?supply the path to the candidate binary}")
test -x "$candidate"
old=427230c25197fef3a74613ad9d412c88fb9f73d9
git cat-file -e "$old^{commit}" || { echo "Missing the v0.6 commit. Fetch the v0.6 tag first." >&2; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
git archive "$old" go.mod go.sum cmd/capscope cmd/seed-demo internal | tar -xf - -C "$tmp"
(
    cd "$tmp"
    export CGO_ENABLED=0 GOWORK=off
    go build -mod=readonly -trimpath -tags "sqlite_omit_load_extension fts5" -o "$tmp/seed" ./cmd/seed-demo
    go build -mod=readonly -trimpath -tags "sqlite_omit_load_extension fts5" -o "$tmp/old" ./cmd/capscope
)
python3 tests/integration/upgrade.py "$tmp/seed" "$tmp/old" "$candidate"
