#!/usr/bin/env bash
# Delivers a branch of the source forge (GitHub) to a downstream forge (the
# PIC GitLab) with each new commit re-signed by the operator, so the
# downstream forge can verify it (docs/pic-delivery.md).
#
# A replay is written byte by byte: the source commit's tree and author line
# as stored, its message without trailing blank lines followed by the line
# "GitHub-Commit: <source sha>", the operator as committer, the target
# counterparts of the source parents, and an OpenPGP signature by the
# operator's key. A source tag on a delivered commit that the target lacks is
# recreated there: an annotated tag as an annotated tag signed by the
# operator, a lightweight tag as a lightweight tag.
#
# The target tip is trusted in one of three forms: the exact commit this
# clone recorded (the local config key pic-delivery.<remote>/<branch>.tip,
# written after each push, or by the operator; no fetch writes there), an original source commit, or a replay that
# passes the same checks and carries a signature that verifies now, over a
# strong digest, by the delivery key or a key passed with --accept-key. No
# signature is ever forgiven: a tip whose key has since expired is trusted by
# its identity with the record, not by its signature. A signature covers its
# parents' hashes, so a trusted tip vouches for the whole target history.
# The record also refuses a target tip that does not descend from it, or a
# GitHub commit pushed after it; --accept-tip <sha> lifts those two refusals
# for that exact tip, and nothing else. Every replayed object is checked
# again from the object database before the push. The push is atomic, never follows
# tags, and leases the target branch on the tip read at the start: a branch
# that moved since, in any direction, refuses the whole delivery.
#
# Usage: scripts/pic/deliver.sh [--push] [--source-remote NAME]
#          [--target-remote NAME] [--branch NAME] [--key KEY]
#          [--accept-key FINGERPRINT]... [--accept-tip SHA]
#          [--allow-weak-key] [--no-tags]
# Without --push it replays and verifies, and pushes nothing.
# Exit: 0 delivered, verified or nothing to deliver; 1 refused; 2 usage.
set -euo pipefail

# A replace ref would make every object read below answer for another one.
export GIT_NO_REPLACE_OBJECTS=1
# Objects are bytes: a UTF-8 locale makes grep drop a non-UTF-8 line.
export LC_ALL=C

readonly trailer=GitHub-Commit
readonly markers=("-----BEGIN PGP SIGNATURE-----" "-----BEGIN PGP MESSAGE-----" "-----BEGIN SIGNED MESSAGE-----" "-----BEGIN SSH SIGNATURE-----")

die() {
	printf 'deliver: %s\n' "$*" >&2
	exit 1
}

warn() {
	printf 'deliver: warning: %s\n' "$*" >&2
}

usage() {
	printf '%s\n' "usage: scripts/pic/deliver.sh [--push] [--source-remote NAME] [--target-remote NAME] [--branch NAME] [--key KEY] [--accept-key FINGERPRINT]... [--accept-tip SHA] [--allow-weak-key] [--no-tags]" >&2
	exit 2
}

(( BASH_VERSINFO[0] > 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] >= 4) )) ||
	die "bash >= 4.4 required, found $BASH_VERSION"

push=false
allow_weak=false
no_tags=false
accept_tip=
source_remote=origin
target_remote=pic
branch=main
key=
accept=()
while (( $# )); do
	case $1 in
	--push) push=true ;;
	--allow-weak-key) allow_weak=true ;;
	--no-tags) no_tags=true ;;
	--source-remote | --target-remote | --branch | --key | --accept-key | --accept-tip)
		(( $# >= 2 )) || usage
		case $1 in
		--source-remote) source_remote=$2 ;;
		--target-remote) target_remote=$2 ;;
		--branch) branch=$2 ;;
		--key) key=$2 ;;
		--accept-key)
			[[ $2 =~ ^([0-9A-Fa-f]{40}|[0-9A-Fa-f]{64})$ ]] || die "--accept-key wants a full fingerprint, got '$2'"
			accept+=("${2^^}")
			;;
		--accept-tip)
			[[ $2 =~ ^[0-9a-f]{40}$ ]] || die "--accept-tip wants a full commit sha, got '$2'"
			accept_tip=$2
			;;
		esac
		shift
		;;
	*) usage ;;
	esac
	shift
done

git rev-parse --git-dir >/dev/null || die "not inside a git repository"
[[ $(git rev-parse --is-shallow-repository) == false ]] ||
	die "shallow repository: parents past its boundary are invisible; deliver from a full clone"
grafts=${GIT_GRAFT_FILE:-$(git rev-parse --git-path info/grafts)}
[[ ! -s $grafts ]] || die "$grafts rewrites parents: deliver from a repository without grafts"
[[ $(git rev-parse --show-object-format) == sha1 ]] ||
	die "a SHA-256 repository signs commits under gpgsig-sha256, which this script does not write"
[[ $(git config --type=bool --get "remote.$target_remote.mirror" || true) != true ]] ||
	die "remote.$target_remote.mirror is set: a mirror push cannot take the delivery's refspecs; unset it"
git check-ref-format "refs/remotes/$target_remote/$branch" || die "'$target_remote' and '$branch' do not make a valid ref name"
# The record lives in the repository's own config: a ref would be one a
# fetch, a mirror refspec or a tag of the same name could write or shadow.
markkey=pic-delivery.$target_remote/$branch.tip

glog() { git -c log.showSignature=false log "$@"; }

# printable drops the control characters a subject or a tag name could carry
# to the operator's terminal: C0, DEL, and C1 as UTF-8 encodes it.
printable() { tr -d '\000-\037\177' <<<"$1" | sed $'s/\xc2[\x80-\x9f]/?/g'; }

# load sets the variable named $1 to object $3 of kind $2, exactly as
# stored: a command substitution alone would drop its final newlines.
load() {
	local -n _out=$1
	_out=$(git cat-file "$2" "$3"; printf x)
	_out=${_out%x}
}

# has_nul tells whether object $2 of kind $1 holds a NUL byte, which a shell
# variable cannot carry.
has_nul() {
	local n
	n=$(git cat-file "$1" "$2" | LC_ALL=C tr -dc '\000' | wc -c)
	(( n > 0 ))
}

headers_of() { printf '%s' "${1%%$'\n\n'*}"; }

message_of() {
	if [[ $1 == *$'\n\n'* ]]; then
		printf '%s' "${1#*$'\n\n'}"
	fi
}

# source_of prints the source sha a replay names on its last line, or
# nothing.
source_of() {
	local obj m line
	load obj commit "$1"
	# $(...) drops the trailing newlines: the message without its
	# trailing blank lines.
	m=$(message_of "$obj")
	line=${m##*$'\n'}
	if [[ $line =~ ^$trailer:\ ([0-9a-f]{40})$ ]]; then
		printf '%s' "${BASH_REMATCH[1]}"
	fi
}

# replay_message prints the message of the replay of $2, whose message
# without trailing blank lines is $1 (as $(message_of ...) gives it): the trailer line joins a final trailer
# block, and is a paragraph of its own otherwise.
replay_message() {
	local m=$1 line="$trailer: $2" para joined=false l
	if [[ -z $m ]]; then
		printf '%s\n' "$line"
		return
	fi
	if [[ $m == *$'\n\n'* ]]; then
		para=${m##*$'\n\n'}
		joined=true
		while IFS= read -r l; do
			[[ $l =~ ^[A-Za-z0-9][A-Za-z0-9-]*:\ . ]] || joined=false
		done <<<"$para"
	fi
	if $joined; then
		printf '%s\n%s\n' "$m" "$line"
	else
		printf '%s\n\n%s\n' "$m" "$line"
	fi
}

# strip_signature prints a tag message without its signature: everything
# before the LAST line that starts a signature block, as git's
# parse_signed_buffer() cuts it.
strip_signature() {
	local m=$1 cut=-1 pfx rest
	for pfx in "${markers[@]}"; do
		if [[ $m == "$pfx"* ]] && (( cut < 0 )); then cut=0; fi
		rest=${m%$'\n'"$pfx"*}
		if [[ $rest != "$m" ]] && (( ${#rest} + 1 > cut )); then cut=$(( ${#rest} + 1 )); fi
	done
	if (( cut < 0 )); then
		printf '%s' "$m"
	else
		printf '%s' "${m:0:cut}"
	fi
}

# tag_message prints the message $1 of a recreated tag: a signature must
# start a line for git to find it, so a message that does not end with a
# newline gains one.
tag_message() {
	if [[ -n $1 && $1 != *$'\n' ]]; then
		printf '%s\n' "$1"
	else
		printf '%s' "$1"
	fi
}

# --- The signer ------------------------------------------------------------

format=$(git config --get gpg.format || true)
[[ -z $format || $format == openpgp ]] || die "gpg.format=$format: only OpenPGP signing is supported"
gpg=$(git config --get gpg.openpgp.program || git config --get gpg.program || printf gpg)
# Every verification runs the program that signs, whatever order git would
# read the two settings in.
gitv() { git -c gpg.format=openpgp -c gpg.program="$gpg" -c gpg.openpgp.program="$gpg" -c gpg.minTrustLevel=undefined "$@"; }
key=${key:-$(git config --get user.signingkey || true)}
[[ -n $key ]] || die "no signing key: pass --key or set user.signingkey"

listing=$("$gpg" --batch --utf8-strings --with-colons --fingerprint --list-secret-keys -- "$key" 2>/dev/null) ||
	die "no secret key matches '$key' in $gpg's keyring"
mapfile -t fprs < <(awk -F: '$1 == "sec" { want = 1; next } $1 == "fpr" && want { print $10; want = 0 }' <<<"$listing")
(( ${#fprs[@]} == 1 )) || die "'$key' matches ${#fprs[@]} secret keys: pass a fingerprint"
fpr=${fprs[0]}
mapfile -t emails < <(awk -F: '$1 == "uid" && $2 != "r" { s = $10; sub(/.*</, "", s); sub(/>.*/, "", s); print tolower(s) }' <<<"$listing")
# weak_keys prints each key of the gpg listing $1 able to sign that is not
# RSA >= 3072 or ECDSA on P-384/P-521 (.agents/skills/pq-crypto/SKILL.md);
# with $2 = all, expired and revoked keys count too.
weak_keys() {
	awk -F: -v all="${2:-}" '($1 == "sec" || $1 == "ssb" || $1 == "pub" || $1 == "sub") && $12 ~ /s/ && (all == "all" || $2 !~ /[erdin]/) {
		ok = ($4 == 1 && $3 >= 3072) || ($4 == 19 && ($17 == "nistp384" || $17 == "nistp521"))
		if (!ok) print $5 " (algorithm " $4 ", " $3 " bits" ($17 != "" ? ", " $17 : "") ")"
	}' <<<"$1"
}
mapfile -t weak < <(weak_keys "$listing")
if (( ${#weak[@]} )) && ! $allow_weak; then
	die "key $fpr signs with ${weak[*]}: use RSA >= 3072 or ECDSA P-384, or pass --allow-weak-key"
fi
for a in "${accept[@]}"; do
	alisting=$("$gpg" --batch --with-colons --fingerprint --list-keys -- "$a" 2>/dev/null) ||
		die "--accept-key $a: no such key in $gpg's keyring"
	mapfile -t weak < <(weak_keys "$alisting" all)
	if (( ${#weak[@]} )) && ! $allow_weak; then
		die "--accept-key $a signs with ${weak[*]}: use RSA >= 3072 or ECDSA P-384, or pass --allow-weak-key"
	fi
done
accepted=("$fpr" "${accept[@]}")
signwith=$fpr
[[ $key == *'!' ]] && signwith=$key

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
[[ -z $accept_tip || $accept_tip == "$P" ]] || die "--accept-tip $accept_tip is not $target_remote/$branch $P"
present=true
marks=$(git config --local --get-all "$markkey") || {
	rc=$?
	(( rc == 1 )) || die "reading $markkey failed (exit $rc): it must hold one commit sha"
	present=false
}
mark=
if $present; then
	# An empty or doubled record is no record: it must not switch off the
	# record's refusals.
	mapfile -t values <<<"$marks"
	(( ${#values[@]} == 1 )) || die "$markkey holds ${#values[@]} values: keep the one commit sha you trust"
	mark=${values[0]}
	[[ $mark =~ ^[0-9a-f]{40}$ ]] || die "$markkey = '$(printable "$mark")' is not a full commit sha"
	git cat-file -e "$mark^{commit}" 2>/dev/null || die "$markkey names $mark, which this repository lacks: fetch it first"
fi
if [[ -z $mark ]]; then
	warn "no delivery recorded in this clone ($markkey): $target_remote/$branch $P is trusted on its own checks"
elif [[ $P != "$mark" ]] && ! git merge-base --is-ancestor "$mark" "$P"; then
	[[ $accept_tip == "$P" ]] ||
		die "$target_remote/$branch $P does not descend from the last delivery recorded here ($markkey = $mark): someone moved it back or rewrote it; inspect it, then pass --accept-tip $P"
	warn "$target_remote/$branch $P does not descend from the last delivery recorded here ($mark): accepted as pinned (--accept-tip)"
elif [[ $P != "$mark" && -z $(source_of "$P") ]]; then
	[[ $accept_tip == "$P" ]] ||
		die "$target_remote/$branch $P is a commit of $source_remote/$branch pushed after the last delivery recorded here ($mark), so its commits would stay unsigned; inspect it, then pass --accept-tip $P"
	warn "$target_remote/$branch $P is a $source_remote/$branch commit pushed after the last delivery recorded here: accepted as pinned (--accept-tip)"
fi
# The record is this clone's own word: the tip it names is trusted by
# identity, whatever has happened to its signer's key since.
trust=strict
[[ -n $mark && $P == "$mark" ]] && trust=identity

# --- Checks shared by the target tip and the new replays ---------------------

failures=()
fail() { failures+=("$*"); }

# signed_by checks that object $2 of kind $1 (commit|tag) carries one
# OpenPGP signature that verifies now, by one of the fingerprints that
# follow, over a digest other than MD5, SHA-1, RIPEMD-160 and SHA-224.
signed_by() {
	local kind=$1 obj=$2 out line f rc=0 ok=false sfpr pfpr digest st
	shift 2
	out=$(gitv "verify-$kind" --raw "$obj" 2>&1) || rc=$?
	# VALIDSIG <fpr> <date> <ts> <expire> <version> <reserved> <pubkey-algo>
	# <hash-algo> <class> <primary-fpr>
	mapfile -t line < <(awk '$2 == "VALIDSIG" { print $3 " " $NF " " $10 }' <<<"$out")
	if (( ${#line[@]} != 1 )); then
		fail "$kind $obj: ${#line[@]} valid signatures, want 1 (the signature does not verify)"
		return
	fi
	read -r sfpr pfpr digest <<<"${line[0]}"
	for f in "$@"; do
		[[ $f == "$sfpr" || $f == "$pfpr" ]] && ok=true
	done
	$ok || { fail "$kind $obj: signed by $sfpr ($pfpr), not by $*"; return; }
	# git's exit code alone is not "verifies now": git 2.55 exits 0 on a
	# signature by a key that has since expired. GOODSIG is gpg's own word for
	# a good signature by a key that has neither expired nor been revoked.
	if (( rc != 0 )) || [[ $(grep -c '^\[GNUPG:\] GOODSIG ' <<<"$out") != 1 ]]; then
		st=$(awk '$1 == "[GNUPG:]" && $2 ~ /^(GOODSIG|EXPSIG|EXPKEYSIG|REVKEYSIG|BADSIG|ERRSIG|KEYEXPIRED|KEYREVOKED|TRUST_NEVER)$/ { printf "%s ", $2 }' <<<"$out")
		fail "$kind $obj: signed by $pfpr, but the signature does not verify now (gpg: ${st% }; git exit $rc)"
		return
	fi
	case $digest in
	1 | 2 | 3 | 11) fail "$kind $obj: signed over a weak digest (OpenPGP hash algorithm $digest)" ;;
	esac
}

# check_replay checks that commit $1 is the replay of source commit $2:
# headers tree, parent..., author, committer, gpgsig and nothing else; the
# source's tree and author line; the replay message; and, when $5 is strict,
# signed_by with the fingerprints after it (identity: $1 is the record, its
# signature is not read). $3 is the expected parent list, or "-" to leave
# parents unchecked; $4 the expected committer line, or "-".
check_replay() {
	local n=$1 c=$2 want_parents=$3 want_committer=$4 mode=$5 nr cr nh ch keys want_keys p parents m got line
	shift 5
	[[ $(git cat-file -t "$n" 2>/dev/null) == commit ]] || { fail "replay $n of $c is not a commit"; return; }
	load nr commit "$n"
	load cr commit "$c"
	nh=$(headers_of "$nr")
	ch=$(headers_of "$cr")
	keys=$(awk '!/^ / { printf "%s ", $1 }' <<<"$nh")
	parents=$(awk '$1 == "parent" && !/^ / { printf "%s ", $2 }' <<<"$nh")
	want_keys="tree "
	for p in $parents; do want_keys+="parent "; done
	want_keys+="author committer gpgsig "
	[[ $keys == "$want_keys" ]] || fail "replay $n of $c: headers are '$(printable "$keys")', want '$want_keys'"
	[[ $(grep -m1 '^tree ' <<<"$nh") == "$(grep -m1 '^tree ' <<<"$ch")" ]] || fail "replay $n of $c: tree differs"
	if [[ $want_parents != - && $parents != "$want_parents" ]]; then
		fail "replay $n of $c: parents '$parents', want the target counterparts '$want_parents'"
	fi
	[[ $(grep -m1 '^author ' <<<"$nh") == "$(grep -m1 '^author ' <<<"$ch")" ]] || fail "replay $n of $c: author line differs"
	if [[ $want_committer != - && $(grep -m1 '^committer ' <<<"$nh") != "$want_committer" ]]; then
		fail "replay $n of $c: committer is not $want_committer"
	fi
	# Read against the specification, not replay_message: a defect there
	# would otherwise pass on both sides.
	m=$(message_of "$cr")
	got=$(message_of "$nr"; printf x)
	got=${got%x}
	line="$trailer: $c"$'\n'
	if [[ -z $m ]]; then
		[[ $got == "$line" ]] || fail "replay $n of $c: message is not its $trailer line"
	elif [[ $got != "$m"$'\n'"$line" && $got != "$m"$'\n\n'"$line" ]]; then
		fail "replay $n of $c: message is not the source message followed by its $trailer line"
	fi
	[[ $mode == identity ]] || signed_by commit "$n" "$@"
}

# --- The base ------------------------------------------------------------------

declare -A to_target=()
G0=$(source_of "$P")
if [[ -z $G0 ]]; then
	G0=$P
	git merge-base --is-ancestor "$P" "$S" ||
		die "$target_remote/$branch $P is neither a replay nor a commit of $source_remote/$branch $S"
else
	git cat-file -e "$G0^{commit}" 2>/dev/null || die "$target_remote/$branch $P replays source commit $G0, which this repository lacks"
	git merge-base --is-ancestor "$G0" "$S" ||
		die "$G0, the last delivered commit, is not an ancestor of $source_remote/$branch $S: the source history was rewritten"
	check_replay "$P" "$G0" - - "$trust" "${accepted[@]}"
	if (( ${#failures[@]} )); then
		printf 'deliver: %s/%s %s claims to replay %s but is not a verified replay:\n' "$target_remote" "$branch" "$P" "$G0" >&2
		printf '  %s\n' "${failures[@]}" >&2
		exit 1
	fi
fi
to_target[$G0]=$P
[[ $trust == strict ]] || printf 'deliver: %s/%s %s is the delivery recorded here: trusted by identity\n' "$target_remote" "$branch" "${P:0:12}"

# counterpart prints the target commit standing for source commit $1: its
# replay in this run, the target tip for G0, or the commit itself when the
# target history holds it as is.
counterpart() {
	if [[ -n ${to_target[$1]:-} ]]; then
		printf '%s' "${to_target[$1]}"
	elif git merge-base --is-ancestor "$1" "$P" 2>/dev/null; then
		printf '%s' "$1"
	fi
}

printf 'deliver: %s/%s %s stands for %s; %s/%s is %s\n' "$target_remote" "$branch" "${P:0:12}" "${G0:0:12}" "$source_remote" "$branch" "${S:0:12}"

# --- Replay ----------------------------------------------------------------------

todo_out=$(git rev-list --reverse --topo-order "$G0..$S") || die "rev-list $G0..$S failed"
todo=()
[[ -z $todo_out ]] || mapfile -t todo <<<"$todo_out"
src_list=()
new_list=()
parent_list=()
for c in "${todo[@]}"; do
	has_nul commit "$c" && die "source commit $c holds a NUL byte"
	load cr commit "$c"
	ch=$(headers_of "$cr")
	grep -q '^encoding ' <<<"$ch" && die "source commit $c declares a non-UTF-8 encoding"
	parents=
	mapfile -t src_parents < <(awk '$1 == "parent" && !/^ / { print $2 }' <<<"$ch")
	for p in "${src_parents[@]}"; do
		cp=$(counterpart "$p")
		[[ -n $cp ]] || die "parent $p of $c is neither delivered by this run nor on $target_remote/$branch as is (a merge across deliveries is not supported)"
		parents+="$cp "
	done
	payload=$(grep -m1 '^tree ' <<<"$ch")$'\n'
	for p in $parents; do payload+="parent $p"$'\n'; done
	payload+=$(grep -m1 '^author ' <<<"$ch")$'\n'"committer $ident"$'\n\n'
	payload+=$(replay_message "$(message_of "$cr")" "$c"; printf x)
	payload=${payload%x}
	sig=$(printf '%s' "$payload" | "$gpg" --digest-algo SHA512 -bsau "$signwith") || die "signing the replay of $c failed"
	object=${payload%%$'\n\n'*}$'\n'"gpgsig ${sig//$'\n'/$'\n' }"$'\n\n'${payload#*$'\n\n'}
	n=$(printf '%s' "$object" | git hash-object -t commit -w --stdin) || die "writing the replay of $c failed"
	to_target[$c]=$n
	src_list+=("$c")
	new_list+=("$n")
	parent_list+=("$parents")
	printf 'deliver: replay %s -> %s %s\n' "${c:0:12}" "${n:0:12}" "$(printable "$(glog -1 --format=%s "$c")")"
done
tip=${to_target[$S]}

# --- Tags --------------------------------------------------------------------

declare -A src_obj=() src_peel=() tgt_obj=() tgt_peel=()
if ! $no_tags; then
	src_tags=$(git ls-remote --tags "$source_remote") || die "ls-remote --tags $source_remote failed: its tags would be lost"
	tgt_tags=$(git ls-remote --tags "$target_remote") || die "ls-remote --tags $target_remote failed"
	while read -r oid ref; do
		[[ -n $oid ]] || continue
		name=${ref#refs/tags/}
		if [[ $name == *'^{}' ]]; then src_peel[${name%'^{}'}]=$oid; else src_obj[$name]=$oid; fi
	done <<<"$src_tags"
	while read -r oid ref; do
		[[ -n $oid ]] || continue
		name=${ref#refs/tags/}
		if [[ $name == *'^{}' ]]; then tgt_peel[${name%'^{}'}]=$oid; else tgt_obj[$name]=$oid; fi
	done <<<"$tgt_tags"
fi

tr=
sr=
tag_names=()
tag_objs=()
tag_commits=()
tag_srcs=()
skipped=0
while IFS= read -r name; do
	[[ -n $name ]] || continue
	obj=${src_obj[$name]}
	peel=${src_peel[$name]:-$obj}
	want=$(counterpart "$peel")
	if [[ -z $want ]]; then
		if git merge-base --is-ancestor "$peel" "$G0" 2>/dev/null; then
			warn "tag $(printable "$name") is on $peel, delivered before this run: not recreated"
		else
			skipped=$((skipped + 1))
		fi
		continue
	fi
	if [[ -n ${tgt_obj[$name]:-} ]]; then
		have=${tgt_peel[$name]:-${tgt_obj[$name]}}
		[[ $have == "$want" ]] ||
			warn "tag $(printable "$name") is on $target_remote at $have, its delivered commit is $want: left as is"
		continue
	fi
	if [[ $peel == "$obj" ]]; then
		tag_names+=("$name")
		tag_objs+=("$want")
		tag_commits+=("$want")
		tag_srcs+=("$obj")
		printf 'deliver: tag %s -> %s (lightweight)\n' "$(printable "$name")" "${want:0:12}"
		continue
	fi
	if ! git cat-file -e "$obj" 2>/dev/null; then
		git fetch --quiet --no-tags --no-write-fetch-head "$source_remote" "refs/tags/$name" ||
			die "fetch tag $(printable "$name") from $source_remote failed"
	fi
	if [[ $(git cat-file -t "$obj") != tag ]] || has_nul tag "$obj"; then
		warn "tag $(printable "$name"): $obj is not a plain tag object: not recreated"
		continue
	fi
	load tr tag "$obj"
	th=$(headers_of "$tr")
	if ! grep -qx "object $peel" <<<"$th" || ! grep -qx 'type commit' <<<"$th"; then
		warn "tag $(printable "$name") does not tag commit $peel directly: not recreated"
		continue
	fi
	tmsg=$(message_of "$tr"; printf x)
	tmsg=$(strip_signature "${tmsg%x}"; printf x)
	tmsg=$(tag_message "${tmsg%x}"; printf x)
	tmsg=${tmsg%x}
	[[ $tmsg$name != *-----BEGIN* ]] ||
		warn "tag $(printable "$name"): its name or message holds '-----BEGIN', where GitLab cuts the signature: it may show the tag unverified"
	payload="object $want"$'\n'"type commit"$'\n'"tag $name"$'\n'"tagger $ident"$'\n\n'"$tmsg"
	sig=$(printf '%s' "$payload" | "$gpg" --digest-algo SHA512 -bsau "$signwith") || die "signing tag $(printable "$name") failed"
	tobj=$(printf '%s%s\n' "$payload" "$sig" | git mktag) || die "writing tag $(printable "$name") failed"
	tag_names+=("$name")
	tag_objs+=("$tobj")
	tag_commits+=("$want")
	tag_srcs+=("$obj")
	printf 'deliver: tag %s -> %s (signed %s)\n' "$(printable "$name")" "${want:0:12}" "${tobj:0:12}"
done < <(printf '%s\n' "${!src_obj[@]}" | LC_ALL=C sort)

# --- Verify what was written, from the object database -----------------------

for i in "${!src_list[@]}"; do
	check_replay "${new_list[i]}" "${src_list[i]}" "${parent_list[i]}" "committer $ident" strict "$fpr"
done
[[ $(git rev-parse "$tip^{tree}") == "$(git rev-parse "$S^{tree}")" ]] || fail "new tip $tip does not hold $source_remote/$branch's tree"
[[ $tip == "$P" ]] || git merge-base --is-ancestor "$P" "$tip" || fail "new tip $tip does not descend from $target_remote/$branch $P"
for i in "${!tag_names[@]}"; do
	name=${tag_names[i]}
	tobj=${tag_objs[i]}
	[[ $tobj == "${tag_commits[i]}" ]] && continue
	load tr tag "$tobj"
	load sr tag "${tag_srcs[i]}"
	[[ $(headers_of "$tr") == "object ${tag_commits[i]}"$'\n'"type commit"$'\n'"tag $name"$'\n'"tagger $ident" ]] ||
		fail "tag $(printable "$name"): $tobj headers are not object ${tag_commits[i]}, its name and the operator as tagger"
	tm=$(message_of "$tr"; printf x)
	sm=$(message_of "$sr"; printf x)
	sm=$(strip_signature "${sm%x}"; printf x)
	[[ "$(strip_signature "${tm%x}"; printf x)" == "$(tag_message "${sm%x}"; printf x)" ]] ||
		fail "tag $(printable "$name"): $tobj message is not the source tag's"
	signed_by tag "$tobj" "$fpr"
done
if (( ${#failures[@]} )); then
	printf 'deliver: verification failed, nothing pushed:\n' >&2
	printf '  %s\n' "${failures[@]}" >&2
	exit 1
fi

# --- Push ----------------------------------------------------------------------

refspecs=()
lease=()
if [[ $tip != "$P" ]]; then
	refspecs+=("$tip:refs/heads/$branch")
	lease=("--force-with-lease=refs/heads/$branch:$P")
fi
for i in "${!tag_names[@]}"; do
	refspecs+=("${tag_objs[i]}:refs/tags/${tag_names[i]}")
done
printf 'deliver: verified %d commits and %d tags; %d source tags are not on the delivered history\n' \
	"${#src_list[@]}" "${#tag_names[@]}" "$skipped"
if (( ${#refspecs[@]} == 0 )); then
	if $push; then
		git config --local "$markkey" "$P" || die "recording $P under $markkey failed"
	fi
	printf 'deliver: nothing to deliver\n'
	exit 0
fi
if ! $push; then
	printf 'deliver: dry run, nothing pushed (pass --push to deliver)\n'
	exit 0
fi
git push --atomic --no-follow-tags --quiet "${lease[@]}" "$target_remote" "${refspecs[@]}" ||
	die "push to $target_remote refused: nothing was delivered"
git config --local "$markkey" "$tip" || die "pushed, but recording $tip under $markkey failed: record it by hand"
printf 'deliver: pushed %s to %s/%s\n' "${tip:0:12}" "$target_remote" "$branch"
