#!/usr/bin/env bash
# Prepare a tap update on its own branch, for a maintainer to open as a pull
# request, instead of pushing to main.
#
# Usage:
#   scripts/brew-tap-pr.sh branch  <tag>   # switch to this tag's tap branch
#   scripts/brew-tap-pr.sh publish <tag>   # commit the tap through the API, print the compare link
#
# No workflow opens a pull request here: the repository setting that lets
# GitHub Actions create and approve them stays off (ADR-187, decision D1).
# publish writes the tap commit on `chore/brew-tap-<tag>` through the GraphQL
# API (createCommitOnBranch), which GitHub signs, and prints a compare link,
# titled with the tap title, to the run's summary; a maintainer opens the
# pull request from it, and its checks run as for any maintainer's. A later
# pass that commits to that open pull request's branch does so as the job
# token: the runs that commit starts wait for a maintainer's approval
# ("Approve workflows to run").
#
# The job token never moves an existing ref: GitHub may refuse to move a
# branch onto commits that change workflow files, a permission the job token
# cannot hold. A branch rebuilt from main is deleted from the tip `branch`
# read, then created again at main's commit.
#
# Only `chore/brew-tap-vX.Y.Z` names a tap branch: a maintainer's
# `chore/brew-tap-notes` is neither newer tap work nor superseded, and is
# never deleted.
#
# Called by brew-update.yml after each release pipeline, and by its backfill
# dispatch, so both subcommands are idempotent. A tag's branch is built on
# only while this repository's own pull request for it is open; otherwise it
# is rebuilt from main, which loses nothing: each pass rewrites the tap from
# every artefact the tag's release holds at that moment, so the later of the
# CLI and desktop passes writes both the formula and the cask. Branches
# outlive their merged or closed pull request here (delete_branch_on_merge is
# off), and building on one would carry main's past into the next PR.
#
# `branch` expects a git repo on `main` with `origin` fetchable and `gh`
# authenticated (it reads whether the tag's PR is open); `publish` expects
# the tap files already rewritten by scripts/update-brew-tap.sh,
# GITHUB_REPOSITORY, and `gh` authenticated (GH_TOKEN) as an identity that
# may write the repository's contents and close its pull requests.
set -euo pipefail
# A failure inside $(…) stops the run too, as everywhere else.
shopt -s inherit_errexit
export LC_ALL=C

cmd="${1:?usage: brew-tap-pr.sh <branch|publish> <tag>}"
tag="${2:?usage: brew-tap-pr.sh <branch|publish> <tag>}"
branch="chore/brew-tap-${tag}"
tap_files=(Formula/iterion.rb Cask/iterion-desktop.rb)
zero_oid=0000000000000000000000000000000000000000
# A tap branch's tag: a release tag, nothing else. The jq and awk filters
# below spell the same shape.
tap_tag_re='^v[0-9]+\.[0-9]+\.[0-9]+$'

# version_lt A B: version A sorts strictly before version B under `sort -V`,
# the order the workflow's downgrade guard compares tags in.
version_lt() {
  [ "$1" != "$2" ] && printf '%s\n%s\n' "$1" "$2" | sort -V -C
}

# This repository's own open PR for BRANCH, empty if none. `gh pr list
# --head` matches the branch NAME, whoever owns the head: a pull request from
# a fork named like a tap branch — anyone can open one on a public
# repository — is never this repository's tap PR.
own_open_pr() {
  gh pr list --state open --head "$1" --json number,isCrossRepository \
    --jq '[.[] | select(.isCrossRepository | not)][0].number // empty'
}

# closed_only BRANCH: "1" when this repository's own pull requests for BRANCH
# exist and every one was closed without merging — a tap update a maintainer
# turned down — and empty otherwise.
closed_only() {
  gh pr list --state all --head "$1" --json state,isCrossRepository \
    --jq '[.[] | select(.isCrossRepository | not) | .state] | if length > 0 and all(. == "CLOSED") then "1" else empty end'
}

# The tip of origin's refs/heads/BRANCH, empty if absent. `git ls-remote`
# matches ref names by their tail (a `backup/<branch>` matches too), so the
# ref is compared whole.
remote_tip() {
  git ls-remote origin "refs/heads/$1" | awk -v ref="refs/heads/$1" '$2 == ref { print $1 }'
}

# version_of TEXT: the first `version "…"` value in TEXT, empty if none.
version_of() {
  sed -n 's/^[[:space:]]*version[[:space:]]*"\([^"]*\)".*/\1/p' <<<"$1" | head -n1
}

# graphql: send the request on stdin, a {query, variables} document, and
# print the response. gh exits non-zero on a response carrying errors.
graphql() {
  gh api graphql --input - "$@"
}

# update_ref NAME BEFORE AFTER: create NAME at AFTER (BEFORE the zero oid:
# refused when it exists) or delete it (AFTER the zero oid: refused when
# origin's ref is not at BEFORE). Never both non-zero: the job token never
# moves an existing ref (header).
update_ref() {
  if [ "$2" != "$zero_oid" ] && [ "$3" != "$zero_oid" ]; then
    echo "::error::update_ref would move $1 from $2 to $3" >&2
    exit 1
  fi
  jq -n --arg repo "$repo_id" --arg name "$1" --arg before "$2" --arg after "$3" '{
    query: "mutation($input: UpdateRefsInput!) { updateRefs(input: $input) { clientMutationId } }",
    variables: {input: {repositoryId: $repo, refUpdates: [{name: $name, beforeOid: $before, afterOid: $after}]}}
  }' | graphql >/dev/null
}

# commit_tap EXPECTED HEADLINE: commit the tap files, as they are in the work
# tree, on the tag's branch over EXPECTED (refused when the branch moved
# since), and print the new commit's oid.
commit_tap() {
  local formula cask
  formula="$(base64 <"${tap_files[0]}" | tr -d '\n')"
  cask="$(base64 <"${tap_files[1]}" | tr -d '\n')"
  jq -n --arg repo "$GITHUB_REPOSITORY" --arg branch "$branch" --arg expected "$1" --arg headline "$2" \
    --arg fpath "${tap_files[0]}" --arg formula "$formula" --arg cpath "${tap_files[1]}" --arg cask "$cask" '{
    query: "mutation($input: CreateCommitOnBranchInput!) { createCommitOnBranch(input: $input) { commit { oid } } }",
    variables: {input: {
      branch: {repositoryNameWithOwner: $repo, branchName: $branch},
      expectedHeadOid: $expected,
      message: {headline: $headline},
      fileChanges: {additions: [{path: $fpath, contents: $formula}, {path: $cpath, contents: $cask}]}
    }}
  }' | graphql --jq '.data.createCommitOnBranch.commit.oid'
}

case "$cmd" in
branch)
  # Build on this tag's own branch while its PR is open, so a second pass
  # adds to that pull request instead of resetting it. Any other remote
  # branch of that name is a leftover or a branch still waiting for its pull
  # request, and is rebuilt from main (checked out): this pass rewrites the
  # tap from every artefact the release holds. The remote branch, when there
  # is one, is fetched either way: its tip is the only one publish replaces,
  # so a push made to it after this point is refused rather than overwritten.
  # Without one, the remote-tracking ref a full checkout left goes, so that
  # publish expects the branch absent.
  start="$(git rev-parse HEAD)"
  open_pr="$(own_open_pr "$branch")"
  tip="$(remote_tip "$branch")"
  if [ -n "$tip" ]; then
    git fetch --quiet origin "+refs/heads/${branch}:refs/remotes/origin/${branch}"
  elif git rev-parse --quiet --verify "refs/remotes/origin/${branch}" >/dev/null; then
    git update-ref -d "refs/remotes/origin/${branch}"
  fi
  if [ -n "$open_pr" ] && [ -n "$tip" ]; then
    git checkout -B "$branch" "refs/remotes/origin/${branch}"
    echo "on ${branch}, the branch of open PR #${open_pr}"
  else
    git checkout -B "$branch"
    echo "on ${branch}, from $(git rev-parse --short HEAD)"
  fi
  # The steps after this one run scripts/ from the work tree: the tap's
  # writer, the CLI verifier it calls, this script's publish. They are the
  # commit the run checked out, never the tap branch's copies: that branch
  # takes pushes without review, and one prepared before a change to them
  # would keep running the old ones. publish commits the tap files alone, so
  # the restored scripts never reach the branch.
  git checkout "$start" -- scripts
  ;;

publish)
  # A pre-release never takes the tap: `sort -V` orders a `-rc` suffix ABOVE
  # its own final, so an open rc tap PR would silently block that final's
  # update. Refuse loudly instead — the final's run publishes normally.
  case "${tag#v}" in
    *-*) echo "not tapping ${tag}: pre-release tags do not take the tap; wait for the final"; exit 0 ;;
  esac
  # The tag names a branch and goes into a URL: a release tag, nothing else.
  if ! [[ "$tag" =~ $tap_tag_re ]]; then
    echo "::error::refusing tag '${tag}': a tap update takes a release tag vX.Y.Z" >&2
    exit 1
  fi
  : "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY names the repository the tap commit is written to}"

  # Every open tap PR as "<number> <tag>", read once: the guard below and the
  # close at the end judge the same list.
  open_taps="$(gh pr list --state open --limit 100 --json number,headRefName,isCrossRepository \
    --jq '.[] | select(.isCrossRepository | not) | select(.headRefName | test("^chore/brew-tap-v[0-9]+\\.[0-9]+\\.[0-9]+$")) | "\(.number) \(.headRefName | ltrimstr("chore/brew-tap-"))"')"
  # Every tap branch origin holds as "<oid> <tag>", read once: a branch is
  # also how a tap update waits for the maintainer who opens its pull
  # request. The pattern matches ref tails, so the name is compared whole,
  # and only a release tag's branch counts.
  tap_branches="$(git ls-remote origin 'refs/heads/chore/brew-tap-*' |
    awk '$2 ~ /^refs\/heads\/chore\/brew-tap-v[0-9]+\.[0-9]+\.[0-9]+$/ { print $1, substr($2, length("refs/heads/chore/brew-tap-") + 1) }')"

  # A run for an older tag — a re-run, a dispatch, a delayed run — can come
  # after newer tap work was prepared, opened or published. Its formula would
  # walk the tap back, so it ends here: nothing written, nothing closed.
  git fetch --quiet origin main
  # An absent formula path means nothing is published yet (first publication,
  # or a moved formula) — not a fallback for a failed fetch: `set -e` already
  # killed the run above if the fetch itself failed.
  formula="$(git show origin/main:Formula/iterion.rb 2>/dev/null || true)"
  published="$(sed -n '/^[[:space:]]*version[[:space:]]*"/{s/^[[:space:]]*version[[:space:]]*"\([^"]*\)".*/\1/p;q;}' <<<"$formula")"
  newer=""
  if [ -n "$published" ] && version_lt "${tag#v}" "$published"; then
    newer="main publishes ${published}"
  fi
  while read -r number other; do
    [ -n "$number" ] || continue
    if version_lt "${tag#v}" "${other#v}"; then
      newer="${newer:+${newer}; }tap PR #${number} is open for ${other}"
    fi
  done <<<"$open_taps"
  while read -r oid other; do
    [ -n "$oid" ] || continue
    version_lt "${tag#v}" "${other#v}" || continue
    # Read into a variable first: a failed gh inside `[ … ]` would read as a
    # branch whose pull request was turned down.
    turned_down="$(closed_only "chore/brew-tap-${other}")"
    if [ -z "$turned_down" ]; then
      newer="${newer:+${newer}; }branch chore/brew-tap-${other} holds the tap for ${other}"
    fi
  done <<<"$tap_branches"
  if [ -n "$newer" ]; then
    echo "not publishing ${tag}, older than the tap's newer work: ${newer}"
    exit 0
  fi

  # Nothing below main's versions leaves this run: an open PR's branch can sit
  # under a main that moved since, and committing on it would walk the tap
  # back. Refused before any write, and without the sweep below — this run
  # lands nothing, so it supersedes nothing.
  behind=""
  for f in "${tap_files[@]}"; do
    ours="$(version_of "$(cat "$f" 2>/dev/null || true)")"
    theirs="$(version_of "$(git show "origin/main:$f" 2>/dev/null || true)")"
    if [ -n "$ours" ] && [ -n "$theirs" ] && version_lt "$ours" "$theirs"; then
      behind="${behind:+${behind}; }${f} ${ours} below main's ${theirs}"
    fi
  done
  if [ -n "$behind" ]; then
    echo "not publishing ${tag}: it would walk the tap back (${behind})"
    exit 0
  fi

  repo_id="$(gh api "repos/${GITHUB_REPOSITORY}" --jq .node_id)"
  [ -n "$repo_id" ] || { echo "::error::gh printed no node id for ${GITHUB_REPOSITORY}" >&2; exit 1; }

  # The tap commit goes over the commit `branch` built on: the open PR's tip,
  # or main's. A branch rebuilt from main is first deleted, from the tip
  # `branch` saw only, so a push made to it since is refused, never
  # overwritten, then created at main's commit, refused if it exists again;
  # the commit's own expected head is the last compare-and-swap.
  base="$(git rev-parse HEAD)"
  seen="$(git rev-parse --quiet --verify "refs/remotes/origin/${branch}" || true)"
  title="chore(brew): update tap to ${tag}"
  committed=""
  for f in "${tap_files[@]}"; do
    [ -s "$f" ] || { echo "::error::${f} is missing or empty: no tap commit without both files" >&2; exit 1; }
  done
  if git diff --quiet HEAD -- "${tap_files[@]}"; then
    # Not an error: the second pipeline's pass sees artefacts the first
    # already wrote, and a re-run of the same pass sees its own commit.
    echo "tap already up to date for ${tag}, nothing to commit"
  else
    if [ "$seen" != "$base" ]; then
      if [ -n "$seen" ]; then
        # Deleting the head branch of a pull request closes it: one opened
        # since `branch` looked is left alone, and the run asks for another.
        opened="$(own_open_pr "$branch")"
        if [ -n "$opened" ]; then
          echo "::error::PR #${opened} opened on ${branch} during this run: re-run brew-update to commit onto it" >&2
          exit 1
        fi
        update_ref "refs/heads/${branch}" "$seen" "$zero_oid"
      fi
      update_ref "refs/heads/${branch}" "$zero_oid" "$base"
    fi
    # No `[skip ci]` anywhere in that headline on purpose: the required
    # checks must REPORT on the pull request. The heavy ones report by
    # skipping, keyed on its title and on this headline, under which a
    # single-commit pull request is squashed — tests.yml's header says why,
    # and `brand` verifies the PR touches the tap alone. Keep the prefix:
    # internal/ciguard pins it to that skip.
    committed="$(commit_tap "$base" "$title")"
    if ! [[ "$committed" =~ ^[0-9a-f]{40}$ ]]; then
      echo "::error::createCommitOnBranch returned '${committed}', not a commit oid" >&2
      exit 1
    fi
    echo "committed ${committed} on ${branch}, signed by GitHub"
  fi

  # One open PR per tag. `--head` matches the branch, so a merged PR whose
  # branch was recreated does not count.
  existing="$(own_open_pr "$branch")"
  if [ -n "$existing" ]; then
    echo "PR #${existing} already open for ${branch}${committed:+; the commit above updated it}"
  elif [ -z "$committed" ]; then
    # Nothing committed and no PR open: the branch was rebuilt from main and
    # the tap files did not move. That is main carrying this tag's tap only if
    # one of its files is at the tag; otherwise no artefact was read (a failed
    # download, a release without them), and this run supersedes nothing.
    on_main=""
    for f in "${tap_files[@]}"; do
      if [ "$(version_of "$(git show "origin/main:$f" 2>/dev/null || true)")" = "${tag#v}" ]; then
        on_main=1
      fi
    done
    if [ -z "$on_main" ]; then
      echo "::error::nothing to commit for ${tag}, and main's tap is not at it: the release's artefacts were not read (see the download and update steps)" >&2
      exit 1
    fi
    echo "main already carries the tap for ${tag}: nothing for a pull request"
  else
    server="${GITHUB_SERVER_URL:-https://github.com}"
    body="Homebrew formula + cask for \`${tag}\`, generated by \`scripts/update-brew-tap.sh\` and committed by brew-update.yml through the API (signed by GitHub)."
    query="$(jq -rn --arg title "$title" --arg body "$body" '"expand=1&title=\($title | @uri)&body=\($body | @uri)"')"
    url="${server}/${GITHUB_REPOSITORY}/compare/main...${branch}?${query}"
    echo "open the tap pull request: ${url}"
    if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
      {
        echo "### Homebrew tap for ${tag}"
        echo
        echo "\`${branch}\` carries the tap commit ${committed}. [Open the pull request](${url}): no workflow opens it (ADR-187, D1)."
      } >>"$GITHUB_STEP_SUMMARY"
    fi
  fi

  # Tap work for an EARLIER tag is superseded, not to be merged: its formula
  # would downgrade the published version. Close its pull request, then drop
  # its branch, like a branch that still waits for one, from the tip read
  # above only: `gh pr close --delete-branch` would delete whatever the
  # branch holds by then. A branch pushed to since is left, and named; the
  # others still go, and the run fails at the end.
  while read -r number other; do
    [ -n "$number" ] || continue
    version_lt "${other#v}" "${tag#v}" || continue
    echo "closing superseded tap PR #${number} (${other})"
    gh pr close "$number" --comment "Superseded by the tap update for \`${tag}\`."
  done <<<"$open_taps"
  kept=""
  while read -r oid other; do
    [ -n "$oid" ] || continue
    version_lt "${other#v}" "${tag#v}" || continue
    echo "deleting superseded tap branch chore/brew-tap-${other}"
    if ! update_ref "refs/heads/chore/brew-tap-${other}" "$oid" "$zero_oid"; then
      kept="${kept:+${kept}, }chore/brew-tap-${other}"
    fi
  done <<<"$tap_branches"
  if [ -n "$kept" ]; then
    echo "::error::superseded tap branches not deleted from the tip this run read (pushed to since, or the API refused: gh's error above): ${kept}" >&2
    exit 1
  fi
  ;;

*)
  echo "unknown subcommand: ${cmd}" >&2
  exit 2
  ;;
esac
