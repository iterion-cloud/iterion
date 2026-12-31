#!/usr/bin/env bash
#
# Verify a desktop release manifest's signature (<manifest>.sig, written by
# sign-release.sh, over "iterion-desktop-manifest\0" followed by the
# manifest's bytes) against the updater's public key, the PEM
# cmd/iterion-desktop/updatesig embeds as PublicKeyPEM. Used to check a
# release by hand before publishing; each artefact is then checked against
# the sha256 the manifest carries.
#
# Usage:
#   ./scripts/desktop/verify-release.sh <public.pem> <iterion-desktop-manifest.json>

set -euo pipefail

PUBKEY="${1:?usage: verify-release.sh <public.pem> <file>}"
FILE="${2:?usage: verify-release.sh <public.pem> <file>}"
SIG="${FILE}.sig"

if [ ! -f "$SIG" ]; then
  echo "Missing signature: $SIG" >&2
  exit 1
fi

BIN_SIG=$(mktemp)
trap 'rm -f "$BIN_SIG"' EXIT
tr -d ' \n\r' < "$SIG" | xxd -r -p > "$BIN_SIG"
{ printf 'iterion-desktop-manifest\0'; cat "$FILE"; } \
  | openssl dgst -sha384 -verify "$PUBKEY" -signature "$BIN_SIG"
