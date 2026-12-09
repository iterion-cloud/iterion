---
name: forge-mr-create
description: How to push the current run's branch with plain git and write the title and body of the ONE pull request (merge request on GitLab) the workflow then opens through the server. You hold no forge credential and call no forge API. Read this before the finalize_mr node pushes anything.
---

<!-- DIVERGED copy — a declared variant of the forge-mr-create.md family
     (internal/skillshare/families.go), carrying docs-refresh's own
     amend-mode delta (§4) on top of the shared skill. Do NOT blind-sync it
     from the source (bots/app-dev/skills/forge-mr-create.md): port shared
     fixes by hand, keep the delta, and re-pin with `task skills:bless`
     (docs/agents/bots/skills.md). -->

# Shipping a finished run as one pull request

You turn the commits this run produced into ONE pushed branch, and you
write the title and the body of the pull request (PR; merge request on
GitLab) that will carry it. You push and write — you do NOT edit, fix,
or re-commit the workspace, and you do NOT open the pull request
yourself.

## Who does what

- **You** push the run's HEAD to a branch with plain `git push`, and
  write the pull request's title and body.
- **The workflow's `open_pull` step** — deterministic, no model — opens
  the pull request from your branch through the iterion server, with the
  run's own grant, and posts the back-link on the source issue.

You hold no forge credential and need none. The run's git reaches
`origin` through the runner's git gateway on a cloud run, and through the
host's own git configuration on a local one. The gateway lets this run
create new branches and update the branches this same run created, and
nothing else: an existing branch the run did not create is refused, the
default branch included. A run launched ON a pull request whose head the
server verified is granted that pull request's head branch instead
(`pr_head`): it may update that one branch, and no other. So:

- never look for a token, never read a mounted secret file, never export
  a forge CLI's token variable;
- never call a forge CLI or API — no `gh`, no `glab`, no `curl` to the
  forge — to open, find or comment on anything;
- never put a credential in a remote URL (`https://user:token@…`).

A push the gateway refuses is an answer, not a puzzle to work around:
report it (below).

## Fresh repository (created for this run — no remote branches yet)

When the run targeted a repository CREATED at launch, `origin` exists
but has no branches (`git ls-remote --heads origin` is empty). There is
no base to open a pull request against — the FIRST push IS the
publication:

1. `git push -u origin HEAD` — publishes the current branch; on an
   empty repository it becomes the default branch.
2. Set `pushed=true`, `fresh_repo=true`, `branch=<the current branch>`.
   No pull request follows (one needs base ≠ head).
3. Only from the SECOND run onward (a remote default branch exists) does
   the normal branch → pull request flow below apply.

## 0. Resolve the base, then check there are commits to ship

The CWD is the run's git worktree (or clone). First resolve the BASE the
pull request will target. Use the `mr_base` input when it is non-empty;
otherwise resolve the repository's DEFAULT branch from the origin remote
— never hardcode `main`:

```
BASE="$mr_base"                                  # from input; may be empty
if [ -z "$BASE" ]; then
  # Default branch as the remote advertises it (origin/HEAD).
  BASE="$(git symbolic-ref refs/remotes/origin/HEAD 2>/dev/null | sed 's@^refs/remotes/origin/@@')"
fi
if [ -z "$BASE" ]; then
  # origin/HEAD not set (fresh clone / no remote HEAD ref). Ask the remote.
  BASE="$(git remote show origin 2>/dev/null | sed -n 's/.*HEAD branch: //p')"
  # Cache it so the symbolic-ref lookup works next time.
  [ -n "$BASE" ] && git remote set-head origin "$BASE" >/dev/null 2>&1 || true
fi
BASE="${BASE:-main}"                             # last-resort floor only
```

Then confirm HEAD is ahead of that base before doing anything. Compare
against the REMOTE ref, never the local branch: in a cloud/runner clone
the campaign commits directly on the checked-out base branch, so the
local `$BASE` ref IS HEAD and `"$BASE"..HEAD` is vacuously 0 — that
exact mistake silently discarded a run's real commits.

```
git fetch origin "$BASE" --quiet 2>/dev/null || true
git rev-list --count "origin/$BASE"..HEAD        # > 0 means there is work to ship
```

If the count is 0 (or `origin/$BASE` is missing), STOP: return
`pushed=false` with `skipped_reason="no commits ahead of base"`. Never
ship an empty branch.

If there is no `origin` remote (a local-only run), return `pushed=false`
with `skipped_reason="no origin remote to push to"`.

## 1. Choose the branch and push

Pick the branch name: use the `mr_branch` input if non-empty, else derive
a stable one. An `mr_branch` that already exists on origin is accepted only
when it is the head of the pull request this run was launched on; any other
existing branch is refused by the gateway (this run did not create it), so
report that refusal rather than pick another name to get around it. The
derived name is `iterion/improve/<run-id-or-short-sha>`. It is never the
default branch and never in the engine's own namespaces (`iterion/state/*`,
`iterion/run-*`): the gateway refuses those, and so does the server when
the pull request is opened. Push the run's HEAD to it on origin:

```
BRANCH="${mr_branch:-iterion/improve/$(git rev-parse --short HEAD)}"
git push origin "HEAD:refs/heads/$BRANCH"
```

If the push is rejected (protected branch, a branch this run may not
push, no permission), return `pushed=false` with the precise
`skipped_reason` from the push error. Do not retry under another name or
another remote.

On success set `pushed=true`, `branch=$BRANCH`, `base=$BASE`.

## 2. Write the pull request

Title (`title`): a short semantic summary of the change (reuse the run's
commit subjects / scope notes), 256 bytes at most. Body (`body`): what
changed and why, then the run footer below — 60 KiB at most. The server
refuses a longer text rather than cutting it, and it neutralises GitLab
quick actions (`/approve`, `/merge`, …) at line starts in every body it
posts, so quote faithfully.

### The run footer — mandatory, and the last line of every body

Every body this skill writes — the pull request of this section, and the amend comment of §4 — ends with the run that produced it:

```
<the body's last line>

---
🤖 [iterion](https://iterion.cloud) · run [`<run id>`](<run url>)
```

The blank line before `---` is not decoration: a `---` directly under
text makes that text a heading (setext), so the body's last line would
be promoted to one on every pull request.

`<run url>` and `<run id>` are given to you in your prompt (the engine
resolves them; `<run url>` is this run's own page on the deployment that
executed it). The link is what a reviewer follows to see the steps, the
models and the cost behind the diff — the change's evidence, and the way
into the platform for a reader who meets it there for the first time.

Three rules, because a wrong link is worse than none:

- `<run url>` EMPTY — a deployment that publishes no public address (a
  local run), or one whose origin the engine refused — or a value still
  carrying an unsubstituted `{{` delimiter, which an engine predating the
  member leaves behind: write the id with no link,
  ``🤖 iterion · run `<run id>` ``. Never substitute a host.
- `<run id>` is CALLER-CHOSEN at launch and only screened for path
  traversal, so it may itself hold markdown. Use it as the label only when
  it is plain — letters, digits, `.`, `_`, `:`, `-` — and otherwise write
  `run [this run](<run url>)` with no id at all. An id pasted raw can close
  the label early and publish someone else's link under your signature.
  With no `<run url>` AND an id like that, still name the run: put the id
  in a code span with any backtick removed, where its brackets are inert.
- Amending an existing pull request instead of opening one → the comment
  carries THIS run's footer. A body that already lists earlier runs keeps
  them: append, never replace, so the request shows every run that shaped
  it.

## 3. The back-link is not yours

The source issue (`source_issue_ref`) is back-linked by the workflow once
the pull request exists: a forge issue of the same repository through the
server, a `native:<id>` board card by the board step. Post nothing
yourself.

## Honesty contract

Report exactly what happened: `pushed`, `branch`, `base`, `fresh_repo`,
`title`, `body`, and a precise `skipped_reason` whenever `pushed=false`.
Never claim a push that did not land, never invent a pull request URL —
you have none to report.

## 4. Amend an existing PR instead of opening a new one (`pr_url` is set)

When `pr_url` is non-empty, the run was launched ON that pull request and
checked out from its head branch — the alignment commits are already stacked
on top of it. Do NOT open a new pull request — land the commits IN that one;
the workflow posts your comment on it.

1. Determine the PR head branch by NAME — do NOT rely on being ON it, since
   `worktree: auto` checks out a DETACHED head. Priority: `source_branch`
   (engine-provided PR head) → `mr_branch` (override) → the current branch
   `br=$(git rev-parse --abbrev-ref HEAD)` **only when** `br` != `HEAD`. If
   none resolves, set `pushed=false`,
   `skipped_reason="amend: could not determine the PR head branch"`, stop.
2. Push the run's HEAD onto that branch with plain git — a fast-forward,
   **never force-push**: `git push origin HEAD:<branch>`. Pushing by branch
   name works whether or not HEAD is on the branch. On this lane the server
   grants the run that pull request's head (`pr_head`), so the gateway
   accepts this push to the PR head branch and refuses a push to any other
   existing branch. The alignment commits now appear in the PR.
3. Write the comment into `body` (no `title` is needed): which docs were
   aligned to this change (concise), plus a "Remaining drift" line when
   `drift_remaining` is non-empty, then the run footer.
4. Set `pushed=true`, `branch=<branch>`.

If the push is rejected (someone pushed to the PR branch meanwhile), do NOT
force — set `pushed=false`, `skipped_reason="amend: push rejected (branch
advanced); re-run"`, and stop. The `pr_url` and the un-pushed local commits
are preserved for the retry.
