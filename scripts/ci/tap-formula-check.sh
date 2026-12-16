#!/usr/bin/env bash
# Verifies the hashes a Homebrew tap update's formula carries.
#
# tap-entry-check.sh, the brand step before this one, proves that a pull
# request titled as a tap update moves only version and sha256 values. It
# says nothing of which values: whoever can push to the tap branch can write
# any digest there. This step proves them. Formula/iterion.rb as the pull
# request's test merge carries it must name a release whose four CLI binaries
# scripts/ci/verify-release-cli.sh authenticates (release.yml's cosign
# signature at the tag v<version>, ADR-188 T0.2), and carry for each platform
# the sha256 the verifier prints for the bytes it verified. brew checks every
# download against those digests, so what the tap lands installs only bytes
# release.yml signed.
#
# The four binaries, with their .sig and .pem, are downloaded from the
# release the formula's URLs name: each url line must be the release URL of
# its platform under v#{version}, the shape update-brew-tap.sh rewrites
# around. A formula the test merge leaves as its base carries it (a tap
# update that moves the cask alone) has nothing new to verify.
#
# Environment:
#   TAP_ONLY      the skip predicate as tests.yml evaluated it: true or false.
#   EVENT_NAME    github.event_name — pull_request; any other event fails.
#   PR_HEAD_SHA   the head the run tests; the checkout is its test merge.
#   GH_TOKEN      the job's token: gh downloads the assets, and the verifier
#                 reads the tag's commit through it.
# Requires gh, cosign (the brand job installs release.yml's pinned
# installer before this step), git and sha256sum. GitHub's hosted runners
# carry gh; they are the CI's only runners (ADR-189 D3).
#
# Exit 0: not a tap update, a tap update that leaves the formula as it was,
# or a formula whose four hashes verify. Exit 1: everything else — the pull
# request stays red.
set -euo pipefail
unset CDPATH

readonly repository=iterion-cloud/iterion
readonly formula=Formula/iterion.rb
readonly binaries=(iterion-darwin-arm64 iterion-darwin-amd64 iterion-linux-arm64 iterion-linux-amd64)
readonly url_prefix="https://github.com/${repository}/releases/download/v#{version}/"

fail() {
  echo "::error::$*" >&2
  exit 1
}

case "${TAP_ONLY:-}" in
false)
  echo "not a Homebrew tap update — no formula to verify"
  exit 0
  ;;
true) ;;
*) fail "TAP_ONLY is '${TAP_ONLY:-}', expected true or false: the step must receive the skip predicate as tests.yml evaluates it" ;;
esac
[ "${EVENT_NAME:-}" = pull_request ] ||
  fail "the tap skip took effect on a '${EVENT_NAME:-}' event — the predicate reads only a pull request's title"
[ -n "${PR_HEAD_SHA:-}" ] || fail "PR_HEAD_SHA is empty — the brand step must pass it on a pull request"

# The test merge and its base, as tap-entry-check.sh, the step before, reads
# them: its second parent is the head the run tests.
read -r -a commit <<<"$(git rev-list --parents -n 1 HEAD)"
[ "${#commit[@]}" -eq 3 ] && [ "${commit[2]}" = "$PR_HEAD_SHA" ] ||
  fail "HEAD is not the test merge of ${PR_HEAD_SHA} into its base (HEAD and its parents: ${commit[*]:-none})"
base_blob=$(git rev-parse --verify --quiet "${commit[1]}:${formula}") || fail "the base ${commit[1]} carries no ${formula}"
head_blob=$(git rev-parse --verify --quiet "${commit[0]}:${formula}") || fail "the test merge carries no ${formula}"
if [ "$base_blob" = "$head_blob" ]; then
  echo "the formula is its base's: this tap update moves the cask alone, nothing to verify"
  exit 0
fi
text=$(git cat-file blob "$head_blob") || fail "cannot read ${formula} at the test merge"

# The formula's version and, for each platform, the sha256 on the line after
# its url. Every url line must be a platform's release URL, each platform
# once, each followed by its sha256 line.
version=""
declare -A want=()
pending=""
while IFS= read -r line; do
  if [[ $line =~ ^[[:space:]]*version[[:space:]]+\"(.*)\"$ ]]; then
    [ -z "$version" ] || fail "${formula} carries two version lines"
    version=${BASH_REMATCH[1]}
  elif [[ $line =~ ^[[:space:]]*url[[:space:]]+\" ]]; then
    [ -z "$pending" ] || fail "${formula}: the url of ${pending} is not followed by its sha256"
    for name in "${binaries[@]}"; do
      if [ "$line" = "${line%%url*}url \"${url_prefix}${name}\"" ]; then
        pending=$name
      fi
    done
    [ -n "$pending" ] || fail "${formula} carries a url this check does not know: ${line}"
    [ -z "${want[$pending]:-}" ] || fail "${formula} names ${pending} twice"
  elif [[ $line =~ ^[[:space:]]*sha256[[:space:]]+\"(.*)\"$ ]]; then
    [ -n "$pending" ] || fail "${formula} carries a sha256 under no platform url"
    sha=${BASH_REMATCH[1]}
    [[ $sha =~ ^[0-9a-f]{64}$ ]] || fail "${formula}: the sha256 of ${pending} is '${sha}', not a 64-hex digest"
    want[$pending]=$sha
    pending=""
  fi
done <<<"$text"
[ -z "$pending" ] || fail "${formula}: the url of ${pending} is not followed by its sha256"
[[ $version =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] ||
  fail "${formula} carries version '${version}', not a release X.Y.Z"
for name in "${binaries[@]}"; do
  [ -n "${want[$name]:-}" ] || fail "${formula} carries no url and sha256 for ${name}"
done
tag="v${version}"

here=$(cd -P -- "$(dirname -- "$0")" && pwd -P) || fail "cannot resolve the directory of $0"
verifier="${here}/verify-release-cli.sh"
[ -f "$verifier" ] || fail "${verifier} is missing"
command -v gh >/dev/null || fail "gh is not on PATH: this check downloads the release through it (GitHub's hosted runners carry it)"

# The download directory: entered once and checked as the empty directory
# mktemp made, then reached by relative names alone, the cleanup included.
work=$(mktemp -d "${TMPDIR:-/tmp}/tap-formula-check.XXXXXXXX") || fail "cannot create a download directory"
cd -P -- "$work" || fail "cannot enter ${work}"
[[ ${PWD##*/} == "${work##*/}" && -O . && -z $(ls -A) ]] || fail "the working directory '${PWD}' is not the empty directory mktemp made (${work})"
work=$PWD
assets=()
for name in "${binaries[@]}"; do
  assets+=("$name" "${name}.sig" "${name}.pem")
done
cleanup() {
  local file
  for file in "${assets[@]}"; do
    rm -f -- "./${file}"
  done
  if [[ $work -ef . ]]; then
    cd / && rmdir -- "$work" && return
  fi
  echo "tap-formula-check: left ${work} behind" >&2
}
trap cleanup EXIT

patterns=()
for file in "${assets[@]}"; do
  patterns+=(--pattern "$file")
done
gh release download "$tag" --repo "$repository" --dir . "${patterns[@]}" ||
  fail "cannot download the CLI binaries of ${tag} from ${repository}"

# The verifier prints `<sha256>  <name>` for each binary, and only once all
# of them verified; it refuses a missing asset, a missing signature or a
# signature of anything but release.yml at the tag.
sums=$(bash "$verifier" "$tag" . "${binaries[@]}") ||
  fail "the CLI binaries of ${tag} do not verify as release.yml's at the tag: the formula's hashes are not a signed release's"
declare -A got=()
while read -r sum name; do
  [ -n "${sum}${name}" ] || continue
  [ -n "${want[$name]:-}" ] || fail "verify-release-cli.sh printed a line for '${name}', which it was not asked to verify"
  [ -z "${got[$name]:-}" ] || fail "verify-release-cli.sh printed two lines for ${name}"
  got[$name]=$sum
done <<<"$sums"
wrong=()
for name in "${binaries[@]}"; do
  [ -n "${got[$name]:-}" ] || fail "verify-release-cli.sh exited 0 without a line for ${name}"
  if [ "${got[$name]}" != "${want[$name]}" ]; then
    wrong+=("${name}: the formula carries ${want[$name]}, the signed binary is ${got[$name]}")
  fi
done
if [ "${#wrong[@]}" -gt 0 ]; then
  printf '  %s\n' "${wrong[@]}" >&2
  fail "${formula} carries ${#wrong[@]} sha256 (listed above) that are not the signed binaries of ${tag}: brew would install other bytes, or refuse every download"
fi
echo "verified ${formula}: the four sha256 are release.yml's signed binaries of ${tag}"
