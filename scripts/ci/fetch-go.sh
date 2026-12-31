#!/usr/bin/env bash
# Installs one official Go release from go.dev for the CLI release (ADR-188):
# the reproduce job takes its toolchain from here, not from the channel the
# build legs use (actions/setup-go), so one altered toolchain cannot build
# both sides of the comparison; verify-and-sign and release take the Go their
# probe runs from here too, and put DEST/go/bin on the job's PATH.
#
# Usage:
#   fetch-go.sh VERSION DEST
# downloads go<VERSION>.linux-amd64.tar.gz, requires its sha256 to be the one
# go.dev publishes for that file (https://go.dev/dl/?mode=json&include=all,
# exactly one archive entry), and unpacks it into DEST, which must not exist:
# the Go root is DEST/go.
set -euo pipefail

fail() {
	printf 'fetch-go: %s\n' "$1" >&2
	exit 1
}

version_re='^[0-9]+\.[0-9]+\.[0-9]+$'
hash_re='^[0-9a-f]{64}$'

[ "$#" -eq 2 ] || fail "usage: fetch-go.sh VERSION DEST"
version="$1"
dest="$2"
[[ $version =~ $version_re ]] || fail "VERSION is \"$version\", want X.Y.Z"
[ ! -e "$dest" ] || fail "$dest already exists: it holds only the Go this script unpacks"

file="go${version}.linux-amd64.tar.gz"
work="$(mktemp -d)"
curl -fsSL --retry 3 -o "$work/index.json" "https://go.dev/dl/?mode=json&include=all"
want="$(jq -r --arg f "$file" '[.[].files[] | select(.filename == $f and .kind == "archive") | .sha256] | if length == 1 then .[0] else error("want exactly one archive entry for \($f), found \(length)") end' "$work/index.json")" || fail "go.dev lists no single sha256 for $file"
[[ $want =~ $hash_re ]] || fail "go.dev lists \"$want\" for $file, no sha256"
curl -fsSL --retry 3 -o "$work/$file" "https://go.dev/dl/$file"
have="$(sha256sum "$work/$file" | awk '{print $1}')" || fail "hashing $file failed"
[ "$have" = "$want" ] || fail "$file hashes to $have, go.dev publishes $want"
mkdir -p "$dest"
tar -xzf "$work/$file" -C "$dest"
[ -x "$dest/go/bin/go" ] || fail "$file unpacked no go/bin/go"
printf 'fetch-go: %s (%s) in %s/go\n' "$file" "$have" "$dest"
