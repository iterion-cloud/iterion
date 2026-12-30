#!/usr/bin/env bash
# Authenticates CLI binaries of an iterion-cloud/iterion release by their
# cosign signatures. A consumer outside release.yml that trusts a CLI binary
# goes through it (ADR-188, T0.2): the Homebrew tap's writer,
# scripts/update-brew-tap.sh, today; the images and the desktop packages once
# their slices consume the CLI; the public install.sh still compares the
# sidecar (#4423). A `.sha256` sidecar is never a proof: it is
# not signed, and whoever can replace a release asset can replace the binary
# and its sidecar together. internal/ciguard/release_cli_verify_test.go runs
# THIS script over fake gh and cosign.
#
# Usage: scripts/ci/verify-release-cli.sh TAG DIR BINARY...
#   TAG     a release tag, vX.Y.Z
#   DIR     a directory holding each BINARY with BINARY.sig and BINARY.pem,
#           as the release attaches them
#   BINARY  a CLI target release.yml signs, each named once:
#           iterion-linux-amd64, iterion-linux-arm64, iterion-darwin-amd64,
#           iterion-darwin-arm64, iterion-windows-amd64.exe,
#           iterion-windows-arm64.exe
#
# Requires gh, with GH_TOKEN (or GITHUB_TOKEN) exported, cosign and sha256sum.
#
# Each binary must carry a signature by release.yml run at the tag itself:
# `cosign verify-blob` takes the exact identity
# `https://github.com/iterion-cloud/iterion/.github/workflows/release.yml@refs/tags/<tag>`
# and pins the issuer, the repository, the tag's commit (or the original a
# re-signed copy names, signed_commit_of below) and the tag ref;
# cosign reads an empty pin as no pin, so every pin is checked first. The
# repository pin refuses the releases built under SocialGouv/iterion,
# v7.55.0 and before: their certificates name the repository as it was then.
# The tag's commit is read from the API, a tag object peeled to its commit;
# a read that fails stops the script, it is never taken as an answer. That
# commit must be the release commit of the tag's version on a release line
# (the release line rule below): whoever creates a v* tag chooses the commit
# whose release.yml signs, so any other tag is refused before cosign runs.
#
# What cosign verifies is a private copy: each BINARY, .sig and .pem is copied
# into a directory this script creates and works in, then hashed and verified
# there by a name relative to it. cosign reads a path its own way (a path
# shaped as a URL is fetched, `..` is cleaned as text), DIR may change while
# the script runs, and TMPDIR's entries may be renamed; none of it reaches the
# copy.
#
# The caller's environment never reaches cosign, nor gh, whose answer is the
# commit pin. Every flag cosign does not
# receive reads COSIGN_<FLAG> (options.BindViper: a certificate chain, an
# identity regexp, skipping the transparency log), and its roots read
# SIGSTORE_* and TUF_*. cosign runs under `env -i`, in the private directory,
# with PATH, a HOME of its own (its TUF metadata fetched afresh from the root
# cosign embeds, never a cache the caller seeded) and, when set, the proxy
# variables alone: a proxy only tunnels TLS, which cosign checks against the
# system's roots. A TLS root variable (SSL_CERT_FILE, SSL_CERT_DIR) never
# reaches it: cosign takes Rekor's online answer on the strength of that TLS,
# and checks a certificate without an embedded SCT against the system roots
# Go reads, so such a variable changes what it trusts. A COSIGN_*, SIGSTORE_*
# or TUF_* variable in the caller's environment stops the script rather than
# being dropped in silence.
#
# A signature binds the bytes to release.yml at the tag, not to a platform:
# every blob release.yml signed at that tag verifies under any of the six
# names. A swapped name installs a binary that does not run on its platform,
# a refusal of service like a deleted asset; it never installs bytes
# release.yml did not sign.
#
# Output: one line per BINARY on stdout, in argument order,
# `<sha256>  <BINARY>` (sha256sum's format): the hash of the copy cosign
# verified, read before and after the verification and required equal.
# Nothing reaches stdout until every BINARY verified; everything else goes to
# stderr. Exit code: 0 once every BINARY verified, 1 otherwise.
set -euo pipefail
# An exported CDPATH makes `cd` print where it went, into what a command
# substitution captures, and resolve a relative DIR against other trees.
unset CDPATH

readonly repository=iterion-cloud/iterion
readonly issuer=https://token.actions.githubusercontent.com
readonly signer="https://github.com/${repository}/.github/workflows/release.yml"
readonly cli_target='^iterion-((linux|darwin)-(amd64|arm64)|windows-(amd64|arm64)\.exe)$'
# What cosign's environment may carry besides PATH and its HOME: the proxy
# that tunnels its TLS, never a trust root.
readonly network_vars=(HTTPS_PROXY HTTP_PROXY NO_PROXY https_proxy http_proxy no_proxy)

die() {
	echo "verify-release-cli: $*" >&2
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
#   - no merged pull request brought it: the flow writes its commit through
#     the release app's bypass, never a pull request. Carried by main means
#     written as main's ruleset allows — a squash-merged pull request with
#     its required checks, an admin's merge of one before them
#     (docs/merge-policy.md), or the release app's bypass (ADR-189) — not
#     approved by a person, so a release-shaped pull request a writer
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
		echo "release-tag-on-line: ${tag} names ${commit} on ${carrier}, which a merged pull request brought (${merged}): the release flow writes its commit through the release app, never through a pull request" >&2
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

# clean_exec NAME=VALUE... -- COMMAND ARG...: runs COMMAND under `env -i`
# with PATH and the pairs given before `--`. The values travel on file
# descriptor 3, written by a builtin, never on a command line: every local
# account can read /proc/PID/cmdline, where a token or a proxy's credentials
# would show.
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

# sha256_of FILE prints FILE's sha256 alone. The hash reads stdin, so no
# file name reaches sha256sum's output and its escaping.
sha256_of() {
	local sum
	sum=$(sha256sum < "$1") || die "cannot hash $1"
	sum=${sum%% *}
	[[ $sum =~ ^[0-9a-f]{64}$ ]] || die "sha256sum printed '${sum}' for $1, not a sha256"
	printf '%s\n' "$sum"
}

while IFS= read -r var; do
	case $var in
	COSIGN_* | SIGSTORE_* | TUF_*) die "${var} is set: cosign would read it as one of its flags or roots; unset it, a release is verified with this script's pins against the public Sigstore roots" ;;
	esac
done < <(compgen -e)

[[ $# -ge 3 ]] || die "usage: verify-release-cli.sh TAG DIR BINARY... (got $# arguments)"
tag=$1
dir=$2
shift 2
[[ $tag =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || die "tag '${tag}' is not a release tag vX.Y.Z"
[[ -d $dir ]] || die "'${dir}' is not a directory"
# DIR as an absolute, resolved path: the script works from its private
# directory below, and copies from DIR the way the kernel resolves it. A
# relative DIR is taken from the working directory, `./` first, so that a
# directory named `-` is not `cd`'s previous directory.
[[ $dir == /* ]] || dir="./${dir}"
dir=$(cd -P -- "$dir" && pwd -P) || die "cannot resolve the directory '${dir}'"

seen=" "
for name in "$@"; do
	[[ $name =~ $cli_target ]] || die "'${name}' is not a CLI binary release.yml signs"
	[[ $seen != *" ${name} "* ]] || die "${name} is named twice"
	seen+="${name} "
	for file in "${dir}/${name}" "${dir}/${name}.sig" "${dir}/${name}.pem"; do
		[[ -f $file && ! -L $file ]] || die "${file} is missing or not a regular file"
	done
done

# The private directory. The script enters it once, checks that it is the
# empty directory mktemp made and that this account owns it, and from then on
# reaches it only as its working directory: every copy, hash, gh and cosign
# run and the cleanup use names relative to it. Whoever can rename entries of
# TMPDIR cannot swap it under the script, since the working directory is the
# directory, not its path.
work=$(mktemp -d "${TMPDIR:-/tmp}/verify-release-cli.XXXXXXXX") || die "cannot create a private directory"
cd -P -- "$work" || die "cannot enter the private directory ${work}"
[[ ${PWD##*/} == "${work##*/}" && -O . && -z $(ls -A) ]] || die "the working directory '${PWD}' is not the empty private directory mktemp made (${work})"
work=$PWD

# cleanup removes, by name, only the files this script copied, then the HOMEs
# it gave gh and cosign, which hold what they wrote, all relative to the
# working directory; the directory itself goes only while its path still
# names it. The list is the script's own: an EXIT trap run from `die` sees
# die's arguments as "$@".
copied=()
cleanup() {
	local file
	for file in ${copied[@]+"${copied[@]}"}; do
		rm -f -- "./${file}"
	done
	rm -rf -- ./home ./gh-home
	if [[ $work -ef . ]]; then
		cd / && rmdir -- "$work" && return
	fi
	echo "verify-release-cli: left ${work} behind" >&2
}
trap cleanup EXIT
mkdir -- home gh-home || die "cannot create gh's and cosign's HOMEs in ${work}"

# gh runs as cosign does, on PATH, a HOME of its own, the token it reads the
# API with and the proxy variables: the commit it returns is a pin, so no TLS
# root, configuration (GH_CONFIG_DIR, a config's http_unix_socket or
# api_host) or other variable of the caller reaches it. Export GH_TOKEN to run
# this script outside a workflow (`GH_TOKEN=$(gh auth token)`).
gh_env=(HOME=gh-home)
cosign_env=(HOME=home)
for var in "${network_vars[@]}"; do
	if [[ -n ${!var:-} ]]; then
		gh_env+=("${var}=${!var}")
		cosign_env+=("${var}=${!var}")
	fi
done
for var in GH_TOKEN GITHUB_TOKEN; do
	[[ -z ${!var:-} ]] || gh_env+=("${var}=${!var}")
done
# api PATH JQ
api() {
	clean_exec "${gh_env[@]}" -- gh api "$1" --hostname github.com --jq "$2"
}
readonly object_jq='.object.type + " " + .object.sha'

# The tag's commit: the ref names a commit (lightweight tag) or a tag object
# (annotated tag), which is peeled until it names a commit.
answer=$(api "/repos/${repository}/git/ref/tags/${tag}" "$object_jq") || die "cannot read the tag ${tag} of ${repository}"
read -r kind sha <<< "$answer"
for _ in 1 2 3 4; do
	[[ ${kind:-} == tag ]] || break
	[[ ${sha:-} =~ ^[0-9a-f]{40}$ ]] || die "tag ${tag} names the tag object '${sha:-}', not a sha"
	answer=$(api "/repos/${repository}/git/tags/${sha}" "$object_jq") || die "cannot read the tag object ${sha} of ${tag}"
	read -r kind sha <<< "$answer"
done
[[ ${kind:-} == commit ]] || die "tag ${tag} does not peel to a commit (got '${answer}')"
commit=${sha:-}
[[ $commit =~ ^[0-9a-f]{40}$ ]] || die "tag ${tag} names the commit '${commit}', not a full sha"
# A release tag's commit is its version's release commit on a release line
# (the release line rule above says why): anything else is refused before
# cosign runs.
release_tag_on_its_line api "$repository" "$tag" "$commit" || die "${tag} is not a release of ${repository}: its commit ${commit} is not that version's release commit on a release line"
signed=$(signed_commit_of api "$repository" "$commit") || die "cannot tell which commit ${tag}'s signatures name"

identity="${signer}@refs/tags/${tag}"
lines=()
for name in "$@"; do
	for suffix in "" .sig .pem; do
		copied+=("${name}${suffix}")
		cp -- "${dir}/${name}${suffix}" "./${name}${suffix}" || die "cannot copy ${dir}/${name}${suffix}"
	done
	file="./${name}"
	before=$(sha256_of "$file")
	clean_exec "${cosign_env[@]}" -- cosign verify-blob "$file" \
		--certificate "${file}.pem" \
		--signature "${file}.sig" \
		--certificate-identity "$identity" \
		--certificate-oidc-issuer "$issuer" \
		--certificate-github-workflow-repository "$repository" \
		--certificate-github-workflow-sha "$signed" \
		--certificate-github-workflow-ref "refs/tags/${tag}" >&2 ||
		die "${name} carries no signature of ${identity} for ${signed}"
	after=$(sha256_of "$file")
	[[ $after == "$before" ]] || die "${name} changed while cosign verified it (${before} before, ${after} after)"
	lines+=("${before}  ${name}")
	echo "verify-release-cli: ${name}: signed by release.yml at ${tag} (${signed}), sha256 ${before}" >&2
done

printf '%s\n' "${lines[@]}"
