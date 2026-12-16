#!/usr/bin/env bash
# Update Formula/iterion.rb and Cask/iterion-desktop.rb to a new release.
#
# Usage: scripts/update-brew-tap.sh <version> <artifacts-dir>
#
# <version>       semver without the leading 'v' (e.g. 0.4.1)
# <artifacts-dir> directory containing the release artefacts:
#                   iterion-darwin-arm64 with its .sig and .pem, ...
#                   iterion-desktop-darwin-universal.zip
#
# The formula's four hashes come from scripts/ci/verify-release-cli.sh
# alone: it authenticates each CLI binary by its cosign signature, release.yml
# at the tag v<version> (ADR-188, T0.2), and prints the sha256 of the bytes
# it verified. A binary it refuses stops the script before anything is
# written. No `.sha256` file is ever read: a sidecar is not signed, and
# whoever can replace a release asset can replace it with the binary. The
# desktop ZIP carries no signature of release.yml; its hash is computed from
# the downloaded bytes (authenticating it is the desktop slice's, #4364).
# The verifier reads the tag through gh, so GH_TOKEN must reach this script.
#
# Missing artefacts are tolerated: e.g. running with only CLI binaries
# present updates Formula/ and leaves Cask/ untouched, and vice-versa.
# Neither file is ever moved to a version below the one it carries: a cask
# ahead of the formula (a desktop-only release dispatched into it) stays
# where it is when the formula catches up with an older tag.
# The final `git diff` line lets the CI step know whether anything moved.
set -euo pipefail

if [ $# -ne 2 ]; then
  echo "usage: $0 <version> <artifacts-dir>" >&2
  exit 2
fi

VERSION="$1"
ARTIFACTS="$2"

if [ ! -d "$ARTIFACTS" ]; then
  echo "error: artifacts dir not found: $ARTIFACTS" >&2
  exit 1
fi

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
FORMULA="$REPO_ROOT/Formula/iterion.rb"
CASK="$REPO_ROOT/Cask/iterion-desktop.rb"

# older_than FILE: the version FILE carries sorts strictly after $VERSION
# (sort -V), so writing $VERSION would walk it back.
older_than() {
  local current
  current="$(sed -n 's/^[[:space:]]*version[[:space:]]*"\(.*\)".*/\1/p' "$1" | head -n1)"
  [ -n "$current" ] && [ "$current" != "$VERSION" ] &&
    [ "$(printf '%s\n%s\n' "$current" "$VERSION" | sort -V | tail -n1)" = "$current" ]
}

# The sha256 of the bytes at <file>, or an empty string without the file.
bytes_sha() {
  if [ -f "$1" ]; then
    sha256sum < "$1" | awk '{print $1}'
  else
    echo ""
  fi
}

# --- CLI formula ---------------------------------------------------------

CLI_BINARIES=(iterion-darwin-arm64 iterion-darwin-amd64 iterion-linux-arm64 iterion-linux-amd64)

if [ -f "$FORMULA" ] && older_than "$FORMULA"; then
  echo "skipped Formula/iterion.rb (it carries a version above ${VERSION}; the tap never walks back)"
elif [ -f "$FORMULA" ]; then
  SHA_DARWIN_ARM64=""
  SHA_DARWIN_AMD64=""
  SHA_LINUX_ARM64=""
  SHA_LINUX_AMD64=""
  # A binary counts with its .sig and .pem, the rule brew-tap-resolve.sh
  # applies: without them there is nothing to authenticate it by, and the
  # formula is skipped like a partial set while the cask still moves.
  present=0
  for name in "${CLI_BINARIES[@]}"; do
    if [ -f "$ARTIFACTS/$name" ] && [ -f "$ARTIFACTS/$name.sig" ] && [ -f "$ARTIFACTS/$name.pem" ]; then
      present=$((present + 1))
    fi
  done
  if [ "$present" -eq "${#CLI_BINARIES[@]}" ]; then
    if ! sums="$(bash "$REPO_ROOT/scripts/ci/verify-release-cli.sh" "v${VERSION}" "$ARTIFACTS" "${CLI_BINARIES[@]}")"; then
      echo "error: the CLI binaries in $ARTIFACTS do not verify as release.yml's at v${VERSION}; nothing is tapped" >&2
      exit 1
    fi
    while read -r sum name; do
      case "$name" in
      iterion-darwin-arm64) slot=SHA_DARWIN_ARM64 ;;
      iterion-darwin-amd64) slot=SHA_DARWIN_AMD64 ;;
      iterion-linux-arm64) slot=SHA_LINUX_ARM64 ;;
      iterion-linux-amd64) slot=SHA_LINUX_AMD64 ;;
      *)
        echo "error: verify-release-cli.sh printed a line for '${name}', which it was not asked to verify" >&2
        exit 1
        ;;
      esac
      if [ -n "${!slot}" ]; then
        echo "error: verify-release-cli.sh printed two lines for ${name}" >&2
        exit 1
      fi
      printf -v "$slot" '%s' "$sum"
    done <<<"$sums"
    for sum in "$SHA_DARWIN_ARM64" "$SHA_DARWIN_AMD64" "$SHA_LINUX_ARM64" "$SHA_LINUX_AMD64"; do
      if ! [[ $sum =~ ^[0-9a-f]{64}$ ]]; then
        echo "error: verify-release-cli.sh exited 0 without a sha256 for each of the four CLI binaries:" >&2
        printf '%s\n' "$sums" >&2
        exit 1
      fi
    done
  fi

  # ALL OR NOTHING: the formula advances only when the four platform
  # hashes resolved. A partial set (a download failure mid-way) must not
  # advance the version with the PREVIOUS release's hashes filling the
  # gaps: brew would download the new binaries and verify them against
  # stale checksums, on every platform but the one that landed. The next
  # complete run updates the formula then.
  if [ -n "$SHA_DARWIN_ARM64" ] && [ -n "$SHA_DARWIN_AMD64" ] && [ -n "$SHA_LINUX_ARM64" ] && [ -n "$SHA_LINUX_AMD64" ]; then
    tmp="$(mktemp)"
    awk -v ver="$VERSION" \
        -v s_darm="$SHA_DARWIN_ARM64" \
        -v s_damd="$SHA_DARWIN_AMD64" \
        -v s_larm="$SHA_LINUX_ARM64" \
        -v s_lamd="$SHA_LINUX_AMD64" '
      function replace_sha(line, hash,    out) {
        if (hash == "") return line
        out = line
        sub(/sha256 "[^"]*"/, "sha256 \"" hash "\"", out)
        return out
      }
      # Single top-level version line (the formula has exactly one).
      /^[[:space:]]*version "[^"]*"$/ {
        sub(/version "[^"]*"/, "version \"" ver "\"")
        print
        next
      }
      # Track which platform block the next sha256 line belongs to by
      # sniffing the URL one line above.
      /url ".*iterion-darwin-arm64"/ { target = "darwin_arm64"; print; next }
      /url ".*iterion-darwin-amd64"/ { target = "darwin_amd64"; print; next }
      /url ".*iterion-linux-arm64"/  { target = "linux_arm64";  print; next }
      /url ".*iterion-linux-amd64"/  { target = "linux_amd64";  print; next }
      target != "" && /^[[:space:]]*sha256 "/ {
        if (target == "darwin_arm64") $0 = replace_sha($0, s_darm)
        else if (target == "darwin_amd64") $0 = replace_sha($0, s_damd)
        else if (target == "linux_arm64")  $0 = replace_sha($0, s_larm)
        else if (target == "linux_amd64")  $0 = replace_sha($0, s_lamd)
        target = ""
        print
        next
      }
      { print }
    ' "$FORMULA" > "$tmp"
    mv "$tmp" "$FORMULA"
    echo "updated Formula/iterion.rb to v${VERSION}"
  else
    echo "skipped Formula/iterion.rb (missing or incomplete CLI artefacts in $ARTIFACTS — all four binaries with their .sig and .pem are required, all or nothing)"
  fi
fi

# --- Desktop cask --------------------------------------------------------

if [ -f "$CASK" ] && older_than "$CASK"; then
  echo "skipped Cask/iterion-desktop.rb (it carries a version above ${VERSION}; the tap never walks back)"
elif [ -f "$CASK" ]; then
  SHA_DESKTOP="$(bytes_sha "$ARTIFACTS/iterion-desktop-darwin-universal.zip")"

  if [ -n "$SHA_DESKTOP" ]; then
    tmp="$(mktemp)"
    awk -v ver="$VERSION" -v sha="$SHA_DESKTOP" '
      /^[[:space:]]*version "[^"]*"$/ {
        sub(/version "[^"]*"/, "version \"" ver "\"")
        print
        next
      }
      /^[[:space:]]*sha256 "[^"]*"$/ {
        sub(/sha256 "[^"]*"/, "sha256 \"" sha "\"")
        print
        next
      }
      { print }
    ' "$CASK" > "$tmp"
    mv "$tmp" "$CASK"
    echo "updated Cask/iterion-desktop.rb to v${VERSION}"
  else
    echo "skipped Cask/iterion-desktop.rb (no desktop ZIP found in $ARTIFACTS)"
  fi
fi

# --- Diff for CI logs ----------------------------------------------------

if command -v git >/dev/null 2>&1 && git -C "$REPO_ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  echo
  echo "=== diff ==="
  git -C "$REPO_ROOT" --no-pager diff --no-color -- Formula/iterion.rb Cask/iterion-desktop.rb || true
fi
