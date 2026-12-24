#!/usr/bin/env bash
# Delivers a branch of the source forge (GitHub) to a downstream forge (the
# PIC GitLab) with each new commit re-signed by the operator, so the
# downstream forge can verify it (docs/agents/workflow/pic-delivery.md).
#
# A replayed commit keeps the tree, the author, the author date and the
# message of its source commit, and ends with the line
# "GitHub-Commit: <source sha>". Its committer is the operator, and it is
# signed with the operator's OpenPGP key. Its parents are the target
# counterparts of the source parents, so merge commits replay too. A source
# tag on a delivered commit that the target lacks is recreated there: an
# annotated tag as an annotated tag signed by the operator, a lightweight tag
# as a lightweight tag.
#
# Every replayed object is checked again from the object database before the
# push. The push never forces and is atomic: a target branch that moved since
# the fetch, or a tag that appeared there, refuses the whole delivery.
#
# Usage: scripts/pic/deliver.sh [--push] [--source-remote NAME]
#          [--target-remote NAME] [--branch NAME] [--key KEY]
# Without --push it replays and verifies, and pushes nothing.
# Exit: 0 delivered, verified or nothing to deliver; 1 refused; 2 usage.
set -euo pipefail

# A replace ref would make every object read below answer for another one.
export GIT_NO_REPLACE_OBJECTS=1

readonly trailer=GitHub-Commit

die() {
	printf 'deliver: %s\n' "$*" >&2
	exit 1
}

usage() {
	printf '%s\n' "usage: scripts/pic/deliver.sh [--push] [--source-remote NAME] [--target-remote NAME] [--branch NAME] [--key KEY]" >&2
	exit 2
}

(( BASH_VERSINFO[0] >= 4 )) || die "bash >= 4 required (associative arrays), found $BASH_VERSION"

push=false
source_remote=origin
target_remote=pic
branch=main
key=
while (( $# )); do
	case $1 in
	--push) push=true ;;
	--source-remote | --target-remote | --branch | --key)
		(( $# >= 2 )) || usage
		case $1 in
		--source-remote) source_remote=$2 ;;
		--target-remote) target_remote=$2 ;;
		--branch) branch=$2 ;;
		--key) key=$2 ;;
		esac
		shift
		;;
	*) usage ;;
	esac
	shift
done

git rev-parse --git-dir >/dev/null || die "not inside a git repository"

glog() { git -c log.showSignature=false log "$@"; }

# raw_message prints the message of commit $1 exactly as stored.
raw_message() {
	local obj
	obj=$(git cat-file commit "$1"; printf x)
	obj=${obj%x}
	if [[ $obj != *$'\n\n'* ]]; then
		return 0
	fi
	printf '%s' "${obj#*$'\n\n'}"
}

# author_line prints the author header of commit $1 exactly as stored.
author_line() {
	local obj
	obj=$(git cat-file commit "$1")
	obj=${obj%%$'\n\n'*}
	grep -m1 '^author ' <<<"$obj"
}

# source_of prints the source sha a replayed commit $1 names on its last
# line, or nothing for a commit that is not a replay.
source_of() {
	local m line
	m=$(raw_message "$1")
	line=${m##*$'\n'}
	if [[ $line =~ ^$trailer:\ ([0-9a-f]{40}|[0-9a-f]{64})$ ]]; then
		printf '%s' "${BASH_REMATCH[1]}"
	fi
}

# --- The signer ------------------------------------------------------------

format=$(git config --get gpg.format || true)
[[ -z $format || $format == openpgp ]] || die "gpg.format=$format: only OpenPGP signing is supported"
gpg=$(git config --get gpg.openpgp.program || git config --get gpg.program || printf gpg)
key=${key:-$(git config --get user.signingkey || true)}
[[ -n $key ]] || die "no signing key: pass --key or set user.signingkey"

listing=$("$gpg" --batch --with-colons --fingerprint --list-secret-keys -- "$key" 2>/dev/null) ||
	die "no secret key matches '$key' in $gpg's keyring"
mapfile -t fprs < <(awk -F: '$1 == "sec" { want = 1; next } $1 == "fpr" && want { print $10; want = 0 }' <<<"$listing")
(( ${#fprs[@]} == 1 )) || die "'$key' matches ${#fprs[@]} secret keys: pass a fingerprint"
fpr=${fprs[0]}
mapfile -t emails < <(awk -F: '$1 == "uid" && $2 != "r" { s = $10; sub(/.*</, "", s); sub(/>.*/, "", s); print tolower(s) }' <<<"$listing")

ident=$(git var GIT_COMMITTER_IDENT)
committer_email=${ident##*<}
committer_email=${committer_email%%>*}
named=false
for e in "${emails[@]}"; do
	[[ $e == "${committer_email,,}" ]] && named=true
done
$named || die "committer email $committer_email is not a user id of key $fpr (${emails[*]}): the target forge would not verify the commits"

# --- Freeze both tips --------------------------------------------------------

git fetch --quiet --no-tags "$source_remote" "+refs/heads/$branch:refs/remotes/$source_remote/$branch" ||
	die "fetch $source_remote $branch failed"
git fetch --quiet --no-tags "$target_remote" "+refs/heads/$branch:refs/remotes/$target_remote/$branch" ||
	die "fetch $target_remote $branch failed: the target branch must exist (push the first mirror by hand)"
S=$(git rev-parse --verify --quiet "refs/remotes/$source_remote/$branch^{commit}") || die "no $source_remote/$branch"
P=$(git rev-parse --verify --quiet "refs/remotes/$target_remote/$branch^{commit}") || die "no $target_remote/$branch"

# to_target maps a source commit to its counterpart on the target: itself
# when the target holds the source commit as is, its replay otherwise.
declare -A to_target=()
while IFS=$'\t' read -r c src; do
	if [[ -n $src ]]; then
		to_target[$src]=$c
	else
		to_target[$c]=$c
	fi
done < <(glog --format='%H%x1f%B%x1e' "$P" | awk -v RS=$'\x1e' -v FS=$'\x1f' -v key="$trailer: " '
	{
		sub(/^\n/, "")
		if ($1 == "") next
		n = split($2, lines, "\n")
		last = ""
		for (i = n; i > 0; i--) if (lines[i] != "") { last = lines[i]; break }
		v = ""
		if (index(last, key) == 1) {
			v = substr(last, length(key) + 1)
			if (v !~ /^[0-9a-f]+$/ || (length(v) != 40 && length(v) != 64)) v = ""
		}
		print $1 "\t" v
	}')

G0=$(source_of "$P")
if [[ -z $G0 ]]; then
	G0=$P
	git merge-base --is-ancestor "$P" "$S" ||
		die "$target_remote/$branch $P is neither a replay nor a commit of $source_remote/$branch $S"
else
	git cat-file -e "$G0^{commit}" 2>/dev/null || die "$target_remote/$branch $P replays source commit $G0, which this repository lacks"
	git merge-base --is-ancestor "$G0" "$S" ||
		die "$G0, the last delivered commit, is not an ancestor of $source_remote/$branch $S: the source history was rewritten"
fi
[[ $(git rev-parse "$G0^{tree}") == "$(git rev-parse "$P^{tree}")" ]] ||
	die "$target_remote/$branch $P and the source commit $G0 it stands for hold different trees"

printf 'deliver: %s/%s %s stands for %s; %s/%s is %s\n' "$target_remote" "$branch" "${P:0:12}" "${G0:0:12}" "$source_remote" "$branch" "${S:0:12}"

# --- Replay ------------------------------------------------------------------

mapfile -t todo < <(git rev-list --reverse --topo-order "$G0..$S")
src_list=()
new_list=()
for c in "${todo[@]}"; do
	[[ -z $(source_of "$c") ]] || die "source commit $c already ends with a $trailer line: its replay would be ambiguous"
	obj=$(git cat-file commit "$c"; printf x)
	obj=${obj%x}
	headers=${obj%%$'\n\n'*}
	grep -q '^encoding ' <<<"$headers" && die "source commit $c declares a non-UTF-8 encoding"
	author=$(grep -m1 '^author ' <<<"$headers")
	author=${author#author }
	tz=${author##* }
	rest=${author% *}
	ts=${rest##* }
	rest=${rest% *}
	email=${rest##*<}
	email=${email%>}
	name=${rest% <*}
	pargs=()
	for p in $(glog -1 --format=%P "$c"); do
		[[ -n ${to_target[$p]:-} ]] || die "parent $p of $c has no counterpart on $target_remote/$branch"
		pargs+=(-p "${to_target[$p]}")
	done
	m=$(raw_message "$c")
	while [[ $m == *$'\n' ]]; do m=${m%$'\n'}; done
	last=${m##*$'\n'}
	if [[ -z $m ]]; then
		msg="$trailer: $c"$'\n'
	elif [[ $last =~ ^[A-Za-z0-9-]+:\  ]]; then
		msg="$m"$'\n'"$trailer: $c"$'\n'
	else
		msg="$m"$'\n\n'"$trailer: $c"$'\n'
	fi
	tree=$(git rev-parse "$c^{tree}")
	n=$(printf '%s' "$msg" | GIT_AUTHOR_NAME=$name GIT_AUTHOR_EMAIL=$email GIT_AUTHOR_DATE="$ts $tz" \
		git commit-tree "$tree" "${pargs[@]}" -S"$key" -F -) || die "commit-tree for $c failed"
	to_target[$c]=$n
	src_list+=("$c")
	new_list+=("$n")
	printf 'deliver: replay %s -> %s %s\n' "${c:0:12}" "${n:0:12}" "$(glog -1 --format=%s "$c")"
done
tip=${to_target[$S]}

# --- Tags --------------------------------------------------------------------

declare -A src_obj=() src_peel=() tgt_obj=() tgt_peel=()
while read -r oid ref; do
	name=${ref#refs/tags/}
	if [[ $name == *'^{}' ]]; then src_peel[${name%'^{}'}]=$oid; else src_obj[$name]=$oid; fi
done < <(git ls-remote --tags "$source_remote")
while read -r oid ref; do
	name=${ref#refs/tags/}
	if [[ $name == *'^{}' ]]; then tgt_peel[${name%'^{}'}]=$oid; else tgt_obj[$name]=$oid; fi
done < <(git ls-remote --tags "$target_remote")

tag_names=()
tag_objs=()
tag_commits=()
skipped=0
while IFS= read -r name; do
	[[ -n $name ]] || continue
	obj=${src_obj[$name]}
	peel=${src_peel[$name]:-$obj}
	want=${to_target[$peel]:-}
	if [[ -z $want ]]; then
		skipped=$((skipped + 1))
		continue
	fi
	if [[ -n ${tgt_obj[$name]:-} ]]; then
		have=${tgt_peel[$name]:-${tgt_obj[$name]}}
		[[ $have == "$want" ]] || die "tag $name is on $target_remote at $have, its delivered commit is $want"
		continue
	fi
	if [[ $peel == "$obj" ]]; then
		tag_names+=("$name")
		tag_objs+=("$want")
		tag_commits+=("$want")
		printf 'deliver: tag %s -> %s (lightweight)\n' "$name" "${want:0:12}"
		continue
	fi
	git cat-file -e "$obj" 2>/dev/null ||
		git fetch --quiet --no-tags --no-write-fetch-head "$source_remote" "refs/tags/$name" ||
		die "fetch tag $name from $source_remote failed"
	[[ $(git cat-file -t "$obj") == tag ]] || die "tag $name: $obj is not a tag object"
	raw=$(git cat-file tag "$obj"; printf x)
	raw=${raw%x}
	theaders=${raw%%$'\n\n'*}
	{ grep -qx "object $peel" <<<"$theaders" && grep -qx 'type commit' <<<"$theaders"; } ||
		die "tag $name does not tag commit $peel directly"
	tmsg=
	if [[ $raw == *$'\n\n'* ]]; then
		tmsg=$(printf '%s' "${raw#*$'\n\n'}" | awk '/^-----BEGIN (PGP SIGNATURE|SSH SIGNATURE|SIGNED MESSAGE)-----$/ { exit } { print }'; printf x)
		tmsg=${tmsg%x}
	fi
	payload="object $want"$'\n'"type commit"$'\n'"tag $name"$'\n'"tagger $ident"$'\n\n'"$tmsg"
	sig=$(printf '%s' "$payload" | "$gpg" -bsau "$key") || die "signing tag $name failed"
	tobj=$(printf '%s%s\n' "$payload" "$sig" | git mktag) || die "mktag for tag $name failed"
	tag_names+=("$name")
	tag_objs+=("$tobj")
	tag_commits+=("$want")
	printf 'deliver: tag %s -> %s (signed %s)\n' "$name" "${want:0:12}" "${tobj:0:12}"
done < <(printf '%s\n' "${!src_obj[@]}" | LC_ALL=C sort)

# --- Verify what was written, from the object database -----------------------

failures=()
fail() { failures+=("$*"); }

# signed_by checks that object $2 of kind $1 (commit|tag) carries a good
# OpenPGP signature by the delivery key.
signed_by() {
	local out line
	if ! out=$(git "verify-$1" --raw "$2" 2>&1); then
		fail "$1 $2: signature does not verify"
		return
	fi
	mapfile -t line < <(awk '$2 == "VALIDSIG" { print $3 " " $NF }' <<<"$out")
	if (( ${#line[@]} != 1 )); then
		fail "$1 $2: ${#line[@]} valid signatures, want 1"
		return
	fi
	[[ " ${line[0]} " == *" $fpr "* ]] || fail "$1 $2: signed by ${line[0]}, not by $fpr"
}

for i in "${!src_list[@]}"; do
	c=${src_list[i]}
	n=${new_list[i]}
	[[ $(git cat-file -t "$n") == commit ]] || { fail "replay $n of $c is not a commit"; continue; }
	[[ $(git rev-parse "$n^{tree}") == "$(git rev-parse "$c^{tree}")" ]] || fail "replay $n of $c: tree differs"
	want_parents=
	for p in $(glog -1 --format=%P "$c"); do want_parents+="${to_target[$p]} "; done
	[[ "$(glog -1 --format=%P "$n") " == "$want_parents" ]] || fail "replay $n of $c: parents are not the target counterparts"
	[[ $(author_line "$n") == "$(author_line "$c")" ]] ||
		fail "replay $n of $c: author line differs"
	[[ $(source_of "$n") == "$c" ]] || fail "replay $n of $c: last line does not name $c"
	m=$(raw_message "$c")
	while [[ $m == *$'\n' ]]; do m=${m%$'\n'}; done
	[[ $(raw_message "$n") == "$m"* ]] || fail "replay $n of $c: message is not the source message"
	[[ $(glog -1 --format='%ce' "$n") == "$committer_email" ]] || fail "replay $n of $c: committer is not $committer_email"
	signed_by commit "$n"
done
if (( ${#src_list[@]} )); then
	[[ $(git rev-parse "$tip^{tree}") == "$(git rev-parse "$S^{tree}")" ]] || fail "new tip $tip does not hold $source_remote/$branch's tree"
	git merge-base --is-ancestor "$P" "$tip" || fail "new tip $tip does not descend from $target_remote/$branch $P"
fi
for i in "${!tag_names[@]}"; do
	name=${tag_names[i]}
	tobj=${tag_objs[i]}
	[[ $tobj == "${tag_commits[i]}" ]] && continue
	raw=$(git cat-file tag "$tobj")
	theaders=${raw%%$'\n\n'*}
	grep -qx "object ${tag_commits[i]}" <<<"$theaders" || fail "tag $name: $tobj does not point at ${tag_commits[i]}"
	grep -qx "tag $name" <<<"$theaders" || fail "tag $name: $tobj carries another name"
	signed_by tag "$tobj"
done
if (( ${#failures[@]} )); then
	printf 'deliver: verification failed, nothing pushed:\n' >&2
	printf '  %s\n' "${failures[@]}" >&2
	exit 1
fi

# --- Push ----------------------------------------------------------------------

refspecs=()
[[ $tip != "$P" ]] && refspecs+=("$tip:refs/heads/$branch")
for i in "${!tag_names[@]}"; do
	refspecs+=("${tag_objs[i]}:refs/tags/${tag_names[i]}")
done
printf 'deliver: verified %d commits and %d tags; %d source tags are not on the delivered history\n' \
	"${#src_list[@]}" "${#tag_names[@]}" "$skipped"
if (( ${#refspecs[@]} == 0 )); then
	printf 'deliver: nothing to deliver\n'
	exit 0
fi
if ! $push; then
	printf 'deliver: dry run, nothing pushed (pass --push to deliver)\n'
	exit 0
fi
git push --atomic --quiet "$target_remote" "${refspecs[@]}" || die "push to $target_remote refused"
printf 'deliver: pushed %s to %s/%s\n' "${tip:0:12}" "$target_remote" "$branch"
