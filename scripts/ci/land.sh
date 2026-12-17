#!/usr/bin/env bash
# land.sh — the guarded merge of one pull request, on the owner's direct go
# (ADR-189 D2 and D4; docs/merge-policy.md#the-ci-is-the-gate).
#
# Usage: bash <main's copy> <pr> [body-file]
#   with the pull request's worktree, on its head branch, as working
#   directory. The door is main's copy, materialized outside the worktree
#   (git show origin/main:scripts/ci/land.sh > <file>): a copy the pull
#   request carries, or a command its Taskfile defines, is the pull request's
#   own gate. The script checks its bytes are origin/main's, which catches a
#   stale copy, not a hostile one; and, since main's copy runs, it refuses
#   an environment the worktree controls: a BASH_ENV or ENV startup file, a
#   PATH entry inside the worktree; functions inherited from the environment
#   are dropped before anything runs (docs/merge-policy.md#the-ci-is-the-gate
#   gives the command).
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
#     jobs run main's helper, which a merge moves), the head is pinned
#     by --match-head-commit, and one merge runs at a time per user and
#     repository (a lock under XDG_RUNTIME_DIR), which narrows, without
#     closing, the window in which main moves between the last read and the
#     merge (GitHub's merge pins no base; the tree check below reports it).
# It names the red advisory checks at the head. With a body file, the file's
# GATE_PENDING line becomes the gate line, written to the pull request before
# the merge (the file keeps its template beside it, <body-file>.tmpl). A
# merge gh refuses is no merge, said once; one gh reports as failed after
# GitHub made it is followed like any other. After the merge, the squash
# commit's tree must be the merge-tree it predicted, and it follows main's
# push run of tests.yml that holds the squash to its end.
#
# Output: timestamped lines on stdout. The verdict is `LAND <verdict> ...`,
# then `MAINRUN <conclusion> <url>`. Exit status: 0 merged and main's run
# green; 1 no merge; 2 usage or environment; 3 merged, but main's run is not
# green or the squash tree is not the predicted one (main is fixed first).
#
# Knobs: LAND_REPO (iterion-cloud/iterion), LAND_POLL (seconds between two
# reads, 30), LAND_POLLS (reads per wait, 240), LAND_EXTRA_CHECKS (contexts
# required beside the ruleset's, space-separated).
set -uo pipefail
# Functions exported into the environment (BASH_FUNC_*) would shadow the
# tools this script calls: none survives.
while read -r _ _ inherited; do unset -f "$inherited"; done < <(declare -F)

main() {
  local pr=${1:-} body=${2:-}
  if ! [[ $pr =~ ^[1-9][0-9]*$ ]] || [ $# -gt 2 ]; then
    echo "usage: scripts/ci/land.sh <pr> [body-file]" >&2
    return 2
  fi
  local R=${LAND_REPO:-iterion-cloud/iterion} poll=${LAND_POLL:-30} polls=${LAND_POLLS:-240}
  local actions=15368 self=scripts/ci/land.sh
  local tool
  for tool in gh git jq flock; do
    command -v "$tool" >/dev/null || { echo "land: $tool is not on PATH" >&2; return 2; }
  done
  unset GIT_AUTHOR_NAME GIT_AUTHOR_EMAIL GIT_COMMITTER_NAME GIT_COMMITTER_EMAIL

  say() { echo "$(date -u +%H:%M:%SZ) $*"; }
  # The contexts main's ruleset requires, every page of every active rule
  # (repository and organization).
  required() {
    gh api --paginate "repos/$R/rules/branches/main?per_page=100" --jq '.[]|select(.type=="required_status_checks")|.parameters.required_status_checks[].context' |
      grep . | sort -u | jq -R . | jq -sc .
  }
  # The newest run of each check name at a sha, every app's: the caller
  # selects GitHub Actions' for the gate.
  checkruns() { gh api --paginate "repos/$R/commits/$1/check-runs?per_page=100" | jq -s '[.[].check_runs[]]|group_by([.app.id,.name])|map(max_by(.id))'; }
  gate() { checkruns "$1" | jq --argjson want "$2" --argjson app "$actions" '[.[]|select(.app.id==$app)|select(.name as $n|$want|index($n))]'; }
  main_sha() { gh api "repos/$R/git/ref/heads/main" --jq .object.sha; }
  pr_state() { gh pr view "$pr" -R "$R" --json state,headRefOid --jq '.state+" "+.headRefOid'; }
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

  local top gd br facts me entry
  if [ -n "${BASH_ENV:-}${ENV:-}" ]; then
    echo "land: BASH_ENV or ENV is set, so a startup file ran before this script: run it with a clean environment" >&2
    return 2
  fi
  me=$(realpath -- "$0") || return 2
  top=$(git rev-parse --show-toplevel) || { echo "land: not in a git worktree" >&2; return 2; }
  top=$(realpath -- "$top") || return 2
  # An empty entry is the working directory, the worktree.
  while IFS= read -r -d: entry; do
    case "$(realpath -m -- "${entry:-.}")/" in
    "$top"/*) echo "land: PATH entry \"$entry\" lies in the worktree, which the pull request controls: run with a PATH outside it" >&2; return 2 ;;
    esac
  done <<<"$PATH:"
  gd=$(git rev-parse --path-format=absolute --git-common-dir) || return 2
  br=$(git symbolic-ref --short -q HEAD) || { echo "land: HEAD is detached: run from the pull request's branch" >&2; return 2; }
  if [ -n "$body" ]; then
    [ -f "$body" ] || { echo "land: no body file $body" >&2; return 2; }
    grep -q GATE_PENDING "$body" || { echo "land: $body has no GATE_PENDING line" >&2; return 2; }
  fi
  git -C "$top" fetch -q origin main || { echo "land: cannot fetch origin main" >&2; return 2; }
  if [ "$(git -C "$top" hash-object --no-filters -- "$me")" != "$(git -C "$top" rev-parse -q --verify "origin/main:$self")" ]; then
    echo "land: $0 is not main's $self: run main's copy (git show origin/main:$self > <file>; bash <file> $*)" >&2
    return 2
  fi
  facts=$(gh pr view "$pr" -R "$R" --json baseRefName,headRefName,isCrossRepository --jq '.baseRefName+" "+.headRefName+" "+(.isCrossRepository|tostring)') ||
    { echo "land: cannot read pull request $pr" >&2; return 2; }
  [ "$facts" = "main $br false" ] || { echo "land: pull request $pr is \"$facts\" (base, head, cross-repository), not \"main $br false\"" >&2; return 2; }

  say "armed (ADR-189) pr=$pr repo=$R worktree=$top branch=$br"
  local tmpl=""
  if [ -n "$body" ]; then tmpl="$body.tmpl"; cp -- "$body" "$tmpl" || return 2; fi

  local note="" round st H WANT NWANT r c ok done_n i M B shared rd T n gline adv merr
  local lock="${XDG_RUNTIME_DIR:-${TMPDIR:-/tmp}}/iterion-land-${R//\//-}.lock"
  for round in 1 2 3 4 5 6 7 8 9; do
    [ "$round" -le 8 ] || { say "LAND no-merge main-kept-moving"; return 1; }
    st=$(pr_state) || { say "LAND no-merge gh-error"; return 1; }
    case "$st" in "OPEN "*) H=${st#OPEN } ;; *) say "LAND no-merge pr-not-open ($st)"; return 1 ;; esac
    git -C "$top" fetch -q origin main || { say "LAND no-merge fetch-failed"; return 1; }
    [ "$(git -C "$top" rev-parse HEAD)" = "$H" ] || { say "LAND no-merge worktree-head-is-not-the-pr-head ${H:0:9}"; return 1; }
    # The floor holds on the ruleset's own contexts: extras add to them.
    WANT=$(required) && [ "$(jq length <<<"$WANT")" -ge 4 ] || { say "LAND no-merge cannot-read-required-checks"; return 1; }
    WANT=$(jq -c --arg extra "${LAND_EXTRA_CHECKS:-}" '. + ($extra|split(" ")|map(select(. != "")))|unique' <<<"$WANT") || { say "LAND no-merge cannot-read-required-checks"; return 1; }
    NWANT=$(jq length <<<"$WANT")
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
    M=$(main_sha) || { say "LAND no-merge gh-error"; return 1; }
    git -C "$top" fetch -q origin main || { say "LAND no-merge fetch-failed"; return 1; }
    [ "$(git -C "$top" rev-parse origin/main)" = "$M" ] || { say "main moved during the fetch, again"; continue; }
    B=$(git -C "$top" merge-base "$H" "$M") || { say "LAND no-merge no-merge-base"; return 1; }
    if [ "$B" != "$M" ]; then
      shared=$(comm -12 <(git -C "$top" diff --name-only --no-renames "$B" "$H" | sort -u) <(git -C "$top" diff --name-only --no-renames "$B" "$M" | sort -u) | head -10 | tr '\n' ' ')
      if [ -n "$shared" ]; then
        say "main ${B:0:9}..${M:0:9} shares paths with the PR: $shared- rebase, push, CI again"
        [ -z "$(git -C "$top" status --porcelain --untracked-files=no)" ] || { say "LAND no-merge worktree-dirty"; return 1; }
        if ! git -C "$top" rebase -q --no-update-refs "$M"; then
          git -C "$top" rebase --abort
          say "LAND no-merge rebase-conflict"; return 1
        fi
        rd=$(git -C "$top" range-diff -s "$B..$H" "$M..HEAD"); echo "$rd"
        if [ -z "$rd" ] || grep -qvE '^ *[0-9]+: +[0-9a-f]+ = +[0-9]+: +[0-9a-f]+ ' <<<"$rd"; then
          git -C "$top" reset -q --keep "$H"
          say "LAND no-merge rebase-not-a-pure-replay"; return 1
        fi
        if [ "$(git -C "$top" rev-parse 'HEAD^{tree}')" != "$(git -C "$top" merge-tree --write-tree "$M" "$H" | head -1)" ]; then
          git -C "$top" reset -q --keep "$H"
          say "LAND no-merge rebase-not-the-merge-tree"; return 1
        fi
        git -C "$top" push -q --force-with-lease="$br:$H" --force-if-includes origin "$br" || {
          git -C "$top" reset -q --keep "$H"
          say "LAND no-merge push-failed"; return 1
        }
        note="$note Rebased as a pure replay onto \`${M:0:9}\` (shared paths: $shared)."
        say "pushed $(git -C "$top" rev-parse --short HEAD) on ${M:0:9}"
        sleep "$((2 * poll))"; continue
      fi
    fi
    T=$(git -C "$top" merge-tree --write-tree "$M" "$H") || { say "LAND no-merge merge-tree-conflict"; return 1; }
    T=$(head -1 <<<"$T")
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
    exec 6>"$lock"; flock 6
    if [ "$(main_sha)" = "$M" ] && [ "$(pr_state)" = "OPEN $H" ] &&
      [ "$(gate "$H" "$WANT" | jq 'map(select(.conclusion=="success"))|length')" = "$NWANT" ] &&
      [ "$(release_running)" = 0 ]; then
      if merr=$(gh pr merge "$pr" -R "$R" --squash --match-head-commit "$H" 2>&1); then
        flock -u 6
        watch_main "$H" "$M" "$T"; return
      fi
      flock -u 6
      # gh can fail after GitHub merged (a timeout, a 502): the state says.
      if [ "$(gh pr view "$pr" -R "$R" --json state --jq .state)" = MERGED ]; then
        say "gh answered \"$(tr '\n' ' ' <<<"$merr")\" but the pull request is merged"
        watch_main "$H" "$M" "$T"; return
      fi
      say "LAND no-merge merge-refused: $(tr '\n' ' ' <<<"$merr")"; return 1
    fi
    flock -u 6
    say "main=$(main_sha) pr=$(pr_state): a condition failed before the merge, again"
  done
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

# watch_main HEAD MAIN TREE — after the merge: the squash tree against the
# predicted merge-tree, then main's push run of tests.yml on the squash or,
# when a later push cancelled it (main's runs share a concurrency group), on
# the newest push of main that holds the squash.
watch_main() {
  local H=$1 M=$2 T=$3 sq tv w run nw i status=0
  sq=$(gh pr view "$pr" -R "$R" --json mergeCommit --jq .mergeCommit.oid)
  git --git-dir="$gd" fetch -q origin main
  if [ "$(git --git-dir="$gd" rev-parse -q --verify "$sq^{tree}")" = "$T" ]; then tv="tree=merge-tree"; else
    tv="TREE-DIFFERS squash=$(git --git-dir="$gd" rev-parse -q --verify "$sq^{tree}") predicted=$T"; status=3
  fi
  say "LAND merged squash=$sq head=$H main=$M $tv"
  w=$sq
  for ((i = 1; i <= polls; i++)); do
    run=$(gh api "repos/$R/actions/runs?head_sha=$w&event=push&per_page=20" \
      --jq '[.workflow_runs[]|select(.path==".github/workflows/tests.yml")]|max_by(.id)|"\(.status) \(.conclusion) \(.html_url)"')
    case "$run" in
    "completed cancelled "*)
      git --git-dir="$gd" fetch -q origin main
      nw=$(gh api "repos/$R/actions/runs?branch=main&event=push&per_page=20" \
        --jq '[.workflow_runs[]|select(.path==".github/workflows/tests.yml")]|max_by(.id)|.head_sha')
      if [ -n "$nw" ] && [ "$nw" != "$w" ] && git --git-dir="$gd" merge-base --is-ancestor "$sq" "$nw"; then
        say "main run of ${w:0:9} cancelled; following ${nw:0:9}"; w=$nw
      fi
      ;;
    "completed success "*) say "MAINRUN ${run#completed } (head ${w:0:9})"; return "$status" ;;
    completed*) say "MAINRUN ${run#completed } (head ${w:0:9})"; return 3 ;;
    esac
    sleep "$poll"
  done
  say "MAINRUN timeout"; return 3
}

main "$@"; exit
