#!/usr/bin/env bash
# Delivers GitHub's main and its tags to the PIC GitLab as they are: the same
# commits, under the same ids (docs/pic-delivery.md).
#
# Usage: scripts/pic/deliver.sh [--push] [--no-tags] [--allow-unverified]
#   --push              deliver; without it, say what a delivery would do
#   --no-tags           deliver main alone
#   --allow-unverified  deliver, and name, what the PIC cannot verify
#
# A delivery only adds: main moves by a fast-forward, a tag is created, and
# nothing here forces, moves or deletes a ref. Both forges are read by full ref
# names, and what travels is named by object id, so no local branch, tag or
# remote-tracking ref takes part.
#
# Before the push, every commit the PIC gains, and every release tag (v*), must
# carry a good signature by a key of scripts/ci/main-signers, read at the main
# being delivered, whose user ids name the committer's (the tagger's) email:
# GitLab verifies nothing else. A key of scripts/ci/release-signers, CI's, does
# for a release tag and for the release commit that tag names, or named before
# the release was retracted. Any other tag travels unread, but the release
# workflow's pending markers, which it deletes and moves: they never travel.
#
# Exit codes: 0 delivered, or nothing to deliver, or a dry run that would
# deliver; 1 refused, stderr says why; 2 a usage error.
set -euo pipefail
export LC_ALL=C GIT_NO_REPLACE_OBJECTS=1

readonly source=origin target=pic main=refs/heads/main signers=scripts/ci/main-signers releasers=scripts/ci/release-signers

said=''
say() { printf 'deliver: %s\n' "$*"; }
die() { said=1; say "$@" >&2; exit 1; }

push='' tags=1 unverified=''
for arg; do
  case $arg in
    --push) push=1 ;;
    --no-tags) tags='' ;;
    --allow-unverified) unverified=1 ;;
    *) said=1; say "unknown argument $arg (usage: deliver.sh [--push] [--no-tags] [--allow-unverified])" >&2; exit 2 ;;
  esac
done

work=$(mktemp -d)
# finish — whatever stopped the script before its end, a command or a signal,
# the last line says it.
sent=''
finish() {
  local rc=$? how='by a signal'
  rm -f -- "$work"/*
  rmdir -- "$work"
  [ -n "$said" ] && return
  # A signal that comes while a command runs leaves that command's status.
  [ "$rc" = 0 ] || how="on a command that failed (exit $rc), or $how"
  say "stopped $how${sent:+; the push was sent: run this again to learn whether the PIC holds it}" >&2
  exit 1
}
trap finish EXIT

# list REMOTE FILE — writes "<ref> <object>" for the remote's main and the tags
# that travel, sorted by ref; fails when the remote does not answer or has no
# main.
list() {
  git ls-remote --refs "$1" "$main" 'refs/tags/*' >"$work/raw" || die "cannot list the refs of $1"
  awk -v main="$main" '$2 == main || $2 ~ "^refs/tags/" && $2 !~ "^refs/tags/releaseflow-pending-" { print $2, $1 }' "$work/raw" | sort >"$2" || die "cannot write the refs of $1"
  grep -q "^$main " "$2" || die "$1 has no $main"
}

shallow=$(git rev-parse --is-shallow-repository) || die "run this in a clone of the repository"
[ "$shallow" = false ] || die "this clone is shallow: deliver from a full one"
list "$source" "$work/source"
list "$target" "$work/target"
new=$(awk -v m="$main" '$1 == m { print $2 }' "$work/source")
old=$(awk -v m="$main" '$1 == m { print $2 }' "$work/target")

# A tag is "<ref> <object>": what only the source has is created, what both
# have must be one object, what only the target has is said.
if [ -n "$tags" ]; then
  join "$work/source" "$work/target" | awk '$2 != $3 { print $1, "is", $2, "on GitHub and", $3, "on the PIC" }' | grep -v "^$main " >"$work/clash" || true
  [ ! -s "$work/clash" ] || die "$(wc -l <"$work/clash") tag(s) name another object on each forge, and a delivery moves no tag (--no-tags delivers main alone):"$'\n'"$(head -n 10 "$work/clash")"
  join -v1 "$work/source" "$work/target" >"$work/tags"
  extra=$(join -v2 "$work/source" "$work/target" | wc -l)
  [ "$extra" = 0 ] || say "warning: the PIC holds $extra tag(s) GitHub does not" >&2
else
  : >"$work/tags"
fi

mapfile -t objects < <(awk '{ print $2 }' "$work/tags" | sort -u)
git fetch --quiet --no-tags --no-write-fetch-head "$source" "$new" ${objects[@]+"${objects[@]}"} || die "cannot fetch $source"
# A main this clone lacks is not in the history it just fetched.
if ! { git cat-file -e "$old^{commit}" && git merge-base --is-ancestor "$old" "$new"; } 2>/dev/null; then
  die "the PIC's main ($old) is not in the history of GitHub's main ($new): someone pushed to the PIC, or one of the histories was rewritten; a delivery only fast-forwards"
fi
if [ "$old" = "$new" ] && [ ${#objects[@]} = 0 ]; then
  said=1
  say "nothing to deliver: the PIC's main is GitHub's ($new)${tags:+, and it holds every tag}"
  exit 0
fi

# Everything main gains is read, a commit some tag of the PIC already holds
# included. Under a new tag, what the PIC holds is not read again; an object of
# its that this clone lacks cuts nothing.
awk '{ print $2 }' "$work/target" | git cat-file --batch-check='%(objectname)' | awk 'NF == 1 { print "^" $1 }' >"$work/held"
git rev-list "$new" "^$old" >"$work/raw"
if [ ${#objects[@]} != 0 ]; then
  { printf '%s\n' "${objects[@]}"; cat "$work/held"; } | git rev-list --stdin >>"$work/raw"
fi
sort -u "$work/raw" >"$work/commits"

git show "$new:$signers" | awk '/^[0-9A-F]/ { print $1 }' | sort -u >"$work/accepted" || die "cannot read $signers at $new"
[ -s "$work/accepted" ] || die "$signers at $new lists no key"
git show "$new:$releasers" | awk '/^[0-9A-F]/ { print $1 }' | sort -u >"$work/releasers" || die "cannot read $releasers at $new"

# The program git verifies signatures with.
gpg=$(git config --type=path --get-regexp '^gpg\.(openpgp\.)?program$' | sed -n '$s/^[^ ]* //p') || gpg=''
gpg=${gpg:-gpg}

# named FPR EMAIL — whether a valid user id of the key names the email, which
# is what GitLab compares.
named() {
  "$gpg" --batch --with-colons --list-keys "$1" 2>/dev/null | awk -F: -v e="$2" '
    $1 == "uid" && $2 !~ /^[re]$/ && (tolower($10) == tolower(e) || index(tolower($10), "<" tolower(e) ">")) { ok = 1 }
    END { exit !ok }'
}

# releases WHAT FPR — whether the key signs releases and WHAT is one: a release
# tag, or the commit that says it is the release of the version whose tag, on
# GitHub, names it. A retracted release lost its tag, whose object its marker
# still names: anybody may write that marker, so it is read once the tag is
# gone, and only on the version's own tag, signed by a listed key.
releases() {
  grep -qxF -- "$2" "$work/releasers" || return 1
  [[ $1 != refs/tags/v* ]] || return 0
  local subject version object marker='' fpr
  subject=$(git log -1 --no-show-signature --format=%s "$1") || return 1
  [[ $subject =~ ^chore:\ release\ (v[0-9]+\.[0-9]+\.[0-9]+)$ ]] || return 1
  version=${BASH_REMATCH[1]}
  object=$(awk -v ref="refs/tags/$version" '$1 == ref { print $2 }' "$work/source")
  [ -n "$object" ] || { marker=1; object=$(awk -v ref="refs/tags/releaseflow-retracted-$version" '$1 == ref { print $2 }' "$work/source"); }
  [ -n "$object" ] || return 1
  # --no-tags fetched none.
  git cat-file -e "$object" 2>/dev/null || git fetch --quiet --no-tags --no-write-fetch-head "$source" "$object" </dev/null || return 1
  [ "$(git rev-parse -q --verify "$object^{commit}")" = "$1" ] || return 1
  [ -n "$marker" ] || return 0
  [ "$(git cat-file tag "$object" 2>/dev/null | sed -n '1,/^$/s/^tag //p')" = "$version" ] || return 1
  fpr=$(git verify-tag --raw "$object" 2>&1 | awk '$2 == "GOODSIG" { good = 1 } $2 == "VALIDSIG" { fpr = $NF } END { if (good) print fpr }')
  [ -n "$fpr" ] && sort -u "$work/accepted" "$work/releasers" | grep -xF -- "$fpr" >/dev/null
}

# judge WHAT SIGNATURE FPR EMAIL — says on stdout why the PIC could not verify
# WHAT; nothing when it can. U is a good signature by a key of unknown
# ownertrust: the list decides which key is accepted, not the keyring.
declare -A uid=()
judge() {
  case $2 in
    G | U) ;;
    N) echo "$1: not signed"; return ;;
    E) echo "$1: signed by a key this keyring lacks (GitHub's own, when its merge button wrote it)"; return ;;
    *) echo "$1: its signature does not verify (git reads it as $2)"; return ;;
  esac
  grep -qxF -- "$3" "$work/accepted" || releases "$1" "$3" || {
    if grep -qxF -- "$3" "$work/releasers"; then echo "$1: signed by $3, a key for releases alone, and no release tag names it"; else echo "$1: signed by $3, which $signers does not list"; fi
    return
  }
  [ -n "${uid["$3 $4"]:-}" ] || { if named "$3" "$4"; then uid["$3 $4"]=yes; else uid["$3 $4"]=no; fi; }
  [ "${uid["$3 $4"]}" = yes ] || echo "$1: the key $3 has no valid user id for $4"
}

# The email stands last: the one field that may be empty or hold a space. With
# no commit to read (a tag on one the PIC holds), git log would read HEAD.
: >"$work/signed"
[ ! -s "$work/commits" ] ||
  git log --no-walk=unsorted --no-show-signature --stdin --format='%H %G? %GP|%ce' <"$work/commits" >"$work/signed"
[ "$(wc -l <"$work/signed")" = "$(wc -l <"$work/commits")" ] || die "git read $(wc -l <"$work/signed") of $(wc -l <"$work/commits") commits"
: >"$work/bad"
while IFS='|' read -r head email; do
  read -r sha good fpr <<<"$head"
  judge "$sha" "$good" "$fpr" "$email" >>"$work/bad"
done <"$work/signed"

while read -r ref object; do
  [[ $ref == refs/tags/v* ]] || continue
  if [ "$(git cat-file -t "$object")" != tag ]; then
    judge "$ref" N '' '' >>"$work/bad"
    continue
  fi
  git verify-tag --raw "$object" >"$work/raw" 2>&1 || true
  read -r good fpr < <(awk '$1 == "[GNUPG:]" { n[$2]++; if ($2 == "VALIDSIG") fpr = $NF }
    END {
      if (n["GOODSIG"] == 1 && n["VALIDSIG"] == 1) print "G", fpr
      else if (n["NO_PUBKEY"]) print "E"
      else if (n["NEWSIG"] || n["ERRSIG"] || n["BADSIG"]) print "B"
      else print "N"
    }' "$work/raw")
  # Read to its end: a pipe closed early kills git, and the script with it.
  git cat-file tag "$object" | sed -n '1,/^$/p' >"$work/raw"
  email=$(sed -n 's/^tagger .*<\([^<>]*\)> [0-9-]* [+-][0-9]*$/\1/p' "$work/raw")
  judge "$ref" "$good" "$fpr" "$email" >>"$work/bad"
  # The signature covers the name the tag object says, not the ref it is under.
  name=$(sed -n 's/^tag //p' "$work/raw")
  [ "refs/tags/$name" = "$ref" ] || echo "$ref: its tag object is signed as $name" >>"$work/bad"
done <"$work/tags"

if [ -s "$work/bad" ]; then
  count="$(wc -l <"$work/bad") object(s) the PIC cannot verify as the operator's"
  [ -n "$unverified" ] || die "$count, the first ones:"$'\n'"$(head -n 10 "$work/bad")"$'\n'"nothing was delivered (--allow-unverified delivers them as they are)"
  say "warning: $count:"$'\n'"$(cat "$work/bad")" >&2
fi

say "main $old..$new, $(wc -l <"$work/commits") commit(s) and ${#objects[@]} tag object(s) the PIC lacks"
if [ -z "$push" ]; then
  said=1
  say "dry run, nothing pushed (--push delivers)"
  exit 0
fi

mapfile -t specs < <(awk '{ print $2 ":" $1 }' "$work/tags")
[ "$old" = "$new" ] || specs+=("$new:$main")
answer=0 sent=1
# No hook of the operator's: Git LFS's reads the whole history of each ref.
git -c core.hooksPath=/dev/null push --no-verify --porcelain --atomic --no-follow-tags "$target" "${specs[@]}" >"$work/push" 2>&1 || answer=$?
# The PIC's refs are the outcome, not git's exit code: a connection can drop
# after the push was taken.
(list "$target" "$work/target") ||
  die "the push was sent (git push exited $answer) and the PIC cannot be read: whether it holds the delivery is not known, run this again to learn it"
{ printf '%s %s\n' "$main" "$new"; cat "$work/tags"; } | sort >"$work/want"
if [ -n "$(join -v1 "$work/want" "$work/target")" ] || join "$work/want" "$work/target" | awk '$2 != $3 { bad = 1 } END { exit !bad }'; then
  die "the PIC does not hold the delivery (git push exited $answer; the push is atomic):"$'\n'"$(tail -n 20 "$work/push")"
fi
said=1
say "delivered: the PIC's main is $new"
