#!/usr/bin/env bash
# land.sh — the guarded merge of one pull request, on the owner's direct go
# (ADR-189 D2 and D4; docs/merge-policy.md#the-ci-is-the-gate).
#
# Usage: /usr/bin/env -i <variables> /bin/bash -p <main's copy> <pr> [body-file]
#   with the pull request's worktree, on its head branch, as working
#   directory (docs/merge-policy.md#the-ci-is-the-gate gives the command).
#   The door is the pull request's adversary's, never its own:
#   - main's copy, materialized outside the worktree (git show
#     refs/remotes/origin/main:scripts/ci/land.sh > <file>; the full name,
#     since a tag or a branch called origin/main, which any writer can push,
#     comes before it under the short one): a copy the pull request
#     carries, or a command its Taskfile defines, is its own gate. The
#     script checks its bytes are origin/main's, which catches a stale copy,
#     not a hostile one;
#   - an environment the door sets (env -i) and a privileged shell found
#     by its absolute path (/bin/bash -p: no BASH_ENV or ENV file read, no
#     function imported, no SHELLOPTS, BASHOPTS, CDPATH or GLOBIGNORE taken
#     from the environment). An environment that ran code before the
#     script's first line has won already; the script refuses to run
#     unprivileged, then, with builtins only and before any command is
#     looked up, requires a working directory holding .git and refuses a
#     PATH entry, HOME, TMPDIR, XDG_RUNTIME_DIR, XDG_CONFIG_HOME,
#     GH_CONFIG_DIR, GNUPGHOME or SSH_AUTH_SOCK directory that is not
#     absolute, not a directory, or, by file identity, the worktree or under
#     it, whatever its spelling, and passes each on in its canonical
#     spelling (the real path of its longest existing prefix, then what does
#     not exist yet; for SSH_AUTH_SOCK, of its directory), so no link is
#     looked through again once the rebase rewrites the worktree; then it
#     runs itself again on the variables it needs and nothing else, and
#     checks git's top-level is the working directory;
#   - git's attributes read from main's tree (GIT_ATTR_SOURCE; git 2.43 or
#     newer by its version, and a probe that the source matters), never the worktree's .gitattributes,
#     which could name a merge driver or a filter the operator's
#     configuration defines. Main's own attributes are trusted to name none
#     (internal/ciguard's TestMainsAttributesNameNoDriver holds it).
#
# Read when it runs, never when it was written, it merges only when:
#   - D1: every required check of main's ruleset (plus LAND_EXTRA_CHECKS) is a
#     success of GitHub Actions (integration 15368) at the pull request's head;
#   - D2: `git merge-tree --write-tree main head` is clean and no path the pull
#     request changes (merge-base..head) also changed on main
#     (merge-base..main). On a shared path it rebases as a pure replay (every
#     commit `=` in `git range-diff`, and the rebased tree the merge-tree of
#     main and the head it judged: a rebase drops a merge commit's own
#     content), pushes with a lease on the head it read, and waits for CI
#     again; a conflict is no merge;
#   - D4: no Release or Desktop Release run is queued or running (their ref
#     jobs run main's helper, which a merge moves), and one merge runs at a
#     time per user and repository (a lock under XDG_RUNTIME_DIR, which it
#     must take);
#   - GitHub's own merge would be allowed: the pull request is open, no draft
#     and still into main, and main's rulesets hold no rule this script does
#     not (an approval, a resolved thread, a code scan): its push goes past
#     them all.
# It writes the squash itself (GitHub's merge button would sign it with
# GitHub's key, which no other forge can verify): main's tip as only parent,
# the merge tree above, the pull request's author (its first commit's name and
# email when GitHub reads that commit as this account's, else the account's
# noreply address), and the operator as committer, signed with the operator's
# OpenPGP key, before the last reads: gpg may wait for a passphrase. That key must
# be one main's scripts/ci/main-signers lists and carry the committer's email,
# what GitHub and GitLab both ask of a Verified commit; it signs a probe before
# the first wait. Two pushes then move the pull request's branch, and main once
# GitHub shows that commit as the pull request's head and all of the above is
# read again, each leased on the sha it was judged at, and main's on the branch
# still being there. In that order GitHub marks the pull request merged; moved by
# one push, it closes it unmerged, for good. When main is known not to follow, the
# branch goes back to the head that was judged; the command that puts it back is
# said before it moves, for a script killed in between.
# It names the red advisory checks at the head. With a body file, the file's
# GATE_PENDING line becomes the gate line, written to the pull request before
# the merge (the file keeps its template beside it, <body-file>.tmpl). It
# refuses a pull request whose title or commit messages hold a skip
# instruction, which the squash message would carry onto main, and writes
# the subject and body it judged. A push that fails is judged on main, as
# GitHub reads it. Main holds the squash: it is followed like any other. git
# named a refusal: no merge, said once, or everything judged again when main
# or the head moved. git named none, the connection lost: the forge may take
# the push still, so main is read for a while, and exit 3 says it is not known.
# After the merge, GitHub must read the squash as verified and the pull request
# as merged. It cancels the pull request's own runs on the squash (they ran on
# the head it judged), and follows main's push run of tests.yml that holds the
# squash to its end.
# When it arms and once it has landed, it names a release that waits for the
# operator's signature (docs/merge-policy.md#landing-the-cut), which any landing
# makes stale. The
# line changes no verdict.
#
# Output: timestamped lines on stdout. The verdict is `LAND <verdict> ...`,
# then `MAINRUN <conclusion> <url>`. Exit status: 0 merged and main's run
# green; 1 no merge; 2 usage or environment; 3 merged, but main's run is not
# green, or GitHub reads the squash as unverified or the pull request as not
# merged, or a merge it cannot account for (main is fixed first).
#
# Knobs: LAND_REPO (iterion-cloud/iterion), LAND_POLL (seconds between two
# reads, 30), LAND_POLLS (reads per wait, 240), LAND_EXTRA_CHECKS (contexts
# required beside the ruleset's, space-separated).
set -uo pipefail
# A keyword: no function stands for it (unprivileged, an imported printf or
# exit could, but such an environment has run its code already).
[[ $- == *p* ]] || { printf '%s\n' "land: run as /usr/bin/env -i <variables> /bin/bash -p <main's copy> (docs/merge-policy.md#the-ci-is-the-gate)" >&2; exit 2; }

# door — builtins only, before any command is looked up on PATH: the
# working directory must hold a .git (git's top-level is checked against it
# once git can run), and every directory the environment names for a
# command or a configuration — each PATH entry, HOME, TMPDIR,
# XDG_RUNTIME_DIR, XDG_CONFIG_HOME, GH_CONFIG_DIR, GNUPGHOME and
# SSH_AUTH_SOCK's — must be absolute, a directory, and neither the worktree
# nor under it, and is rewritten to its canonical spelling. Judged by file identity
# ([[ -ef ]]: device and inode), so no spelling passes for another (a
# leading //, a link, an alias of the worktree): the real path of every
# prefix that exists, the prefix itself first, walked up to /. A prefix
# that does not exist ends the walk (nothing below it lies in the worktree,
# so nothing the run writes can appear there); a link that resolves to
# nothing cannot be judged.
door() {
  local v e
  [[ -e ./.git ]] || { printf 'land: run from the worktree'"'"'s top, the directory that holds its .git\n' >&2; return 1; }
  # judge NAME VALUE sets canon to VALUE's canonical spelling: the real
  # path of its longest existing prefix, then what does not exist yet. The
  # door passes that spelling on, so no link is looked through again after
  # it was judged (the rebase rewrites the worktree a link may lead into).
  judge() {
    local rest=$2 pre="" real="" c p
    [[ $rest == /* ]] || { printf 'land: %s entry "%s" is not absolute\n' "$1" "$2" >&2; return 1; }
    while :; do
      while [[ $rest == /* ]]; do rest=${rest#/}; done
      if [[ -z $rest ]]; then canon=${real:-/}; return 0; fi
      c=${rest%%/*}
      rest=${rest#"$c"}
      pre+=/$c
      if [[ ! -e $pre ]]; then
        [[ ! -L $pre ]] || { printf 'land: %s entry "%s" holds a link that resolves to nothing\n' "$1" "$2" >&2; return 1; }
        canon=$real/$c$rest
        return 0
      fi
      [[ -d $pre ]] || { printf 'land: %s entry "%s" holds %s, which is no directory\n' "$1" "$2" "$pre" >&2; return 1; }
      p=$(cd -P -- "$pre" 2>/dev/null && pwd -P) || { printf 'land: %s entry "%s" cannot be judged\n' "$1" "$2" >&2; return 1; }
      real=$p
      while [[ -n $p && $p != / ]]; do
        if [[ $p -ef . ]]; then
          printf 'land: %s entry "%s" lies in the worktree, which the pull request controls\n' "$1" "$2" >&2
          return 1
        fi
        p=${p%/*}
      done
    done
  }
  # An empty entry is the working directory; read splits one line only.
  [[ -n $PATH && $PATH != :* && $PATH != *: && $PATH != *::* ]] || { printf 'land: PATH has an empty entry, the worktree\n' >&2; return 1; }
  [[ $PATH != *$'\n'* ]] || { printf 'land: PATH holds a newline\n' >&2; return 1; }
  local -a entries
  local canon path=""
  IFS=: read -ra entries <<<"$PATH"
  for e in "${entries[@]}"; do judge PATH "$e" || return 1; path+=${path:+:}$canon; done
  PATH=$path
  for v in HOME TMPDIR XDG_RUNTIME_DIR XDG_CONFIG_HOME GH_CONFIG_DIR GNUPGHOME; do
    [[ -z ${!v:-} ]] || { judge "$v" "${!v}" && printf -v "$v" '%s' "$canon"; } || return 1
  done
  [[ -z ${SSH_AUTH_SOCK:-} ]] || { judge SSH_AUTH_SOCK "${SSH_AUTH_SOCK%/*}" && SSH_AUTH_SOCK=$canon/${SSH_AUTH_SOCK##*/}; } || return 1
}

# reenter — once the door is judged, the script runs again on an
# environment of the variables it needs and nothing else: env -i drops what
# the shell cannot name (BASH_FUNC_x%%, A-B), which its children would
# still inherit.
reenter() {
  local v dir0 me
  local -a kept=()
  for v in $(compgen -e); do
    case $v in
    LAND_DOOR) ;;
    PATH | HOME | USER | LOGNAME | LANG | LC_* | TZ | TERM | TMPDIR | XDG_RUNTIME_DIR | XDG_CONFIG_HOME | GH_CONFIG_DIR | SSH_AUTH_SOCK | GNUPGHOME | GPG_TTY | GH_TOKEN | GH_HOST | LAND_*) kept+=("$v=${!v}") ;;
    esac
  done
  case $0 in */*) dir0=${0%/*} ;; *) dir0=. ;; esac
  me="$(cd -P -- "$dir0" && pwd -P)/${0##*/}" || return 1
  exec /usr/bin/env -i "${kept[@]}" "LAND_DOOR=$$" "$BASH" -p "$me" "$@"
}

main() {
  local pr=${1:-} body=${2:-}
  if ! [[ $pr =~ ^[1-9][0-9]*$ ]] || [ $# -gt 2 ]; then
    echo "usage: /usr/bin/env -i <variables> /bin/bash -p <main's copy of scripts/ci/land.sh> <pr> [body-file]" >&2
    return 2
  fi
  door || return 2
  [[ ${LAND_DOOR:-} == "$$" ]] || { reenter "$@"; return 2; }
  local R=${LAND_REPO:-iterion-cloud/iterion} poll=${LAND_POLL:-30} polls=${LAND_POLLS:-240}
  local actions=15368 self=scripts/ci/land.sh signers=scripts/ci/main-signers
  # main by its full name, fetched by its full name and no tag with it: a tag
  # or a local branch called origin/main shadows the short one.
  local tip=refs/remotes/origin/main spec=+refs/heads/main:refs/remotes/origin/main
  local tool
  for tool in gh git jq flock gpg; do
    command -v "$tool" >/dev/null || { echo "land: $tool is not on PATH" >&2; return 2; }
  done
  unset GIT_AUTHOR_NAME GIT_AUTHOR_EMAIL GIT_COMMITTER_NAME GIT_COMMITTER_EMAIL
  # A replace ref would give the judged head another content.
  export GIT_NO_REPLACE_OBJECTS=1

  say() { echo "$(date -u +%H:%M:%SZ) $*"; }
  # The contexts main's ruleset requires, every page of every active rule
  # (repository and organization).
  required() {
    gh api --paginate "repos/$R/rules/branches/main?per_page=100" --jq '.[]|select(.type=="required_status_checks")|.parameters.required_status_checks[].context' |
      grep . | sort -u | jq -R . | jq -sc .
  }
  # checkruns SHA [CONCLUSION] — the newest run of each check name at a sha,
  # those of a conclusion aside, every app's: the caller selects GitHub
  # Actions' for the gate.
  checkruns() { gh api --paginate "repos/$R/commits/$1/check-runs?per_page=100" | jq -s --arg aside "${2:-}" '[.[].check_runs[]|select(.conclusion!=$aside)]|group_by([.app.id,.name])|map(max_by(.id))'; }
  gate() { checkruns "$1" "${3:-}" | jq --argjson want "$2" --argjson app "$actions" '[.[]|select(.app.id==$app)|select(.name as $n|$want|index($n))]'; }
  main_sha() { gh api "repos/$R/git/ref/heads/main" --jq .object.sha; }
  # OPEN only when GitHub would merge it into main: a push asks GitHub
  # neither whether the pull request is a draft nor which base it has now.
  pr_state() { gh pr view "$pr" -R "$R" --json state,isDraft,baseRefName,headRefOid --jq '(if .state != "OPEN" then .state elif .isDraft then "DRAFT" elif .baseRefName != "main" then "RETARGETED" else "OPEN" end)+" "+.headRefOid'; }
  # Whether main holds a commit, as GitHub reads it: yes, no, or a failure.
  holds() {
    local s
    s=$(gh api "repos/$R/compare/$1...main" --jq .status 2>&1) || { [[ $s == *"HTTP 404"* || $s == *"Not Found"* ]] && echo no; return; }
    case $s in ahead | identical) echo yes ;; behind | diverged) echo no ;; *) return 1 ;; esac
  }
  # held SHA READS SECONDS [settled] — holds, read every SECONDS until it says
  # yes: one read may fail, and GitHub may not know at once a squash it took.
  # A no ends it too once the push is settled. Prints the last answer, unread
  # when the last read failed.
  held() {
    local i r
    for ((i = 1; ; i++)); do
      r=$(holds "$1") || r=unread
      if [ "$r" = yes ] || { [ "$r" = no ] && [ "${4:-}" = settled ]; } || [ "$i" -ge "$2" ]; then break; fi
      sleep "$3"
    done
    echo "$r"
  }
  # way_back SQUASH HEAD — the command that puts the pull request's branch back
  # on HEAD, quoted for a shell: the branch's name is the pull request's.
  way_back() { printf 'git push --force-with-lease=%q origin %q' "refs/heads/$br:$1" "$2:refs/heads/$br"; }
  # present SQUASH HEAD — moves the pull request's branch from HEAD to SQUASH and
  # waits until GitHub shows it as the open pull request's head: main reaching it
  # is then a merge. perr says why it fails; the branch may have moved all the
  # same. Interrupted from here to main's push, the script puts the branch back.
  present() {
    local i
    back="$1 $2"
    # Said first: a script killed from here on leaves the way back in its log.
    say "pull request $pr's branch goes to the squash $1; if this stops before main follows, put it back with $(way_back "$1" "$2")"
    trap 'withdraw' EXIT
    if ! perr=$(LC_ALL=C git -C "$top" push --porcelain --no-follow-tags --force-with-lease="refs/heads/$br:$2" origin "$1:refs/heads/$br" 2>&1); then
      perr=$(tr '\n\t' '  ' <<<"$perr"); return 1
    fi
    for ((i = 1; i <= 30; i++)); do
      [ "$(pr_state)" != "OPEN $1" ] || return 0
      sleep "$(((poll + 14) / 15))"
    done
    perr="GitHub does not show $1 as the head of open pull request $pr"; return 1
  }
  # withdraw — puts the branch present moved back on the head it judged, and
  # waits until GitHub shows it. A branch somebody else moved or deleted since
  # is left.
  withdraw() {
    local s=${back% *} h=${back#* } i at
    trap - EXIT
    back=""
    LC_ALL=C git -C "$top" push -q --no-follow-tags --force-with-lease="refs/heads/$br:$s" origin "$h:refs/heads/$br" >/dev/null 2>&1
    # ls-remote matches a name's tail: x/refs/heads/<branch> answers too.
    at=$(git -C "$top" ls-remote origin "refs/heads/$br" | awk -F '\t' -v r="refs/heads/$br" '$2 == r { print $1 }') || at=unread
    if [ "$at" = unread ] || [ "$at" = "$s" ]; then
      say "pull request $pr's branch may still stand on the squash $s: put it back with $(way_back "$s" "$h")"
      return 1
    fi
    case $at in
    "$h") say "pull request $pr's branch is back on $h" ;;
    "") say "pull request $pr's branch is gone from origin; the head that was judged is $h" ;;
    esac
    for ((i = 1; i <= 30; i++)); do
      case "$(pr_state)" in "OPEN $s" | "") sleep "$(((poll + 14) / 15))" ;; *) return 0 ;; esac
    done
  }
  # The rules of main's rulesets this script does not hold, by type: its push
  # bypasses them all, so a rule it cannot answer for is no merge.
  unheld() {
    gh api --paginate "repos/$R/rules/branches/main?per_page=100" --jq '.[]|
      if .type=="pull_request" then .parameters|
        [if (.required_approving_review_count//0)>0 then "approvals" else empty end,
         if .require_code_owner_review then "code-owner-review" else empty end,
         if .require_last_push_approval then "last-push-approval" else empty end,
         if .required_review_thread_resolution then "thread-resolution" else empty end,
         if (.required_reviewers//[])!=[] then "required-reviewers" else empty end][]
      elif .type=="required_status_checks" then (if .parameters.strict_required_status_checks_policy then "strict-checks" else empty end)
      elif .type|IN("deletion","non_fast_forward","creation","required_linear_history","required_signatures") then empty
      else .type end' | sort -u | tr '\n' ' '
  }
  # The other open pull requests of the head branch.
  sharing() { gh api "repos/$R/pulls?state=open&head=$(jq -rn --arg h "${R%%/*}:$br" '$h|@uri')&per_page=100" --jq '[.[].number|select(.!='"$pr"')]|join(" ")'; }
  # The contexts to hold: the ruleset's, whose floor extras do not count for,
  # and LAND_EXTRA_CHECKS'.
  wanted() {
    local w
    w=$(required) && [ "$(jq length <<<"$w")" -ge 4 ] &&
      jq -c --arg extra "${LAND_EXTRA_CHECKS:-}" '. + ($extra|split(" ")|map(select(. != "")))|unique' <<<"$w"
  }
  # The runs of either release workflow not completed yet (queued, waiting
  # or in progress): their ref jobs run main's helper, which a merge moves.
  release_running() {
    local wf n total=0
    for wf in release.yml desktop-release.yml; do
      n=$(gh api "repos/$R/actions/workflows/$wf/runs?per_page=20" --jq '[.workflow_runs[]|select(.status!="completed")]|length') || return 1
      [[ $n =~ ^[0-9]+$ ]] || return 1
      total=$((total + n))
    done
    echo "$total"
  }

  # stands HEAD [CONCLUSION] — whether everything this round judged still holds,
  # GitHub showing HEAD as the pull request's head: the checks are the judged
  # head's, those of a conclusion aside. What no lease holds and moves fastest is
  # read last. Moving the branch cancels what still ran at the judged head, where
  # a check not reported again yet gets a cancelled run: once it moved, that says
  # nothing against the green judged. Before, it is a check to wait for.
  stands() {
    local r
    [ "$(main_sha)" = "$M" ] &&
      [ "$(wanted)" = "$WANT" ] && r=$(unheld) && [ -z "$r" ] && r=$(sharing) && [ -z "$r" ] &&
      [ "$(gate "$H" "$WANT" "${2:-}" | jq 'map(select(.conclusion=="success"))|length')" = "$NWANT" ] &&
      [ "$(pr_state)" = "OPEN $1" ] && [ "$(release_running)" = 0 ]
  }

  # merged MAIN HEAD — git merge-tree's answer, the merged tree first, on
  # git's own defaults: the operator's rename settings would decide what
  # lands (a directory main renamed, a file the pull request adds under its
  # old name).
  merged() {
    git -C "$top" -c merge.renames=true -c merge.renameLimit=7000 -c merge.directoryRenames=conflict -c merge.renormalize=false \
      merge-tree --write-tree "$1" "$2"
  }

  # sign TREE PARENT AUTHOR EMAIL — writes the commit of the message on
  # stdin and prints "<sha> <primary fingerprint>"; fails with a reason on
  # stderr unless both forges can verify it. The accepted keys are read at
  # PARENT, main's tip, never in the worktree.
  sign() {
    local s g fpr ce
    g=$(git -C "$top" config gpg.format) || g=openpgp
    [ "$g" = openpgp ] || { echo "gpg.format is $g, and main's signers are OpenPGP keys" >&2; return 1; }
    s=$(GIT_AUTHOR_NAME=$3 GIT_AUTHOR_EMAIL=$4 git -C "$top" -c i18n.commitEncoding=UTF-8 commit-tree -S "$1" -p "$2") || return 1
    read -r g fpr ce < <(git -C "$top" log -1 --no-show-signature --format='%G? %GP %ce' "$s")
    # U is a good signature by a key of unknown ownertrust: the list below
    # decides which key is accepted, not the keyring's trust.
    [[ $g == [GU] ]] || { echo "the signature of $s does not verify here (git reads it as $g)" >&2; return 1; }
    git -C "$top" show "$2:$signers" | grep -qE "^$fpr([[:space:]]|\$)" || { echo "main's $signers does not list the key $fpr" >&2; return 1; }
    gpg --batch --with-colons --list-keys "$fpr" 2>/dev/null | awk -F: -v e="$ce" '
      $1 == "uid" && $2 !~ /^[re]$/ && (tolower($10) == tolower(e) || index(tolower($10), "<" tolower(e) ">")) { ok = 1 }
      END { exit !ok }' || { echo "the key $fpr has no valid user id for the committer's email $ce" >&2; return 1; }
    echo "$s $fpr"
  }

  local top gd br facts me
  # reenter ran this shell on the script's real path.
  me=$0
  top=$(git rev-parse --show-toplevel) || { echo "land: not in a git worktree" >&2; return 2; }
  [ "$(cd -P -- "$top" && pwd -P)" = "$(pwd -P)" ] || { echo "land: run from the worktree's top, $top" >&2; return 2; }
  top=$(pwd -P)
  # GIT_ATTR_SOURCE is git 2.41's (2.43 fixed merge-tree with it); an older
  # git ignores it without a word and reads the worktree's attributes. A
  # source that does not exist must make this one fail.
  local gv
  gv=$(git version) || return 2
  if ! [[ $gv =~ ([0-9]+)\.([0-9]+) ]] || ((BASH_REMATCH[1] < 2 || (BASH_REMATCH[1] == 2 && BASH_REMATCH[2] < 43))); then
    echo "land: $gv: land.sh needs git 2.43 or newer" >&2; return 2
  fi
  # And the source must matter: one that names nothing (no ref or tag can
  # be called land..probe) makes a git that honours it fail.
  if GIT_ATTR_SOURCE=land..probe git -C "$top" check-attr -a -- .gitattributes >/dev/null 2>&1; then
    echo "land: this git ignores GIT_ATTR_SOURCE: land.sh needs git 2.43 or newer" >&2; return 2
  fi
  gd=$(git rev-parse --path-format=absolute --git-common-dir) || return 2
  # The full name: the short one of a branch a tag shares is heads/<branch>.
  br=$(git symbolic-ref -q HEAD) || { echo "land: HEAD is detached: run from the pull request's branch" >&2; return 2; }
  br=${br#refs/heads/}
  if [ -n "$body" ]; then
    [ -f "$body" ] || { echo "land: no body file $body" >&2; return 2; }
    grep -q GATE_PENDING "$body" || { echo "land: $body has no GATE_PENDING line" >&2; return 2; }
  fi
  git -C "$top" fetch -q --no-tags origin "$spec" || { echo "land: cannot fetch origin main" >&2; return 2; }
  if [ "$(git -C "$top" hash-object --no-filters -- "$me")" != "$(git -C "$top" rev-parse -q --verify "$tip:$self")" ]; then
    echo "land: $0 is not main's $self: run main's copy (git show $tip:$self > <file>; /usr/bin/env -i <variables> /bin/bash -p <file> $*)" >&2
    return 2
  fi
  facts=$(gh pr view "$pr" -R "$R" --json baseRefName,headRefName,isCrossRepository --jq '.baseRefName+" "+.headRefName+" "+(.isCrossRepository|tostring)') ||
    { echo "land: cannot read pull request $pr" >&2; return 2; }
  [ "$facts" = "main $br false" ] || { echo "land: pull request $pr is \"$facts\" (base, head, cross-repository), not \"main $br false\"" >&2; return 2; }

  # A key that cannot sign is known now, not after the wait for CI.
  local signed
  signed=$(sign "$(git -C "$top" rev-parse "$tip^{tree}")" "$(git -C "$top" rev-parse "$tip")" land probe@land.invalid <<<"land.sh: signing probe, on no branch") ||
    { echo "land: cannot sign main's squash with the operator's key" >&2; return 2; }

  say "armed (ADR-189) pr=$pr repo=$R worktree=$top branch=$br signer=${signed#* }"
  waiting_release "$(git -C "$top" rev-parse "$tip")"
  local tmpl=""
  if [ -n "$body" ]; then tmpl="$body.tmpl"; cp -- "$body" "$tmpl" || return 2; fi

  local note="" round st H WANT NWANT r c ok done_n i M B S sent="" first login id wrote an ae shared rd T n gline adv merr rerr verdict msg log subject sbody back="" perr=""
  local lock="${XDG_RUNTIME_DIR:-${TMPDIR:-/tmp}}/iterion-land-${R//\//-}.lock"
  for round in 1 2 3 4 5 6 7 8 9; do
    # A round after a push begins with what became of it: nothing below may
    # say "no merge" of a squash main took.
    if [ -n "$sent" ]; then
      r=$(held "$sent" 10 "$(((poll + 5) / 6))" settled)
      [ "$r" != unread ] || { say "LAND merge-unaccounted: whether main took $sent, pushed by the last round, cannot be read: read main before anything else.${back:+ Its branch waits on the squash; if main never takes it, put it back with $(way_back "$sent" "$H")}"; return 3; }
      if [ "$r" = yes ]; then say "main holds the squash the last round pushed"; watch_main "$sent" "$H" "$M" "${signed#* }"; return; fi
      [ -z "$back" ] || withdraw
    fi
    [ "$round" -le 8 ] || { say "LAND no-merge main-kept-moving"; return 1; }
    st=$(pr_state) || { say "LAND no-merge gh-error"; return 1; }
    case "$st" in "OPEN "*) H=${st#OPEN } ;; *) say "LAND no-merge pr-not-open ($st)"; return 1 ;; esac
    git -C "$top" fetch -q --no-tags origin "$spec" || { say "LAND no-merge fetch-failed"; return 1; }
    [ "$(git -C "$top" rev-parse HEAD)" = "$H" ] || { say "LAND no-merge worktree-head-is-not-the-pr-head ${H:0:9}"; return 1; }
    WANT=$(wanted) || { say "LAND no-merge cannot-read-required-checks"; return 1; }
    NWANT=$(jq length <<<"$WANT")
    # The push moves the head branch: another open pull request on it would
    # carry main's commits into its own base.
    r=$(sharing) || { say "LAND no-merge cannot-read-the-branch's-pull-requests"; return 1; }
    [ -z "$r" ] || { say "LAND no-merge branch-shared-with-another-pull-request: $r"; return 1; }
    r=$(unheld) || { say "LAND no-merge cannot-read-the-rules"; return 1; }
    [ -z "$r" ] || { say "LAND no-merge rule-not-held: $r(land.sh pushes past main's rulesets and holds only the pull request, the checks and the fast-forward)"; return 1; }
    c=""; ok=0
    for ((i = 1; i <= polls; i++)); do
      r=$(gate "$H" "$WANT") || r="[]"
      c=$(jq -r 'map("\(.name)=\(.status)/\(.conclusion)")|join(" ")' <<<"$r")
      ok=$(jq 'map(select(.conclusion=="success"))|length' <<<"$r")
      # A cancelled check not yet replaced by a newer run (a labelled re-run
      # supersedes the first) is pending, not red.
      done_n=$(jq 'map(select(.status=="completed" and .conclusion!="cancelled"))|length' <<<"$r")
      [ "$ok" = "$NWANT" ] && break
      if [ "$done_n" = "$NWANT" ]; then say "checks ${H:0:9}: $c"; say "LAND no-merge required-check-red"; return 1; fi
      sleep "$poll"
    done
    say "checks ${H:0:9}: $c"
    [ "$ok" = "$NWANT" ] || { say "LAND no-merge checks-timeout"; return 1; }
    adv=$(checkruns "$H" | jq -r --argjson want "$WANT" --argjson app "$actions" \
      '[.[]|select((.app.id==$app and (.name as $n|$want|index($n)))|not)|select(.conclusion=="failure" or .conclusion=="timed_out" or .conclusion=="action_required" or .conclusion=="startup_failure")|.name]|unique|join(" ")') || adv="(unread)"
    [ -z "$adv" ] || say "advisory red at ${H:0:9}: $adv"
    # The squash's message is the pull request's title and its commit
    # messages, and GitHub runs no push workflow on a commit whose message
    # holds a skip instruction: main's witness run would never come. Judged
    # each round, before anything is rebased or pushed.
    msg=$(gh pr view "$pr" -R "$R" --json title --jq .title) || { say "LAND no-merge cannot-read-messages"; return 1; }
    log=$(git -C "$top" log --no-show-signature --format=%B "$tip..$H") || { say "LAND no-merge cannot-read-messages"; return 1; }
    if skips <<<"$msg"$'\n'"$log"; then
      say "LAND no-merge skip-instruction-in-message"; return 1
    fi
    M=$(main_sha) || { say "LAND no-merge gh-error"; return 1; }
    # The working tree is the pull request's: its .gitattributes could name
    # a merge driver or a filter the operator's config defines (a driver run
    # with the worktree as working directory loads the pull request's code).
    # Every git command from here reads main's attributes instead.
    export GIT_ATTR_SOURCE=$M
    git -C "$top" fetch -q --no-tags origin "$spec" || { say "LAND no-merge fetch-failed"; return 1; }
    [ "$(git -C "$top" rev-parse "$tip")" = "$M" ] || { say "main moved during the fetch, again"; continue; }
    B=$(git -C "$top" merge-base "$H" "$M") || { say "LAND no-merge no-merge-base"; return 1; }
    if [ "$B" != "$M" ]; then
      shared=$(comm -12 <(git -C "$top" diff --name-only --no-renames "$B" "$H" | sort -u) <(git -C "$top" diff --name-only --no-renames "$B" "$M" | sort -u) | head -10 | tr '\n' ' ')
      if [ -n "$shared" ]; then
        say "main ${B:0:9}..${M:0:9} shares paths with the PR: $shared- rebase, push, CI again"
        [ -z "$(git -C "$top" status --porcelain --untracked-files=no)" ] || { say "LAND no-merge worktree-dirty"; return 1; }
        if ! rerr=$(git -C "$top" rebase -q --no-update-refs "$M" 2>&1); then
          if [ -n "$(git -C "$top" ls-files -u)" ]; then verdict=rebase-conflict; else verdict="rebase-failed: $(head -1 <<<"$rerr")"; fi
          git -C "$top" rebase --abort
          say "LAND no-merge $verdict"; return 1
        fi
        rd=$(git -C "$top" range-diff -s "$B..$H" "$M..HEAD"); echo "$rd"
        if [ -z "$rd" ] || grep -qvE '^ *[0-9]+: +[0-9a-f]+ = +[0-9]+: +[0-9a-f]+ ' <<<"$rd"; then
          git -C "$top" reset -q --keep "$H"
          say "LAND no-merge rebase-not-a-pure-replay"; return 1
        fi
        if [ "$(git -C "$top" rev-parse 'HEAD^{tree}')" != "$(merged "$M" "$H" | head -1)" ]; then
          git -C "$top" reset -q --keep "$H"
          say "LAND no-merge rebase-not-the-merge-tree"; return 1
        fi
        git -C "$top" push -q --no-follow-tags --force-with-lease="refs/heads/$br:$H" --force-if-includes origin "HEAD:refs/heads/$br" || {
          git -C "$top" reset -q --keep "$H"
          say "LAND no-merge push-failed"; return 1
        }
        note="$note Rebased as a pure replay onto \`${M:0:9}\` (shared paths: $shared)."
        say "pushed $(git -C "$top" rev-parse --short HEAD) on ${M:0:9}"
        sleep "$((2 * poll))"; continue
      fi
    fi
    T=$(merged "$M" "$H") || { say "LAND no-merge merge-tree-conflict"; return 1; }
    T=$(head -1 <<<"$T")
    # The squash's subject and body are the title and the commit messages
    # judged this round (no Co-authored-by trailer, whose name a commit's
    # author picks, and no title edited since).
    subject="$msg (#$pr)"
    sbody=$(git -C "$top" log --no-show-signature --reverse --format='* %B' "$B..$H") || { say "LAND no-merge cannot-read-messages"; return 1; }
    # Its author is the pull request's, as GitHub's squash has it: the name
    # and email of its first commit when GitHub reads that commit as the
    # pull request author's, else that account's noreply address. A commit's
    # author line alone is whatever its writer typed.
    first=$(git -C "$top" rev-list --topo-order --no-merges "$B..$H" | tail -1)
    [ -n "$first" ] || { say "LAND no-merge no-commit-to-land"; return 1; }
    if ! read -r login id < <(gh api "repos/$R/pulls/$pr" --jq '.user.login+" "+(.user.id|tostring)') || ! [[ $id =~ ^[0-9]+$ ]] ||
      ! wrote=$(gh api "repos/$R/commits/$first" --jq '.author.login // ""'); then
      say "LAND no-merge cannot-read-the-author"; return 1
    fi
    an=$login ae="$id+$login@users.noreply.github.com"
    if [ "$wrote" = "$login" ]; then
      ae=$(git -C "$top" log -1 --no-show-signature --format=%ae "$first") || { say "LAND no-merge cannot-read-the-author"; return 1; }
      an=$(git -C "$top" log -1 --no-show-signature --format=%an "$first") || { say "LAND no-merge cannot-read-the-author"; return 1; }
      an=${an:-$login}
    fi
    # Signed here, before the pull request's body is written and before the
    # last checks: gpg may wait for a passphrase, and nothing judged before a
    # wait stands after it.
    signed=$(sign "$T" "$M" "$an" "$ae" <<<"$subject"$'\n\n'"$sbody") || { say "LAND no-merge cannot-sign"; return 1; }
    S=${signed% *}
    for ((n = 0; ; n++)); do
      [ "$(release_running)" = 0 ] && break
      [ "$n" -lt "$polls" ] || { say "LAND no-merge release-run-in-progress"; return 1; }
      sleep "$poll"
    done
    if [ -n "$body" ]; then
      gline="Gate (ADR-189 D1): the required checks ($(jq -r 'join(", ")' <<<"$WANT")) are green at \`${H:0:9}\`. Merged as it stands on main \`${M:0:9}\` (D2: \`git merge-tree\` clean, no path shared with main since \`${B:0:9}\`).$note"
      # shellcheck disable=SC2015 # any failure of the three is the refusal
      fill "$tmpl" "$body" "$gline" && ! grep -q GATE_PENDING "$body" && gh pr edit "$pr" -R "$R" --body-file "$body" >/dev/null ||
        { say "LAND no-merge body-update-failed"; return 1; }
    fi
    if ! { exec 6>"$lock" && flock -w "$((poll * polls + 1))" 6; }; then
      say "LAND no-merge lock-unavailable ($lock)"; return 1
    fi
    # Whatever changed since the round began is judged, and named, by the next.
    if stands "$H"; then
      if ! present "$S" "$H"; then
        withdraw
        flock -u 6
        if [ "$(main_sha)" = "$M" ] && [ "$(pr_state)" = "OPEN $H" ]; then
          say "LAND no-merge branch-push-failed: $perr"; return 1
        fi
        say "main=$(main_sha) pr=$(pr_state): the branch did not take the squash, again"; continue
      fi
      # Nothing judged before a wait stands after it. Read once more before the
      # branch goes back, which starts its checks again: one read may fail.
      if ! stands "$S" cancelled && ! stands "$S" cancelled; then
        withdraw
        flock -u 6
        say "main moved, a condition failed or a release run started while the branch took the squash, again"; continue
      fi
      sent=$S
      trap - EXIT
      # The branch is named to be held, not moved: git sends nothing for a ref
      # already there, and refuses both when it is anywhere else.
      if merr=$(LC_ALL=C git -C "$top" push --porcelain --atomic --no-follow-tags --force-with-lease="refs/heads/$br:$S" --force-with-lease="refs/heads/main:$M" \
        origin "$S:refs/heads/$br" "$S:refs/heads/main" 2>&1); then
        flock -u 6
        watch_main "$S" "$H" "$M" "${signed#* }"; return
      fi
      # git names a refusal ref by ref, its own lease's or the forge's.
      # Without that line the connection was lost before the forge answered:
      # it may still take the push after main is read, so main is read for a
      # while, under the lock, and a main that stays put proves nothing. A
      # connection that never opened (git's "Could not read from remote
      # repository", before it sends anything) is a refusal.
      n=20
      ! grep -qE $'^!\t'"$S"':refs/heads/main'$'\t''\[(remote )?rejected\]|^fatal: Could not read from remote repository' <<<"$merr" || n=1
      r=$(held "$S" "$n" "$(((poll + 2) / 3))")
      flock -u 6
      merr=$(tr '\n\t' '  ' <<<"$merr")
      if [ "$r" = yes ]; then
        say "git answered \"$merr\" but main holds the squash"; watch_main "$S" "$H" "$M" "${signed#* }"; return
      fi
      if [ "$n" != 1 ]; then
        say "LAND merge-unaccounted: git answered \"$merr\", and whether main takes $S is not known: read main and the pull request before anything else. Its branch waits on the squash; if main never takes it, put it back with $(way_back "$S" "$H")"; return 3
      fi
      # A refusal git named of a push the forge took all the same: the branch goes
      # back once main is read without the squash, else the next round decides.
      if [ "$r" = no ] || [ "$(main_sha)" = "$M" ]; then withdraw; fi
      # Refused: no merge when nothing moved. Moved or unreadable, it is
      # judged again, from what became of this push.
      if [ "$(main_sha)" = "$M" ] && [ "$(pr_state)" = "OPEN $H" ]; then
        say "LAND no-merge push-refused: $merr"; return 1
      fi
    fi
    flock -u 6
    say "main=$(main_sha) pr=$(pr_state): a condition failed before the merge, again"
  done
}

# skips — whether the text on stdin holds one of GitHub's skip
# instructions: its five bracketed forms, in any case, or a skip-checks
# trailer on a line of its own.
skips() {
  grep -qiE '\[(skip ci|ci skip|no ci|skip actions|actions skip)\]|^skip-checks: ?true[[:space:]]*$'
}

# fill TEMPLATE OUT LINE — OUT is TEMPLATE with each line holding GATE_PENDING
# replaced by LINE, byte for byte otherwise.
fill() {
  local line out=""
  while IFS= read -r line || [ -n "$line" ]; do
    [[ $line == *GATE_PENDING* ]] && line=$3
    out+="$line"$'\n'
  done <"$1"
  printf '%s' "$out" >"$2"
}

# waiting_release MAIN — names each release cut and not finished: one cut on
# MAIN, main's tip, can still be signed.
waiting_release() {
  local refs v base
  refs=$(gh api "repos/$R/git/matching-refs/tags/releaseflow-pending-v" --jq '.[]|(.ref|ltrimstr("refs/tags/releaseflow-pending-"))+" "+.object.sha') ||
    { say "could not read whether a release waits for its signature"; return 0; }
  while read -r v base; do
    [ -n "$v" ] || continue
    if [ "$base" = "$1" ]; then
      say "release $v waits for its signature, which a landing makes stale: https://github.com/$R/blob/main/docs/merge-policy.md#landing-the-cut"
    else
      say "release $v is pending on ${base:0:9}, behind main: the next release run finishes it, or drops it and cuts again"
    fi
  done <<<"$refs"
}

# watch_main SQUASH HEAD MAIN SIGNER — after the push: GitHub's reading of the
# squash and of the pull request, then main's push run of tests.yml on the
# squash or, when a later push cancelled it (main's runs share a concurrency
# group), on the newest push of main that holds the squash.
watch_main() {
  local sq=$1 H=$2 M=$3 signer=$4 w run nw i id ids r verified=unread marked=""
  git --git-dir="$gd" fetch -q --no-tags origin "$spec"
  # GitHub settles the squash and the pull request within seconds, not at
  # once: read here a few times, then again at each poll below.
  settle() {
    [ "$verified" = true ] || verified=$(gh api "repos/$R/commits/$sq" --jq .commit.verification.verified) || verified=unread
    [ -n "$marked" ] || { r=$(pr_state) || r=unreadable; [[ $r != "MERGED "* ]] || marked=1; }
    [ "$verified" = true ] && [ -n "$marked" ]
  }
  # verdict STATUS — what the run ends on: STATUS, or 3 when GitHub settled
  # on anything else than a verified squash and a merged pull request.
  verdict() {
    settle || {
      [ "$verified" = true ] || say "GitHub reads the squash as verified=$verified"
      [ -n "$marked" ] || say "GitHub does not mark pull request $pr merged ($r): close it by hand"
      return 3
    }
    return "$1"
  }
  r=$(held "$sq" 10 "$(((poll + 5) / 6))")
  [ "$r" = yes ] || { say "LAND merge-unaccounted: the push of $sq succeeded, and GitHub's main does not hold it (read: $r): is origin $R?"; return 3; }
  for ((i = 1; i <= 5; i++)); do settle && break; sleep "$((poll / 6))"; done
  say "LAND merged squash=$sq head=$H main=$M signer=$signer verified=$verified"
  waiting_release "$sq"
  w=$sq
  for ((i = 1; i <= polls; i++)); do
    # The push moved the pull request's head as well: its workflows start
    # again on the squash. They ran on the judged head, and main's own run
    # judges the squash.
    # gh prints an error's body on stdout: only a read that succeeded names
    # runs.
    if ids=$(gh api "repos/$R/actions/runs?head_sha=$sq&event=pull_request&per_page=50" --jq '.workflow_runs[]|select(.status!="completed")|.id'); then
      for id in $ids; do
        gh api -X POST "repos/$R/actions/runs/$id/cancel" >/dev/null && say "cancelled the pull request's run $id on the squash"
      done
    fi
    settle || true
    # By branch: the squash is the tip of the head branch as well, for as long
    # as GitHub keeps it.
    run=$(gh api "repos/$R/actions/runs?head_sha=$w&branch=main&event=push&per_page=20" \
      --jq '[.workflow_runs[]|select(.path==".github/workflows/tests.yml")]|max_by(.id)|"\(.status) \(.conclusion) \(.html_url)"')
    case "$run" in
    # A run cancelled by a later push (main's runs share a concurrency
    # group), or none at all (a push GitHub skipped): the newest push run
    # of main that holds the squash witnesses it.
    "completed cancelled "* | "null "*)
      git --git-dir="$gd" fetch -q --no-tags origin "$spec"
      nw=$(gh api "repos/$R/actions/runs?branch=main&event=push&per_page=20" \
        --jq '[.workflow_runs[]|select(.path==".github/workflows/tests.yml")]|max_by(.id)|.head_sha')
      if [ -n "$nw" ] && [ "$nw" != "$w" ] && git --git-dir="$gd" merge-base --is-ancestor "$sq" "$nw"; then
        say "main run of ${w:0:9} cancelled or skipped; following ${nw:0:9}"; w=$nw
      fi
      ;;
    "completed success "*) say "MAINRUN ${run#completed } (head ${w:0:9})"; verdict 0; return ;;
    completed*) say "MAINRUN ${run#completed } (head ${w:0:9})"; verdict 3; return ;;
    esac
    sleep "$poll"
  done
  say "MAINRUN timeout"; verdict 3
}

main "$@"; exit
