#!/usr/bin/env bash
# Installs one official Node release from nodejs.org for the CLI release
# (ADR-188): the reproduce job builds its frontend with this Node, not with
# the channel the frontend job uses (actions/setup-node), so one altered
# toolchain cannot build both sides of the comparison. Its trust is the Go
# channel's (scripts/ci/fetch-go.sh): the digest the distributor publishes,
# read over TLS from the distributor's own site — no signature is checked.
#
# Usage:
#   fetch-node.sh VERSION DEST
# downloads node-v<VERSION>-linux-x64.tar.xz from
# https://nodejs.org/dist/v<VERSION>/, requires its sha256 to be the one
# that release's SHASUMS256.txt lists for that file (exactly one line), and
# unpacks it into DEST, which must not exist: the Node root is DEST/node,
# holding bin/node and bin/corepack.
set -euo pipefail

fail() {
	printf 'fetch-node: %s\n' "$1" >&2
	exit 1
}

version_re='^[0-9]+\.[0-9]+\.[0-9]+$'
hash_re='^[0-9a-f]{64}$'

[ "$#" -eq 2 ] || fail "usage: fetch-node.sh VERSION DEST"
version="$1"
dest="$2"
[[ $version =~ $version_re ]] || fail "VERSION is \"$version\", want X.Y.Z"
[ ! -e "$dest" ] || fail "$dest already exists: it holds only the Node this script unpacks"

dir="node-v${version}-linux-x64"
file="${dir}.tar.xz"
base="https://nodejs.org/dist/v${version}"
work="$(mktemp -d)"
curl -fsSL --retry 3 -o "$work/SHASUMS256.txt" "$base/SHASUMS256.txt"
lines="$(awk -v f="$file" 'NF == 2 && $2 == f { print $1 }' "$work/SHASUMS256.txt")" || fail "reading SHASUMS256.txt failed"
count="$(printf '%s' "$lines" | grep -c '' || true)"
[ "$count" = "1" ] || fail "SHASUMS256.txt of v$version lists $count lines for $file, want exactly one"
want="$lines"
[[ $want =~ $hash_re ]] || fail "SHASUMS256.txt lists \"$want\" for $file, no sha256"
curl -fsSL --retry 3 -o "$work/$file" "$base/$file"
have="$(sha256sum "$work/$file" | awk '{print $1}')" || fail "hashing $file failed"
[ "$have" = "$want" ] || fail "$file hashes to $have, nodejs.org publishes $want"
mkdir -p "$dest"
tar -xJf "$work/$file" -C "$dest"
[ -d "$dest/$dir" ] || fail "$file unpacked no $dir"
for tool in node corepack; do
	[ -x "$dest/$dir/bin/$tool" ] || fail "$file unpacked no executable $dir/bin/$tool"
done
mv "$dest/$dir" "$dest/node"
printf 'fetch-node: %s (%s) in %s/node\n' "$file" "$have" "$dest"
