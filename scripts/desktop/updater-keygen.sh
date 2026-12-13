#!/usr/bin/env bash
#
# Generate the desktop updater's signing key pair: ECDSA on NIST P-384.
#
#   <dir>/updater-p384.pem      the private key (mode 0600). It signs every
#                               desktop release: keep it offline, never in
#                               this repository.
#   <dir>/updater-p384.pub.pem  the public key, printed on stdout too: it goes
#                               into cmd/iterion-desktop/updatesig's
#                               PublicKeyPEM.
#
# Usage:
#   ./scripts/desktop/updater-keygen.sh <dir>
#
# It refuses to overwrite an existing private key: a binary shipped with the
# old public key verifies nothing the new one signs.

set -euo pipefail

DIR="${1:?usage: updater-keygen.sh <dir>}"
PRIV="$DIR/updater-p384.pem"
PUB="$DIR/updater-p384.pub.pem"

if [ -e "$PRIV" ]; then
  echo "refusing to overwrite $PRIV" >&2
  exit 1
fi

umask 077
mkdir -p "$DIR"
openssl genpkey -algorithm EC \
  -pkeyopt ec_paramgen_curve:P-384 -pkeyopt ec_param_enc:named_curve \
  -out "$PRIV"
openssl pkey -in "$PRIV" -pubout -out "$PUB"
cat "$PUB"
