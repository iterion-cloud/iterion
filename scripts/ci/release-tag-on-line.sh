# shellcheck shell=bash
# Sourced by scripts/ci/verify-release-cli.sh and
# scripts/ci/verify-release-image.sh: the rule both apply to a release tag's
# commit before cosign judges anything signed at that tag (#4427).
#
# A signature of release.yml (or _sign-image.yml) at refs/tags/<tag> proves
# the workflow as committed at the tag, run on the tag's commit: whoever
# creates a v* tag chooses that commit, and with it the workflow that signs.
# A tag is therefore taken as a release only when its commit is one:
#   - carried by a release line: main, or the tag's maintenance line
#     release/vX, whose ruleset mirrors main's before it exists
#     (docs/agents/workflow/release-line.md). The compare API answers
#     `behind` or `identical` for refs/heads/LINE...COMMIT when LINE carries
#     COMMIT — the branch named in full, since a tag named `main` or
#     `release/vX`, which no ruleset covers, would otherwise stand in for it;
#     a line that does not exist answers 404 and carries nothing;
#   - at the tag's version: its package.json carries X.Y.Z, as the release
#     commit the release flow writes does. A commit main carries under
#     another version is an older tree, whose workflow would sign old code
#     under a new name.
#
# release_tag_on_its_line API REPOSITORY TAG COMMIT
#   API         the caller's function `API PATH JQ`: gh api PATH --hostname
#               github.com --jq JQ, in the caller's own environment frontier
#   REPOSITORY  owner/name (held in `repo`: the callers' `repository` is
#               readonly, and a local of that name fails)
#   TAG         vX.Y.Z, already validated by the caller
#   COMMIT      the full sha TAG peels to
# Returns 0 when COMMIT is TAG's release, and says so on stderr; prints the
# reason on stderr and returns 1 otherwise, a read that fails included.
release_tag_on_its_line() {
	local api=$1 repo=$2 tag=$3 commit=$4
	local version=${tag#v} line status carrier="" carried
	local lines=(main "release/v${version%%.*}")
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
		echo "release-tag-on-line: ${tag} names ${commit}, which neither ${lines[*]} carries (a line that cannot be read carries nothing): a tag on a commit no release line carries is not a release" >&2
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
	echo "release-tag-on-line: ${tag} names ${commit}, carried by ${carrier} at version ${version}" >&2
}
