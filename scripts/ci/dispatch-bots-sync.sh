#!/usr/bin/env bash
# dispatch-bots-sync.sh — `task templates:dispatch-bots` and test-unit's step,
# one command for both: .github/ci-gate-map.yaml inlines it, so the CI step
# can neither drift from the task nor disappear unseen (ADR-189 D1: the CI is
# the gate).
#
# Syncs the embedded dispatcher bot catalogue, pkg/cli/templates/dispatch_bots/,
# from bots/ and the default fallback template. The copies are generated and
# never committed (templates:dispatch-bots:check): git ships the directory
# empty, holding only .gitkeep, so the `all:` embed pattern compiles on a clean
# checkout. pkg/cli's catalogue tests need it populated; under CI they fail on
# an empty one rather than skip (skipIfCatalogueEmpty).
set -euo pipefail

cd "$(dirname "$0")/../.."
dest=pkg/cli/templates/dispatch_bots
# The bots the zero-config dispatcher ships with.
bots=(feature-dev whole-improve-loop branch-improve-loop whats-next docs-refresh sec-audit-source sec-audit-deps secured-renovacy review-pr)

if [ ! -f "$dest/.gitkeep" ]; then
  echo "dispatch-bots-sync: $dest/.gitkeep is missing — refusing to clear a directory that is not the catalogue" >&2
  exit 2
fi
# Wipe and resync, keeping .gitkeep so the directory stays tracked.
find "$dest" -mindepth 1 ! -name .gitkeep -exec rm -rf {} +
mkdir -p "$dest/default"
cp pkg/cli/templates/dispatch_bots_default.bot "$dest/default/main.bot"
for bot in "${bots[@]}"; do
  cp -R "bots/$bot" "$dest/$bot"
done
