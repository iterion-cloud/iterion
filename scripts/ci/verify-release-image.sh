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
#   PACKAGE  iterion, iterion-runner-devbox or iterion-sandbox-<variant>
#            (slim, full, sec, browser, rgaa)
#
# The identity is structural, read from the tag's tree, never from a version
# number:
#   - `_build-image.yml` at the tag's commit has a `uses:` line calling
#     `./.github/workflows/_sign-image.yml`: the images carry the signer's
#     identity, `_sign-image.yml@refs/tags/<tag>`, and no other is valid;
#   - `_build-image.yml` is a workflow (a top-level `jobs:` key) that never
#     names `_sign-image`: the release predates the signer and its images
#     carry `_build-image.yml@refs/tags/<tag>`;
#   - `_build-image.yml` names `_sign-image` without a `uses:` line this
#     script reads as a call, has no top-level `jobs:` key, or its content
#     is empty, `null` or not base64: refused, the weaker identity needs
#     positive evidence;
#   - `_build-image.yml` is missing (v0.1.0 to v0.24.0, signed in
#     `image.yml`): refused, this script does not verify those releases.
# Every verify also pins the issuer, the repository, the tag's commit and
# the tag ref: the identity names the called workflow, not its caller, and
# cosign reads an empty pin as no pin. Every read that fails stops the
# script; a failed read is never taken as an answer. The repository pin
# refuses the releases built under SocialGouv/iterion, v7.55.0 and before:
# their certificates name the repository as it was then.
#
# Output: one line on stdout, `ghcr.io/iterion-cloud/<package>@<digest>`,
# the digest verified, which is the one to pin. Everything else goes to
# stderr. Exit code: 0 once cosign verified that digest, 1 otherwise.
set -euo pipefail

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

die() {
	echo "verify-release-image: $*" >&2
	exit 1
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
[[ $package =~ ^(iterion|iterion-runner-devbox|iterion-sandbox-(slim|full|sec|browser|rgaa))$ ]] || die "package '${package}' is not a release package (iterion, iterion-runner-devbox, iterion-sandbox-slim|full|sec|browser|rgaa)"

gh auth status --hostname github.com --active > /dev/null 2>&1 || die "gh is not authenticated: run 'gh auth login' first; the API answers an unauthenticated read with an error, which this script refuses to read as an answer"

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

# _build-image.yml at that commit, read whole before anything is decided.
errfile=$(mktemp)
trap 'rm -f -- "$errfile"' EXIT
if ! content=$(gh api "/repos/${repository}/contents/.github/workflows/_build-image.yml?ref=${commit}" --hostname github.com --jq .content 2> "$errfile"); then
	err=$(< "$errfile")
	if [[ $err == *"Not Found (HTTP 404)"* ]]; then
		die "${tag} has no .github/workflows/_build-image.yml: v0.1.0 to v0.24.0 were signed in image.yml, and this script does not verify those releases"
	fi
	die "cannot read .github/workflows/_build-image.yml at ${tag} (${commit}): ${err}"
fi
[[ -n $content && $content != null ]] || die "the API returned no content ('${content}') for .github/workflows/_build-image.yml at ${tag}"
build=$(printf '%s\n' "$content" | base64 -d) || die "cannot decode .github/workflows/_build-image.yml at ${tag} from base64"
[[ -n $build ]] || die ".github/workflows/_build-image.yml at ${tag} decodes to nothing"

calls_signer=false
mentions_signer=false
has_jobs=false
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
done <<< "$build"

# The weaker identity needs positive evidence: a workflow that never names
# the signer. Anything else this script cannot read is refused.
[[ $has_jobs == true ]] || die ".github/workflows/_build-image.yml at ${tag} has no top-level jobs: key: not a workflow this script reads"
if [[ $calls_signer == false && $mentions_signer == true ]]; then
	die ".github/workflows/_build-image.yml at ${tag} names _sign-image without a uses: line this script reads as a call: refusing to choose the weaker identity"
fi

if [[ $calls_signer == true ]]; then
	identity="${workflows}/_sign-image.yml@refs/tags/${tag}"
	echo "verify-release-image: _build-image.yml at ${tag} calls _sign-image.yml: only the signer's identity is valid" >&2
else
	identity="${workflows}/_build-image.yml@refs/tags/${tag}"
	echo "verify-release-image: _build-image.yml at ${tag} does not call _sign-image.yml: the release predates the signer, its images carry the _build-image.yml identity" >&2
fi

cosign verify "${image}@${digest}" \
	--certificate-identity "$identity" \
	--certificate-oidc-issuer "$issuer" \
	--certificate-github-workflow-repository "$repository" \
	--certificate-github-workflow-sha "$commit" \
	--certificate-github-workflow-ref "refs/tags/${tag}" >&2 ||
	die "${image}@${digest} carries no signature of ${identity} for ${commit}"

echo "${image}@${digest}"
