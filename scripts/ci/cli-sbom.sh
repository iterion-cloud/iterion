#!/usr/bin/env bash
# The CLI release's SBOMs: syft reads the linux/amd64 binary's Go modules from
# its buildinfo and writes them as SPDX and as CycloneDX, one pair per
# release.
#
# syft runs under `env -i` with PATH, a HOME of its own and its update check
# off: no variable of the job that runs this script reaches it. That keeps
# the job's environment out of syft's reach; it does not isolate code syft
# would execute, which the sha256 pin of its release archive answers for
# (release.yml's sbom job).
#
# Usage:
#   cli-sbom.sh SYFT BINARY OUT
#       SYFT is the syft executable, BINARY the compared linux/amd64 binary's
#       candidate, OUT a directory this script creates, which holds the two
#       SBOMs alone afterwards.
set -euo pipefail

fail() {
	printf 'cli-sbom: %s\n' "$1" >&2
	exit 1
}

[ "$#" -eq 3 ] || fail "usage: cli-sbom.sh SYFT BINARY OUT"
syft="$1"
binary="$2"
out="$3"
[ -f "$syft" ] && [ -x "$syft" ] || fail "$syft is no executable file"
[ -f "$binary" ] || fail "$binary is no file"
[ ! -e "$out" ] && [ ! -L "$out" ] || fail "$out already exists: it holds only what syft writes here"

home="$(mktemp -d)"
mkdir "$out"
env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME="$home" SYFT_CHECK_FOR_APP_UPDATE=false \
	"$syft" scan --output "spdx-json=$out/iterion-sbom.spdx.json" --output "cyclonedx-json=$out/iterion-sbom.cdx.json" "file:$binary"
for f in iterion-sbom.spdx.json iterion-sbom.cdx.json; do
	[ -s "$out/$f" ] || fail "syft wrote no $f"
done
printf 'cli-sbom: wrote %s/iterion-sbom.spdx.json and %s/iterion-sbom.cdx.json\n' "$out" "$out" >&2
