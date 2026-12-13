#!/usr/bin/env bash
#
# Sign a desktop release manifest for the auto-updater: it gets a
# <manifest>.sig beside it, the hex of an ASN.1 DER ECDSA signature over the
# SHA-384 digest of "iterion-desktop-manifest\0" followed by the manifest's
# bytes, under the P-384 private key UPDATER_SIGNING_KEY holds (PEM).
# cmd/iterion-desktop/updatesig verifies it (ManifestContext).
#
# The manifest is the one file it signs. Each artefact is bound by the sha256
# the manifest carries, so no file a build job uploads is ever signed: a
# signature over such a file would let whoever controls that job forge a
# manifest. Any other file name is refused.
#
# The key's public half must be the one the shipped binaries embed
# (PublicKeyPEM in cmd/iterion-desktop/updatesig/updatesig.go): a signature
# under any other key would publish a release no binary accepts.
# UPDATER_EXPECTED_PUBLIC_KEY, a PEM file, names another expected key (the
# tests' throwaway keys).
#
# Usage:
#   UPDATER_SIGNING_KEY="$(cat /path/to/updater-p384.pem)" \
#     ./scripts/desktop/sign-release.sh dist/iterion-desktop-manifest.json

set -euo pipefail

if [ -z "${UPDATER_SIGNING_KEY:-}" ]; then
  echo "UPDATER_SIGNING_KEY not set" >&2
  exit 1
fi
if [ "$#" -eq 0 ]; then
  echo "Usage: $0 <file...>" >&2
  exit 1
fi

# On macOS /usr/bin/openssl is LibreSSL, and the curve check below reads
# OpenSSL 3's text output: prefer Homebrew's openssl@3 (preinstalled on the
# GitHub-hosted macOS images). Linux and Windows have OpenSSL 3 on $PATH.
OPENSSL=openssl
for cand in /opt/homebrew/opt/openssl@3/bin/openssl \
            /usr/local/opt/openssl@3/bin/openssl; do
  if [ -x "$cand" ]; then
    OPENSSL="$cand"
    break
  fi
done

umask 077
KEYFILE=$(mktemp)
SIGTMP=$(mktemp)
trap 'rm -f "$KEYFILE" "$SIGTMP"' EXIT
printf '%s\n' "$UPDATER_SIGNING_KEY" > "$KEYFILE"

# The verifier accepts a P-384 signature and nothing else: refuse any other
# key here rather than publish signatures no binary verifies. -text_pub
# prints the public half only, so the private scalar never crosses the pipe.
if ! "$OPENSSL" pkey -in "$KEYFILE" -noout -text_pub 2>/dev/null | grep -qx 'ASN1 OID: secp384r1'; then
  echo "UPDATER_SIGNING_KEY is not an ECDSA P-384 private key" >&2
  exit 1
fi

EXPECTED="${UPDATER_EXPECTED_PUBLIC_KEY:-}"
if [ -z "$EXPECTED" ]; then
  EXPECTED=$(mktemp)
  trap 'rm -f "$KEYFILE" "$SIGTMP" "$EXPECTED"' EXIT
  sed -n '/-----BEGIN PUBLIC KEY-----/,/-----END PUBLIC KEY-----/p' \
    "$(dirname "$0")/../../cmd/iterion-desktop/updatesig/updatesig.go" \
    | sed 's/^[^-]*-----BEGIN/-----BEGIN/' > "$EXPECTED"
fi
want="$("$OPENSSL" pkey -pubin -in "$EXPECTED" -outform DER | od -An -v -tx1 | tr -d ' \n')"
have="$("$OPENSSL" pkey -in "$KEYFILE" -pubout -outform DER | od -An -v -tx1 | tr -d ' \n')"
if [ -z "$want" ] || [ "$have" != "$want" ]; then
  echo "UPDATER_SIGNING_KEY's public half is not the key the binaries embed (updatesig.PublicKeyPEM)" >&2
  exit 1
fi

for f in "$@"; do
  # ${f##*/}, not $(basename ...): command substitution strips a trailing
  # newline, so "iterion-desktop-manifest.json<LF>" would pass.
  if [ "${f##*/}" != iterion-desktop-manifest.json ]; then
    echo "refusing to sign $f: only iterion-desktop-manifest.json is signed" >&2
    exit 1
  fi
  if [ -L "$f" ] || [ ! -f "$f" ]; then
    echo "refusing to sign $f: not a regular file" >&2
    exit 1
  fi
  sig="${f}.sig"
  if [ -L "$sig" ] || { [ -e "$sig" ] && [ ! -f "$sig" ]; }; then
    echo "refusing to write $sig: it exists and is not a regular file" >&2
    exit 1
  fi
  # Written aside first: a failure leaves no partial .sig next to the file.
  { printf 'iterion-desktop-manifest\0'; cat "$f"; } \
    | "$OPENSSL" dgst -sha384 -sign "$KEYFILE" \
    | od -An -v -tx1 \
    | tr -d ' \n\r' \
    > "$SIGTMP"
  if [ ! -s "$SIGTMP" ]; then
    echo "openssl wrote no signature for $f" >&2
    exit 1
  fi
  printf '\n' >> "$SIGTMP"
  cp "$SIGTMP" "$sig"
  echo "Signed $f -> $sig"
done
