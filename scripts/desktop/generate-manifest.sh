#!/usr/bin/env bash
#
# Build the desktop release manifest from a directory of artefacts, then
# sign it, the one signed object of a release (sign-release.sh). Each entry
# names one of the exact files below, its URL under the release's download
# path, its size and its sha256; the manifest's signature covers them, so the
# artefacts themselves are not signed.
#
# The directory holds what the build jobs uploaded, which this script does
# not trust: only the exact names below are read, any other iterion-desktop-*
# entry (an unexpected name, a symlink, a directory, a pre-existing manifest
# or signature) fails the run, and jq builds the JSON, so no value can
# change its structure.
#
# Usage:
#   VERSION=v0.4.0 \
#   UPDATER_SIGNING_KEY="$(cat /path/to/updater-p384.pem)" \
#     ./scripts/desktop/generate-manifest.sh path/to/artefacts/
#
# Outputs <dir>/iterion-desktop-manifest.json and .sig.

set -euo pipefail

DIR="${1:?usage: generate-manifest.sh <dir>}"
VERSION="${VERSION:?VERSION env var required}"
MANIFEST_NAME=iterion-desktop-manifest.json
MANIFEST="$DIR/$MANIFEST_NAME"

if ! [[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "VERSION '$VERSION' is not a release tag vX.Y.Z" >&2
  exit 1
fi
RELEASE_BASE_URL="https://github.com/iterion-cloud/iterion/releases/download/${VERSION}"

# The files the auto-updater installs, each with its GOOS/GOARCH keys:
# darwin's universal .app serves both Mac architectures, Windows takes the
# portable .exe, Linux the AppImage (swapping a system-installed binary or an
# apt-managed package would race the package manager).
entries=(
  "iterion-desktop-darwin-universal.zip darwin/amd64 darwin/arm64"
  "iterion-desktop-windows-amd64.exe windows/amd64"
  "iterion-desktop-windows-arm64.exe windows/arm64"
  "iterion-desktop-linux-amd64.AppImage linux/amd64"
  "iterion-desktop-linux-arm64.AppImage linux/arm64"
)
# The other files a release ships, outside the manifest.
others=(
  iterion-desktop-windows-amd64-installer.exe
  iterion-desktop-windows-arm64-installer.exe
  iterion-desktop-linux-amd64.tar.gz
  iterion-desktop-linux-arm64.tar.gz
  iterion-desktop-linux-amd64.deb
  iterion-desktop-linux-arm64.deb
)

declare -A known=()
for e in "${entries[@]}"; do known["${e%% *}"]=1; done
for o in "${others[@]}"; do known["$o"]=1; done

shopt -s nullglob dotglob
for f in "$DIR"/iterion-desktop-*; do
  name="${f##*/}"
  if [ -z "${known[$name]+x}" ]; then
    echo "refusing $f: not a file this release ships (a pre-existing manifest or signature included)" >&2
    exit 1
  fi
  if [ -L "$f" ] || [ ! -f "$f" ]; then
    echo "refusing $f: not a regular file" >&2
    exit 1
  fi
done

released_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
manifest="$(jq -n -c \
  --arg version "$VERSION" \
  --arg released_at "$released_at" \
  --arg notes "https://github.com/iterion-cloud/iterion/releases/tag/${VERSION}" \
  '{version: $version, released_at: $released_at, channel: "stable", artifacts: {}, release_notes_url: $notes}')"

count=0
for e in "${entries[@]}"; do
  read -r name keys <<<"$e"
  f="$DIR/$name"
  [ -e "$f" ] || continue
  size="$(stat -c%s "$f" 2>/dev/null || stat -f%z "$f")"
  sha="$( (sha256sum "$f" 2>/dev/null || shasum -a 256 "$f") | awk '{print $1}')"
  for key in $keys; do
    manifest="$(jq -c \
      --arg key "$key" \
      --arg url "${RELEASE_BASE_URL}/${name}" \
      --argjson size "$size" \
      --arg sha "$sha" \
      '.artifacts[$key] = {url: $url, size: $size, sha256: $sha}' <<<"$manifest")"
  done
  count=$((count + 1))
done

if [ "$count" -eq 0 ]; then
  echo "No desktop artefacts found in $DIR" >&2
  exit 1
fi

printf '%s' "$manifest" > "$MANIFEST"
"$(dirname "$0")"/sign-release.sh "$MANIFEST"

echo "Wrote $MANIFEST"
