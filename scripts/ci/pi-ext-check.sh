#!/usr/bin/env bash
# pi-ext-check.sh — `task pi-ext:check` and the `studio` job's step, one
# command for both: .github/ci-gate-map.yaml inlines it, so the CI step can
# neither drift from the task nor disappear unseen (ADR-189 D1: the CI is the
# gate).
#
# The pi extension type-checks, and the bundle compiled into the binary
# (pkg/backend/delegate/piext/asset/iterion-pi.js) is what its source builds:
# the asset is committed, so a stale one means every pi run silently loads
# yesterday's extension. The install is frozen, as CI's always was: a
# pnpm-lock.yaml that no longer matches pi-extension/package.json fails here.
#
# It rebuilds to a TEMP file and compares, rather than rebuilding in place and
# running `git diff`: the latter also fails on a legitimately uncommitted edit,
# which makes the guard fire during ordinary development.
set -euo pipefail

cd "$(dirname "$0")/../../pi-extension"
corepack pnpm install --frozen-lockfile --prefer-offline
corepack pnpm exec tsc --noEmit

tmp="$(mktemp -t iterion-pi-XXXXXX.js)"
trap 'rm -f "$tmp"' EXIT
corepack pnpm exec esbuild src/index.ts --bundle --format=esm --platform=node --target=node22 \
  '--external:@earendil-works/*' --external:typebox --outfile="$tmp" >/dev/null
if ! cmp -s "$tmp" ../pkg/backend/delegate/piext/asset/iterion-pi.js; then
  echo "pi extension bundle is stale: pi-extension/src does not build pkg/backend/delegate/piext/asset/iterion-pi.js." >&2
  echo "Run 'task pi-ext:build' and commit the bundle." >&2
  exit 1
fi
