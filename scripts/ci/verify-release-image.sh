#!/usr/bin/env bash
# Verifies a release image of iterion-cloud/iterion before an operator pins
# it: resolves the tag to the digest the registry serves, decides from the
# tag's tree which certificate identity that digest must carry, runs
# `cosign verify` with exactly that identity and every pin, and prints the
# digest it verified. docs/cloud-deployment.md tells the operator to run it;
# internal/ciguard/release_image_verify_test.go runs THIS script over fake
# gh, docker, cosign and base64.
#
# Usage: scripts/ci/verify-release-image.sh TAG PACKAGE
#   TAG      a release tag, vX.Y.Z
#   PACKAGE  iterion, iterion-runner-devbox, iterion-llm-gateway or
#            iterion-sandbox-<variant> (slim, full, sec, browser, rgaa)
#
# Requires gh 2.57 or later (`gh auth status --active`), authenticated to
# github.com, docker with buildx, and cosign.
#
# The identity is structural, read from the tag's tree, never from a version
# number:
#   - `_build-image.yml` at the tag's commit has a `uses:` line calling
#     `./.github/workflows/_sign-image.yml`: the images carry the signer's
#     identity, `_sign-image.yml@refs/tags/<tag>`, and no other is valid;
#   - `_build-image.yml` is a workflow (a top-level `jobs:` key) that never
#     names `_sign-image` and runs `cosign sign ` itself, outside a comment:
#     the release predates the signer (v7.55.0 to v7.56.3 sign in the build)
#     and its images carry `_build-image.yml@refs/tags/<tag>`;
#   - `_build-image.yml` names `_sign-image` without a `uses:` line this
#     script reads as a call, neither calls the signer nor signs itself (a
#     call YAML decodes but this script does not read, such as an escaped
#     path, an alias or a nested workflow), has no top-level `jobs:` key, or
#     its content is empty, `null` or not base64: refused, the weaker
#     identity needs positive evidence;
#   - `_build-image.yml` is missing (v0.1.0 to v0.24.0, signed in
#     `image.yml`): refused, this script does not verify those releases.
# The tag's commit must be the release commit of the tag's version on a
# release line (the release line rule below): whoever creates a v* tag
# chooses the commit whose workflow signs, so any other tag is refused before
# cosign.
# Every verify also pins the issuer, the repository, the tag's commit (or
# the original a re-signed copy names, signed_commit_of below) and the tag ref: the identity names the called workflow, not its caller, and
# cosign reads an empty pin as no pin. Every read that fails stops the
# script; a failed read is never taken as an answer. The repository pin
# refuses the releases built under SocialGouv/iterion, v7.55.0 and before:
# their certificates name the repository as it was then.
#
# cosign runs on an environment of its own: every flag cosign is not given
# reads COSIGN_<FLAG> (options.BindViper: a certificate chain, an identity
# regexp, skipping the transparency log) and its roots read SIGSTORE_* and
# TUF_*, so a COSIGN_*, SIGSTORE_* or TUF_* variable in the caller's
# environment stops the script, and cosign runs under `env -i` with PATH, a
# HOME of its own in a private directory (TUF metadata fetched afresh from
# the root cosign embeds) and the proxy variables, whose values travel on a
# file descriptor, never on a command line. No TLS root variable reaches it:
# cosign checks a certificate without an embedded SCT against the system
# roots Go reads. The release packages are public, so cosign needs no
# registry credential.
#
# Output: one line on stdout, `ghcr.io/iterion-cloud/<package>@<digest>`,
# the digest verified, which is the one to pin. Everything else goes to
# stderr. Exit code: 0 once cosign verified that digest, 1 otherwise.
set -euo pipefail
unset CDPATH

readonly repository=iterion-cloud/iterion
readonly issuer=https://token.actions.githubusercontent.com
readonly workflows="https://github.com/${repository}/.github/workflows"
# signer_call is a `uses:` line of _build-image.yml that calls the signer:
# the key, the local workflow path bare, double- or single-quoted, and a
# trailing comment. Each quoted form is spelled out: a back-reference is not
# ERE, and only glibc's regcomp reads one.
readonly signer_path='\./\.github/workflows/_sign-image\.yml'
readonly signer_call="^[[:space:]]*(-[[:space:]]+)?uses:[[:space:]]*(${signer_path}|\"${signer_path}\"|'${signer_path}')[[:space:]]*(#.*)?\$"
readonly jobs_key='^jobs:[[:space:]]*(#.*)?$'
# self_sign is a line that runs `cosign sign` before any `#`: the build signs
# its images itself, as every _build-image.yml before the signer does. The
# bracket keeps the command's text out of this script's code, which
# TestOnlyTheImageSignerSigns reads for a signing call. A platform whose
# regex engine misses it refuses the weaker identity: its silence fails
# closed.
readonly self_sign='^[^#]*co[s]ign[[:space:]]+sign[[:space:]]'

die() {
	echo "verify-release-image: $*" >&2
	exit 1
}

# --- release line rule: byte-identical in verify-release-cli.sh and
# verify-release-image.sh (internal/ciguard holds the two copies equal) ---
#
# A signature at refs/tags/<tag> proves the workflow as committed at the tag,
# run on the tag's commit, and whoever creates a v* tag chooses that commit
# (#4427). A tag is taken as a release only when its commit is that
# version's release commit on a release line:
#   - a line carries it: the compare API answers `behind` or `identical` for
#     refs/heads/LINE...COMMIT, the branch named in full (a tag named like a
#     line, which no ruleset covers, would otherwise stand in for it). The
#     lines are main and those release_lines lists, each added by the pull
#     request that records its ruleset (docs/agents/workflow/release-line.md):
#     any writer can create a branch named release/vX, so a name is no line.
#     A line's tags verify while its branch exists;
#   - it is the release flow's commit of that version: one parent, the
#     subject `chore: release vX.Y.Z` (scripts/ci/releaseflow writes and
#     checks it), and package.json at X.Y.Z;
#   - no merged pull request brought it: the flow's commit is pushed onto its
#     line, never merged from a pull request. Carried by main means
#     written as main's ruleset allows — a squash-merged pull request with
#     its required checks, or a push by an actor the ruleset lets bypass
#     them (docs/merge-policy.md) — not approved by a person, so a release-shaped pull request a writer
#     merges themself would otherwise pass. An open pull request whose
#     branch holds the commit (the API lists those for a commit off the
#     default branch, in no documented order) brought nothing; a full page
#     of one hundred refuses, since a merged one could sit past it.
#
# release_tag_on_its_line API REPO TAG COMMIT: API is the caller's function
# `API PATH JQ` (gh api PATH --hostname github.com --jq JQ, in the caller's
# frontier), TAG a validated vX.Y.Z, COMMIT the full sha it peels to.
# Returns 0 and says so on stderr, or prints why and returns 1 (a failed
# read refuses).
readonly -a release_lines=()
release_tag_on_its_line() {
	local api=$1 repo=$2 tag=$3 commit=$4
	local version=${tag#v} line status carrier="" shape merged carried
	local lines=(main)
	for line in ${release_lines[@]+"${release_lines[@]}"}; do
		[[ $line != "release/v${version%%.*}" ]] || lines+=("$line")
	done
	for line in "${lines[@]}"; do
		if ! status=$("$api" "/repos/${repo}/compare/refs/heads/${line}...${commit}" .status); then
			if [[ $line == main ]]; then
				echo "release-tag-on-line: cannot compare ${commit} with main" >&2
				return 1
			fi
			continue
		fi
		case $status in
		behind | identical)
			carrier=$line
			break
			;;
		ahead | diverged) ;;
		*)
			echo "release-tag-on-line: comparing ${commit} with ${line} answered '${status}', not behind, identical, ahead or diverged" >&2
			return 1
			;;
		esac
	done
	if [[ -z $carrier ]]; then
		echo "release-tag-on-line: ${tag} names ${commit}, which no release line carries (lines: ${lines[*]}): a tag on a commit no release line carries is not a release" >&2
		return 1
	fi
	if ! shape=$("$api" "/repos/${repo}/commits/${commit}" '(.parents | length | tostring) + " " + (.commit.message | split("\n")[0])'); then
		echo "release-tag-on-line: cannot read the commit ${commit}" >&2
		return 1
	fi
	if [[ $shape != "1 chore: release ${tag}" ]]; then
		echo "release-tag-on-line: ${tag} names ${commit} on ${carrier}, which is not the release commit of ${tag} (parents and subject: '${shape}')" >&2
		return 1
	fi
	if ! merged=$("$api" "/repos/${repo}/commits/${commit}/pulls?per_page=100" 'if length >= 100 then error("a full page of pull requests: more than one read lists") else [.[] | select(.merged_at != null)] | length end'); then
		echo "release-tag-on-line: cannot read the pull requests of ${commit}" >&2
		return 1
	fi
	if [[ $merged != 0 ]]; then
		echo "release-tag-on-line: ${tag} names ${commit} on ${carrier}, which a merged pull request brought (${merged}): the release flow pushes its commit onto its line, never through a pull request" >&2
		return 1
	fi
	if ! carried=$("$api" "/repos/${repo}/contents/package.json?ref=${commit}" '.content | gsub("\n"; "") | @base64d | fromjson | .version'); then
		echo "release-tag-on-line: cannot read package.json at ${commit}" >&2
		return 1
	fi
	if [[ $carried != "$version" ]]; then
		echo "release-tag-on-line: ${tag} names ${commit} on ${carrier}, whose package.json carries version '${carried}', not ${version}: not that version's release" >&2
		return 1
	fi
	echo "release-tag-on-line: ${tag} names ${commit}, the release commit of ${version} on ${carrier}" >&2
}

# A release signature names the commit its workflow ran on. A line's commit can
# be a re-signed copy of that one: a history written again to carry one signer
# on every forge keeps each commit's tree and message, and closes the message
# with `Original-Commit: SHA` (docs/agents/workflow/release-images.md).
#
# signed_commit_of API REPO COMMIT, for a COMMIT release_tag_on_its_line took,
# prints the commit the signature must name: COMMIT itself, or the original
# its last line names, only when GitHub verifies the copy's signature and the
# original it still serves has the same tree and the same subject, and no merged
# pull request brought it to a release line. A line that names no commit, or a
# copy that differs, prints why on stderr and returns 1.
signed_commit_of() {
	local api=$1 repo=$2 commit=$3 copy last original same merged
	if ! copy=$("$api" "/repos/${repo}/commits/${commit}" '[(.commit.message | split("\n") | map(select(. != "")) | last), (.commit.verification.verified | tostring), .commit.tree.sha, (.commit.message | split("\n")[0])] | join("\n")'); then
		echo "signed-commit: cannot read the commit ${commit}" >&2
		return 1
	fi
	last=${copy%%$'\n'*}
	copy=${copy#*$'\n'}
	if [[ $last != "Original-Commit:"* ]]; then
		printf '%s\n' "$commit"
		return 0
	fi
	original=${last#Original-Commit: }
	if [[ ! $original =~ ^[0-9a-f]{40}$ ]]; then
		echo "signed-commit: ${commit} ends with '${last}', which names no commit" >&2
		return 1
	fi
	if [[ ${copy%%$'\n'*} != true ]]; then
		echo "signed-commit: ${commit} says it copies ${original}, and GitHub does not verify its signature (${copy%%$'\n'*})" >&2
		return 1
	fi
	if ! same=$("$api" "/repos/${repo}/commits/${original}" '[.commit.tree.sha, (.commit.message | split("\n")[0])] | join("\n")'); then
		echo "signed-commit: cannot read ${original}, which ${commit} says it copies" >&2
		return 1
	fi
	if [[ $same != "${copy#*$'\n'}" ]]; then
		echo "signed-commit: ${commit} says it copies ${original}, whose tree or subject is not its own" >&2
		return 1
	fi
	# GitHub ties a pull request to the commit it brought, never to a copy of
	# it: release_tag_on_its_line asked about the copy, so the original answers.
	if ! merged=$("$api" "/repos/${repo}/commits/${original}/pulls?per_page=100" 'if length >= 100 then error("a full page of pull requests: more than one read lists") else [.[] | select(.merged_at != null and (.base.ref | . == "main" or test("^release/v[1-9][0-9]*$")))] | length end'); then
		echo "signed-commit: cannot read the pull requests of ${original}, which ${commit} says it copies" >&2
		return 1
	fi
	if [[ $merged != 0 ]]; then
		echo "signed-commit: ${commit} says it copies ${original}, which a merged pull request brought (${merged}): the release flow never merges one" >&2
		return 1
	fi
	echo "signed-commit: ${commit} is a re-signed copy of ${original}, the commit the release was built from" >&2
	printf '%s\n' "$original"
}
# --- end of the release line rule ---

while IFS= read -r var; do
	case $var in
	COSIGN_* | SIGSTORE_* | TUF_*) die "${var} is set: cosign would read it as one of its flags or roots; unset it, an image is verified with this script's pins against the public Sigstore roots" ;;
	esac
done < <(compgen -e)

# What cosign's environment may carry besides PATH and its HOME: the proxy
# that tunnels its TLS, never a trust root.
readonly network_vars=(HTTPS_PROXY HTTP_PROXY NO_PROXY https_proxy http_proxy no_proxy)

# clean_exec NAME=VALUE... -- COMMAND ARG...: runs COMMAND under `env -i`
# with PATH and the pairs given before `--`. The values travel on file
# descriptor 3, written by a builtin, never on a command line: every local
# account can read /proc/PID/cmdline.
clean_exec() {
	local kvs=()
	while [[ $# -gt 0 && $1 != -- ]]; do
		kvs+=("$1")
		shift
	done
	[[ ${1:-} == -- ]] || die "clean_exec: no -- before the command"
	shift
	env -i PATH="$PATH" bash -c 'while IFS= read -r -d "" kv; do [[ -z $kv ]] || export "$kv"; done <&3; exec "$@"' clean-exec "$@" 3< <(printf '%s\0' "${kvs[@]}")
}

# The regex engine is the platform's (glibc, musl, macOS libc): it must read
# each form of the call, and refuse a mismatched quote, before its silence
# is taken as "no call".
for probe in \
	'    uses: ./.github/workflows/_sign-image.yml' \
	'    uses: "./.github/workflows/_sign-image.yml"' \
	"    uses: './.github/workflows/_sign-image.yml' # signer" \
	'  - uses: ./.github/workflows/_sign-image.yml'; do
	[[ $probe =~ $signer_call ]] || die "this shell's regex engine does not match the signer's call line '${probe}': refusing to read its silence as no call"
done
if [[ "    uses: './.github/workflows/_sign-image.yml\"" =~ $signer_call ]]; then
	die "this shell's regex engine matches a mismatched quote as the signer's call"
fi
[[ 'jobs:' =~ $jobs_key ]] || die "this shell's regex engine does not match a top-level jobs: line"

[[ $# -eq 2 ]] || die "usage: verify-release-image.sh TAG PACKAGE (got $# arguments)"
tag=$1
package=$2
[[ $tag =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || die "tag '${tag}' is not a release tag vX.Y.Z"
[[ $package =~ ^(iterion|iterion-runner-devbox|iterion-llm-gateway|iterion-sandbox-(slim|full|sec|browser|rgaa))$ ]] || die "package '${package}' is not a release package (iterion, iterion-runner-devbox, iterion-llm-gateway, iterion-sandbox-slim|full|sec|browser|rgaa)"

# The private directory: entered once, checked to be the empty directory
# mktemp made and this account's, then reached only as the working directory.
# It holds gh's error file and cosign's HOME; the cleanup removes them by
# relative name, and the directory only while its path still names it.
work=$(mktemp -d "${TMPDIR:-/tmp}/verify-release-image.XXXXXXXX") || die "cannot create a private directory"
cd -P -- "$work" || die "cannot enter the private directory ${work}"
[[ ${PWD##*/} == "${work##*/}" && -O . && -z $(ls -A) ]] || die "the working directory '${PWD}' is not the empty private directory mktemp made (${work})"
work=$PWD
cleanup() {
	rm -f -- ./err
	rm -rf -- ./home
	if [[ $work -ef . ]]; then
		cd / && rmdir -- "$work" && return
	fi
	echo "verify-release-image: left ${work} behind" >&2
}
trap cleanup EXIT
mkdir -- home || die "cannot create cosign's HOME in ${work}"
errfile=./err
if ! gh auth status --hostname github.com --active > /dev/null 2> "$errfile"; then
	die "gh is not authenticated to github.com ($(< "$errfile")): run 'gh auth login' first; this script needs gh 2.57 or later, an older gh refuses --active; the API answers an unauthenticated read with an error, which this script refuses to read as an answer"
fi

image="ghcr.io/iterion-cloud/${package}"
digest=$(docker buildx imagetools inspect "${image}:${tag}" --format '{{.Manifest.Digest}}') || die "cannot resolve ${image}:${tag} to a digest"
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || die "${image}:${tag} resolves to '${digest}', not a sha256 digest"

# The tag's commit: the ref names a commit (lightweight tag) or a tag object
# (annotated tag), which is peeled until it names a commit.
answer=$(gh api "/repos/${repository}/git/ref/tags/${tag}" --hostname github.com --jq '.object.type + " " + .object.sha') || die "cannot read the tag ${tag} of ${repository}"
read -r kind sha <<< "$answer"
for _ in 1 2 3 4; do
	[[ ${kind:-} == tag ]] || break
	[[ ${sha:-} =~ ^[0-9a-f]{40}$ ]] || die "tag ${tag} names the tag object '${sha:-}', not a sha"
	answer=$(gh api "/repos/${repository}/git/tags/${sha}" --hostname github.com --jq '.object.type + " " + .object.sha') || die "cannot read the tag object ${sha} of ${tag}"
	read -r kind sha <<< "$answer"
done
[[ ${kind:-} == commit ]] || die "tag ${tag} does not peel to a commit (got '${answer}')"
commit=${sha:-}
[[ $commit =~ ^[0-9a-f]{40}$ ]] || die "tag ${tag} names the commit '${commit}', not a full sha"
# A release tag's commit is its version's release commit on a release line
# (the release line rule above says why): anything else is refused before
# the tag's tree is read.
# api PATH JQ
api() {
	gh api "$1" --hostname github.com --jq "$2"
}
release_tag_on_its_line api "$repository" "$tag" "$commit" || die "${tag} is not a release of ${repository}: its commit ${commit} is not that version's release commit on a release line"
signed=$(signed_commit_of api "$repository" "$commit") || die "cannot tell which commit ${tag}'s signatures name"

# _build-image.yml at that commit, read whole before anything is decided.
if ! content=$(gh api "/repos/${repository}/contents/.github/workflows/_build-image.yml?ref=${commit}" --hostname github.com --jq .content 2> "$errfile"); then
	err=$(< "$errfile")
	if [[ $err == *"Not Found (HTTP 404)"* ]]; then
		die "${tag} has no .github/workflows/_build-image.yml: v0.1.0 to v0.24.0 were signed in image.yml, and this script does not verify those releases"
	fi
	die "cannot read .github/workflows/_build-image.yml at ${tag} (${commit}): ${err}"
fi
[[ -n $content && $content != null ]] || die "the API returned no content ('${content}') for .github/workflows/_build-image.yml at ${tag}"
# BusyBox's base64 -d skips bytes outside the alphabet: the content is
# checked here so that one outside it is refused on every platform.
[[ $content =~ ^[A-Za-z0-9+/=[:space:]]+$ ]] || die "cannot decode .github/workflows/_build-image.yml at ${tag} from base64: its content holds a byte outside the base64 alphabet"
build=$(printf '%s\n' "$content" | base64 -d) || die "cannot decode .github/workflows/_build-image.yml at ${tag} from base64"
[[ -n $build ]] || die ".github/workflows/_build-image.yml at ${tag} decodes to nothing"

calls_signer=false
mentions_signer=false
has_jobs=false
signs_itself=false
while IFS= read -r line; do
	if [[ $line =~ $signer_call ]]; then
		calls_signer=true
	fi
	if [[ $line == *_sign-image* ]]; then
		mentions_signer=true
	fi
	if [[ $line =~ $jobs_key ]]; then
		has_jobs=true
	fi
	if [[ $line =~ $self_sign ]]; then
		signs_itself=true
	fi
done <<< "$build"

# The weaker identity needs positive evidence: a workflow that never names
# the signer and signs its images itself. Anything else this script cannot
# read is refused.
[[ $has_jobs == true ]] || die ".github/workflows/_build-image.yml at ${tag} has no top-level jobs: key: not a workflow this script reads"
if [[ $calls_signer == false && $mentions_signer == true ]]; then
	die ".github/workflows/_build-image.yml at ${tag} names _sign-image without a uses: line this script reads as a call: refusing to choose the weaker identity"
fi
if [[ $calls_signer == false && $signs_itself == false ]]; then
	die ".github/workflows/_build-image.yml at ${tag} neither calls the signer in a uses: line this script reads nor signs its images itself: refusing to choose the weaker identity"
fi

if [[ $calls_signer == true ]]; then
	identity="${workflows}/_sign-image.yml@refs/tags/${tag}"
	echo "verify-release-image: _build-image.yml at ${tag} calls _sign-image.yml: only the signer's identity is valid" >&2
else
	identity="${workflows}/_build-image.yml@refs/tags/${tag}"
	echo "verify-release-image: _build-image.yml at ${tag} does not call _sign-image.yml: the release predates the signer, its images carry the _build-image.yml identity" >&2
fi

cosign_env=(HOME=home)
for var in "${network_vars[@]}"; do
	[[ -z ${!var:-} ]] || cosign_env+=("${var}=${!var}")
done
clean_exec "${cosign_env[@]}" -- cosign verify "${image}@${digest}" \
	--certificate-identity "$identity" \
	--certificate-oidc-issuer "$issuer" \
	--certificate-github-workflow-repository "$repository" \
	--certificate-github-workflow-sha "$signed" \
	--certificate-github-workflow-ref "refs/tags/${tag}" >&2 ||
	die "${image}@${digest} carries no signature of ${identity} for ${signed}"

echo "${image}@${digest}"
