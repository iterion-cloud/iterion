# ADR-187 — Workflows run on the job's own token, GitHub signs the release commit, and main requires signed commits from publication

- **Status**: Accepted — the owner decided it on 2026-12-11; the implementation is pending: decision 1 while the repository is private, decision 2 at publication.
- **Date**: 2026-12-11
- **Amended by**: [ADR-197](197-main-is-one-signed-history-on-every-forge-and-ci-signs-its-releases-with-a-key-of-their-own.md) (2026-12-31) — GitHub signs the cut, and CI's own release key the commit and the tag that land
- **Deciders**: jo (the decision), Claude (the record)
- **Relates to**: [ADR-173](173-experimental-delivery-mode.md) (the delivery mode and main-watch, under the repository ruleset 18857412) · [ADR-181](181-exact-runs-are-born-behind-a-compiled-capability-and-the-v8-cut-is-the-drain.md) (the release guards over `release.yml` and `desktop-release.yml`) · [merge policy, releases](../merge-policy.md#releases-and-the-queue) · [the release line](../agents/workflow/release-line.md)

## Context

After a security incident, the repository moved to the GitHub organisation `iterion-cloud`, on the Free plan.
It is private until the security release, and public after it. Actions is
off.

**What the plan allows.** On a private repository, the Free plan refuses
rulesets and branch protection (the API answers 403). Environment secrets,
required reviewers and deployment branch restrictions exist on Free for
public repositories only
([deployments and environments](https://docs.github.com/en/actions/reference/workflows-and-actions/deployments-and-environments)).
While the repository is private:
- nothing can refuse an unsigned push to `main`;
- the repository ruleset 18857412 (`docs/merge-policy.md:967`) may have
  travelled with the transfer, but the API hides it (403), and its bypass
  list may still name the token-bureau App;
- any secret is readable by a workflow pushed on any branch by anyone with
  write access.

**token-bureau.** Five workflows obtain a GitHub App installation token from
`token-bureau`, an OIDC token-exchange service of the previous, compromised
organisation (`SocialGouv/token-bureau`, audience `socialgouv`):
- `version.yml:106-111` — release-it pushes the release commit and the tag
  `vX.Y.Z` (`.release-it.mjs:6-10`). The App token puts the push on the
  rulesets' bypass lists (`main`: `docs/merge-policy.md:806`; `release/*`:
  `docs/agents/workflow/release-line.md:66`), and its events start other
  workflows:
  - the tag push starts `release.yml`, `release-images.yml` and `image.yml`;
  - the push of `chore: release vX.Y.Z` to `main` starts `docs.yml` (its
    `push: main` paths include `CHANGELOG.md`), `image.yml` and `trivy.yml`
    (both `push: main`);
- `release.yml:167-172` and `desktop-release.yml:499-504` — only the asset
  upload. The stated reason is the `release: published` fan-out, and no
  workflow listens to `release`;
- `brew-update.yml:68-73` — the brew-tap pull request, which must run its
  checks on its own, and its auto-merge (`scripts/brew-tap-pr.sh:181-196`);
- `main-watch.yml:96-101` — the quarantine and revert pull requests.

The action is also baked into the ARC runner image
(`ci/arc-runner/baked-actions.txt:3`) and allowlisted by
`internal/ciguard/exact_release_source_test.go:120`.

**The theft.** On 2026-12-05, a workflow pushed on a branch read the
repository secrets, among them `RENOVATE_APP_PRIVATE_KEY` (the App key
`renovate.yml:66-70` mints from) and `UPDATER_ED25519_PRIVATE`.

**Unsigned commits reach `main`.** A squash merge is signed by GitHub. Three
producers write unsigned commits:
- release-it commits `chore: release vX.Y.Z` and tags it locally as
  `github-actions[bot]`, then pushes `--follow-tags --atomic`;
- the brew tap commits locally on `chore/brew-tap-<tag>`
  (`scripts/brew-tap-pr.sh:144-149`): the squash into `main` is signed, its
  head is not;
- the engine forces `commit.gpgsign=false` in the sandbox
  (`pkg/runtime/sandbox_mounts.go:232-239`), and its server-side merge
  pushes a merge or squash commit as `iterion-merge[bot]` straight to the
  target branch (`pkg/runview/merge_remote.go:235-258`).

**GitHub's rules that shape the decision.**
- Events caused by `GITHUB_TOKEN` create no new workflow run, with two
  exceptions
  ([triggering a workflow](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow)):
  - `workflow_dispatch` and `repository_dispatch` always create runs;
  - a `pull_request` opened, synchronized or reopened by `GITHUB_TOKEN`
    creates runs in an approval-required state, which a user with write
    access approves.
- `workflow_run` chains no more than three levels of workflows
  ([events that trigger workflows](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#workflow_run)).
- "Commits made using this mutation are automatically signed by GitHub if
  supported and will be marked as verified" (`createCommitOnBranch`,
  [GraphQL commits reference](https://docs.github.com/en/graphql/reference/commits)).
  A commit or tag with a cryptographically verifiable bot signature is
  marked verified, provided the request is authenticated as the App or bot
  and carries no custom author, committer or signature
  ([signature verification](https://docs.github.com/en/authentication/managing-commit-signature-verification/about-commit-signature-verification)).
- Under "Require signed commits", unsigned commits on a pull request's head
  can block a squash merge, even though GitHub signs the squash commit
  ([ruleset rules](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets)).

## Decision

1. **While the repository is private, no workflow holds an App token.**
   - No workflow calls token-bureau. The step, the baked action and the
     ciguard allowlist entry go, and so does `id-token: write` where only
     token-bureau needs it. `release.yml` keeps `id-token: write` on the
     two jobs whose cosign keyless signing needs it, `build-binaries` and
     `publish-chart` (job-level permissions; the workflow level grants
     nothing more than `contents: read`).
   - Every workflow runs on the job's `GITHUB_TOKEN`, scoped by its
     `permissions:`. `release.yml` and `desktop-release.yml` upload their
     assets with it, under `contents: write`.
   - Release and version commits are created through the GitHub API, with
     the GraphQL mutation `createCommitOnBranch`, so GitHub signs them.
     Its `expectedHeadOid` is a compare-and-swap on the branch: the commit
     lands only on the head it was built from. The mutation updates a branch
     only; the tag `vX.Y.Z` is a second API call. release-it proposes the
     version and writes the files; the API commit carries the files the
     release flow derives from them (amended below). The
     brew-tap commit is written the same way, on its branch.
   - Downstream workflows are chained with `workflow_dispatch`: a push by
     `GITHUB_TOKEN` starts no `push` run, a dispatch does.
     `version.yml` dispatches `release.yml`, `release-images.yml` and
     `image.yml` at the tag's ref, and `docs.yml` and `image.yml` on
     `main`, as the release commit's push does today, under
     `actions: write` (amended: `trivy.yml` is not dispatched, see the
     amendment below). `release.yml`
     gains a `workflow_dispatch` trigger (`release.yml:3-6` has only
     `push: tags`). `brew-update.yml` keeps its `workflow_run` on Release's
     completion.
   - No long-lived App private key is stored in GitHub: no repository,
     organisation or environment secret.
2. **At publication.**
   - A minimal GitHub App owned by `iterion-cloud` serves the flows that
     truly need an App token: bot pull requests whose checks must run on
     their own (the brew tap, main-watch). Its private key lives in an
     environment restricted to `main`, with deployment protection rules. Its
     permissions are the ones those flows use, nothing more.
   - A ruleset "Require signed commits" covers `main` and the release tags
     `v*`. A throwaway pull request carrying an unsigned head commit is
     tried first, for a squash merge and for an auto-merge, before the rule
     is enabled.
   - The repository ruleset 18857412 is read back once the API shows it,
     and its bypass list loses the token-bureau App.

Three facts are checked empirically when decision 1 is built:
- whether GitHub signs an annotated tag object created through the API:
  the tag rule of decision 2 depends on it;
- whether the chain Tests → `version.yml` (`workflow_run`) → `release.yml`
  (dispatch) → `brew-update.yml` (`workflow_run`) stays within the
  three-level `workflow_run` limit;
- whether a squash merge with an unsigned head commit is blocked, on the
  throwaway pull request above.

## Amendment — decision 1 as built (2026-12-11)

The release flow (`version.yml`, `release.yml`, `desktop-release.yml`) is
implemented by `scripts/ci/releaseflow`; brew-update and main-watch follow
in their own changes and keep token-bureau until then.

main-watch holds no App token: every trigger runs it with `-dry-run`, on
the job's `GITHUB_TOKEN` under read scopes, and the workflow stays
disabled. Its writes (reruns, tickets, comments, the quarantine and revert
pull requests) wait for decision 2's App. Its issues-only mode, which would
file tickets without pull requests, is a later change; today a dry run
writes nothing at all.

brew-update holds no App token either (2026-12-13), and opens no pull
request: under decision D1 the setting that lets GitHub Actions create and
approve pull requests stays off, so the consequence below takes another
shape. The job runs on its own token with `contents: write` and
`pull-requests: write` (to list the tap pull requests and close a superseded
one). `scripts/brew-tap-pr.sh` writes the tap commit on
`chore/brew-tap-<tag>` with `createCommitOnBranch` and leaves a compare link
titled `chore(brew): update tap to <tag>` in the run's summary; a maintainer
opens the pull request from it, and its checks run as for any maintainer's.
A later pass that commits to that open pull request is a `pull_request`
synchronized by `GITHUB_TOKEN`: its runs wait for a maintainer's approval,
as the rules above say. The job token never moves an existing ref — GitHub
may refuse to move a branch onto commits that change workflow files, a
permission it cannot hold — so a branch rebuilt from `main` is deleted with
`updateRefs` from the tip the run read, then created again at `main`'s
commit; a pull request opened on it in between stops the run rather than
being closed by the deletion. Only `chore/brew-tap-vX.Y.Z` is a tap
branch. A branch waiting for its pull request is tap work like an open
pull request: a run for an older tag stops behind it, and a run for a newer
tag deletes an older one. A run that wrote nothing while neither of `main`'s
tap files is at its tag fails, superseding nothing, and an asset that fails
to download fails the run before anything is written. A superseded pull
request is closed, then its branch deleted from the tip the run read, like
a waiting one: a push made to it since keeps the branch, and fails the run
once the other superseded work is gone. Each pass rebuilds the branch from `main` until the
pull request is open, since it rewrites the tap from every artefact the
release holds: the later of a tag's two passes carries the formula and the
cask. The last `uses:` of token-bureau goes with it, and so do its entry in
`ci/arc-runner/baked-actions.txt` and its `internal/ciguard` allowances.

- **The dispatch list is computed, not listed.** `releaseflow` reads the
  release commit's own workflow definitions and dispatches each one its
  tag's push would start (at the tag) and each one its push onto the
  released branch would start, path filters applied to the committed diff
  (on the branch, with the release commit as each input the workflow
  declares: `source_sha` or `release_sha`). For a release of `main` this
  is `release.yml`, `release-images.yml` and `image.yml` at the tag;
  `image.yml` on `main` with `source_sha` and `docs.yml` with
  `release_sha`; and, with no input, 🧪 Tests on `main` when the release
  writes beyond the four paths `tests.yml` ignores and 🪟 `windows.yml`
  when it writes into its path filter (both on a `cmd/release-floors`
  realignment of `pkg/` pins) — a heavy run, as every dispatched Tests run
  is.
- **`trivy.yml` leaves the list.** Its image scan already follows
  `image.yml`'s completion through `workflow_run`, which a dispatched run
  fires too; a filesystem scan of a release commit, which changes no
  lockfile, adds nothing to the pull-request and weekly scans.
- **A branch dispatch is a signal about the release commit, except the
  site's.** A merge can land between the release commit and its
  dispatches, and a dispatch runs the branch's tip.
  - `image.yml` (`source_sha`, the commit it builds, failing on another),
    🧪 Tests and `windows.yml` (no input: they test the release commit)
    are not dispatched once the branch moved past the release commit, with
    a notice: a run on another tip is not that signal. `image.yml`'s
    `:edge` comes from the next push to `main` (its push trigger has no
    path filter); the merge's own push tests the tip when its paths ask.
  - `docs.yml` (`release_sha`) builds the tip when the tip contains the
    release commit (GitHub's compare API answers `ahead`, with a notice),
    and fails otherwise: the site is the branch's latest state, and the
    merge's own push may start no docs run. It is dispatched however far
    the branch moved, with the inputs the tip's `docs.yml` declares (a
    dispatch runs the tip's definition); a tip whose `docs.yml` takes no
    dispatch gets a notice.
    A reconcile retry dispatches it once: a dispatched run of it on the
    branch, created after the release commit, whose head is the release
    commit or descends from it, and queued, in progress or concluded
    success, already holds the release — read on the first page of 100
    runs, newest first; when none there holds it, the flow dispatches (a
    duplicate docs build is harmless), and a run whose head cannot be
    fetched is passed over. A tip that does not contain the release commit
    is an error, which the next reconcile retries; once a force-push leaves
    the branch without the release commit at all, that reconcile finds no
    release on it and deletes the pending marker ("never landed"), and the
    tag and the Release stay. A tip whose `docs.yml` requires an input the
    release does not know gets a notice. No dispatched
    run can start `version.yml` again on a moved branch, since 🧪 Tests,
    whose completion does, is not dispatched there.
- **The version is release-it's, within bounds; the release commit is
  derived, never taken.** The job that runs release-it, its plugins, hooks
  and pnpm (`prepare`) is untrusted by design: it reads only, holds no
  token, reads nothing of the event but what the gate proved, and hands
  over the version release-it recommends, the one it wrote and the
  CHANGELOG.md it wrote. `scripts/ci/releaseflow` (main's tree, in the
  writing jobs) never recomputes the bump — a Go port of the preset's
  reading disagreed with release-it on 13 of 16 histories — and accepts
  the proposal only within bounds: the base's release is its
  `package.json` version, which a release tag the base carries must hold
  (a stray `v9.0.0` tag anywhere moves nothing; a retracted release is
  refused with its remedy); the proposal is its patch or minor successor,
  exactly the dispatch's input, or a major only when the input is exactly
  N+1.0.0 and main's major hold releases it; main's hold judges
  release-it's recommendation. It takes from the handover the new
  section's text alone — refused unless the file is byte for byte what
  `@release-it/conventional-changelog` writes over the base with main's
  `HEADER` (`writeChangelog`, JavaScript's `trim` included), and unless
  the section is within bounds: one release heading, no control character
  but newline and tab, the bare `<details><summary>why</summary>` fold as
  its only details or summary markup; its size is no bound (see the
  Release body below) — and derives the tree in a worktree
  of the base: the version in `package.json` (that value, no other byte)
  and `Chart.yaml`, the section, main's floors aligner, main's corpus
  re-pin. No deletion, no other path, no mode but 100644. A release line
  is derived by main's aligner over main's registry: a line missing one of
  main's pins, or whose corpus golden is in an older format, is refused
  before any write, naming the backport.
- **Markers the flow writes, the run's intent, and the derivation check.**
  Before the commit the flow creates `refs/tags/releaseflow-pending-vX.Y.Z`
  on the base; once the tag, the Release and every dispatch are written, it
  creates `refs/tags/releaseflow-done-vX.Y.Z` on the release's tag object
  and deletes the pending marker (flat names: no ref can stand in their way
  as a directory). A marker only says a release finished; it proves
  nothing.
  - **The intent.** Before it writes anything, the publish job records
    what it decided — run, event, input, branch, base, version, release-it's
    recommendation, the derived change's sha256 — as the run's
    `release-intent` artifact (actions/upload-artifact; 90 days), and the
    publish step refuses to write unless the run carries exactly that one
    intent. Another token cannot add an artifact to a run that is not its
    own; one the run's untrusted prepare job could add is created before
    the publish job started, and refused: an intent must be created
    strictly after the publish job started and after the run's prepare job
    completed (no clock skew on that bound; the skew is kept only against
    the commit's date), and no later than the publish job completed. The
    bounds come from the attempt that recorded the intent: among the
    publish jobs of every attempt running when the release was written,
    the one whose window holds the intent's creation, and the prepare job
    of that same attempt. A later attempt never moves them.
  - **A re-run keeps or loses the intent by its kind.**
    - "Re-run failed jobs" (or one job) keeps the run's artifacts. A
      publish that failed after its release commit re-decides over the
      carried-over gate, finds the branch moved past its base, and ends
      green with a notice before any upload; the next run's reconcile
      finishes the release from the first attempt's intent. A publish
      that failed before its commit uploads its intent again and fails on
      the duplicate artifact name (409, the upload action's refusal);
      nothing is pending past that run's own marker, which the next
      reconcile deletes, and the next run releases.
    - "Re-run all jobs" deletes the run's earlier artifacts
      (actions/upload-artifact#585). **Never re-run all jobs of a
      `version.yml` run that wrote a release commit**: its intent is gone,
      and every later run's reconcile refuses the pending release ("run N
      carries no release-intent artifact"), naming the recovery by how far
      the release got:
      - no tag `vX.Y.Z` yet: delete the pending marker
        (`refs/tags/releaseflow-pending-vX.Y.Z`), revert the release
        commit on its branch, then release the version again by a dispatch
        naming it;
      - tagged, the run shows the loss — a publish job running when the
        commit was written concluded failure, or a key `main` lists signed the
        commit since, which takes the intent (ADR-197), and a later attempt
        followed (a publish job that skipped green or still runs records no
        intent by design) — and the commit is byte for byte the fresh derivation
        of a version that run could cut (the base release's patch or minor;
        its major only for a dispatch main's hold releases), in the shape a
        release writes (`releaseShape`, as the run's own cut judged it):
        never revert
        (a reverted tagged release leaves a tag no release passes, and the
        next release is cut below it). Delete the pending marker only. The
        workflows that run `verify-tag` (`release.yml`,
        `desktop-release.yml`) refuse the unproven tag from now on. The
        refusal reads the Release:
        - none: create it not Latest, `releaseflow notes -version X.Y.Z
          -repo OWNER/NAME > notes.md` then `gh release create vX.Y.Z
          --title vX.Y.Z --latest=false --notes-file notes.md` (`notes`
          prints the body `publishRelease` writes, cut to its bound);
        - one with assets (uploaded while the intent existed): nothing;
        - one with no assets that main's predicate made Latest: `gh release
          edit v<previous> --latest`, since install.sh, the Windows one-liner
          and the desktop updater fetch Latest's binaries (on a release
          line the predicate keeps Latest where it is, and nothing is
          edited);
        and the dispatches the release owes but those of the `verify-tag`
        workflows, which the refusal lists (on a moved branch, only
        `docs.yml`'s). The next release cuts above it;
      - any other commit with no intent is not adopted: an operator
        inspects it and never publishes it. A check that could not run (a
        fetch, a read of the commit or its parent, the derivation) says so,
        and the next reconcile retries.
  - **What a re-run's job listing carries.** `releaseflow` lists a run's
    jobs with `filter=all` (one page of 100, or a refusal): every attempt's
    jobs, each with its `run_attempt`, where `filter=latest` (GitHub's
    default) returns the latest attempt's only. Re-running failed jobs, or
    one job, re-runs it and the jobs that need it; the others keep their
    outputs from the earlier attempt. In `version.yml`, a re-run of a
    failed `publish` re-runs `publish`, and `sign` after it (ADR-197), and
    `reconcile`, `gate` and `prepare` carry over. The flow reads the
    listing by window, never by order: the publish jobs running at the
    commit's date (2 minutes of skew), then the one whose window holds the
    intent's `created_at` — the same window listed under several attempts
    is one execution, judged on its lowest attempt, and two windows that
    both hold it are refused. The prepare job is read under that publish
    job's own `run_attempt`, exactly one, completed with success: a
    carried-over prepare listed under its earlier attempt only leaves the
    re-run's publish with none, and that publish writes nothing (the next
    run releases). A job the listing gives no `run_attempt` (it decodes as
    0) is refused.
  - Every `version.yml` run, before any guard can turn it away, finishes
    each pending release — on `main` or its major's `release/vN` line,
    wherever its commit landed. Any holder of a `contents: write` token can
    write a marker and a GitHub-signed bot commit, so a commit is adopted
    only when, besides its exact subject and trailers, its bot author,
    GitHub's signature and no pull request: the run its `Release-Run`
    trailer names is proven through the Actions API — main's `version.yml`
    on this repository, its `publish` job started, neither skipped nor
    cancelled, of positive length or still running, running when the
    commit was written — no other `chore: release` commit on `main` or any
    `release/vN` names that run; the run recorded exactly one intent, while
    that job ran and before the commit; the commit is that intent (base,
    version, branch, the run's own event, the change's digest equal to a
    fresh derivation, which the commit's change equals byte for byte, mode
    100644); and the version is admissible for the recorded event and input
    — an automatic run releases a patch or minor and is held on a major, a
    dispatch exactly what its input asks. Whatever the API cannot prove is
    a refusal. A marker whose attempt landed nowhere is deleted; a ref that
    only looks like a marker is skipped with a notice; a marker it cannot
    finish is reported as an error and the others are still reconciled.
  - A done release is never touched again. **Retracting a release** is
    `releaseflow retract -version X.Y.Z` — the marker
    `refs/tags/releaseflow-retracted-vX.Y.Z` on the done marker's tag
    object — then deleting its GitHub Release and its `vX.Y.Z` tag. No run
    finishes, publishes or cuts that version again, the very tag object
    pushed back included.
  - `release.yml` and `desktop-release.yml` publish only a tag `vX.Y.Z`
    (no prerelease, no leading zero), this flow's annotated tag of the
    run's commit, never retracted, recorded by a pending marker on the
    commit's parent (read first: the done marker is written before the
    pending one goes) or a done marker equal to the tag object — and whose
    COMMIT passes the whole adoption above, with main's hold and header
    (a full clone: a shallow one is refused). Every publishing job of
    `release.yml` needs that job with no condition of its own;
    `desktop-release.yml`'s publish job adds only
    `startsWith(github.ref, 'refs/tags/v')`. A publication of a release
    whose intent artifact expired (90 days) is refused: re-running an old
    release's assets needs an operator.
  - `image.yml` and `release-images.yml` also build and push on any `v*`
    tag, with no `verify-tag` gate: a token holder who pushes a `v*` tag
    gets images tagged with it. This is a residual risk, stated rather
    than gated: under option A both run on the job token with
    `packages: write` only, and the images they push carry no release
    claim the binary workflows make; gating them with the `ref` job is a
    follow-up.
- **The trusted jobs are pinned, not allowlisted.** `version.yml` runs in
  four jobs: `reconcile` and `publish` (`contents` and `actions: write`)
  and `gate` (read-only: the heavy-run proof, the daily cap, the plan) run
  main's scripts and helper only; `prepare` runs release-it. The three
  trusted jobs, the workflow-level keys and the `ref` job of both release
  workflows are compared key for key to a canonical definition
  (`internal/ciguard/testdata/release_pins`): any `shell:`, `env`,
  `defaults:`, extra step or changed value is a change of the trust
  boundary, reviewed as one. No checkout persists a credential; no
  trusted job restores a Go build cache another workflow wrote.
- **Residual risk.** softprops (third-party JavaScript) still runs with
  `contents: write` in `release.yml`'s release job and `desktop-release.yml`'s
  publish job, with the token as its input. With it, that code can do
  anything `contents: write` allows on the repository while the job runs:
  replace or delete a Release's assets and rewrite its body (the API has no
  write-once asset), delete or move tags and branches — the `vX.Y.Z` tag
  and the flow's markers included — and create a marker and a
  GitHub-signed commit. What the release flow still guarantees: such a
  commit is never adopted, since its run proof names a `version.yml`
  publish job that ran when it was written and no other release commit,
  and its tree must be the derivation of a version within bounds; a moved
  or re-pushed tag publishes nothing, since `verify-tag` holds it to the
  recorded marker and the run's intent. What it does not: a deleted or
  rewritten asset is not restored, and a token holder who names a live or
  finished run in another release commit blocks that run's publication
  (refused, never published wrongly). Replacing softprops is a follow-up.
- **The prepare job's runtime token.** No repository token reaches
  `prepare`, but the runner hands every job an `ACTIONS_RUNTIME_TOKEN`
  for artifacts and the Actions cache. Third-party code there can write
  this run's artifacts (an intent it adds is refused: it predates the
  publish job) and the `gha` cache scope of the run's ref, which a later
  job restoring that cache would read: no trusted job of the release flow
  restores a cache (`cache: false`), and workflows that do read it on the
  same ref are the residual.
- **The commit parser's time.** `conventional-commits-parser` before 7.1.4
  read issue references with a pattern (`getReferencePartsRegex`) whose lazy
  prefix made a long unbroken word cubic and a long header line quadratic:
  a 3200-character word took 13 to 19 s, one of about 12000 several
  minutes, in both the recommendation and the changelog of the prepare
  job, whose timeout then blocked every release while the commit was in
  range. No option bounds it before the parser: the plugin's `parserOpts`
  replace the issue prefixes, not that prefix, and its
  `gitRawCommitsOpts.format` is git's pretty format, which bounds no word.
  7.1.4 made the pattern sticky, so a line is read once; package.json's
  `pnpm.overrides` hold the parser at `^7.1.5`, and
  `TestALongWordDoesNotStallTheRelease` runs a 90000-character word through
  the files step within its deadline.
- **What the bounds leave to release-it.** The prepare job is untrusted,
  and the version is its proposal: a compromised prepare job can hand over
  a patch or minor recommendation for a history that breaks, and the cut
  ships under the old major. The bounds hold it to a successor of the
  base's release — never a skipped number, never a major the hold has not
  released, never another section than the plugin's own over the base.
- **One writer of the Release's body,** `version.yml`: the section the
  release commit added to CHANGELOG.md. A replay of `release.yml` replaces
  no asset (`overwrite_files: false`) and pushes no chart already
  published (GitHub's packages API says so, never a registry error string).
- **Immutable releases stay off.** The Release is published by
  `version.yml` before `release.yml` and `desktop-release.yml` attach their
  assets; with GitHub's immutable releases enabled, a published Release
  takes no new asset and both uploads would fail. Creating it as a draft
  that the asset jobs publish would need one of two workflows to know it
  is the last to upload, which neither does. The organisation setting
  (Settings → Repository → Releases → immutable releases, at
  `iterion-cloud` and on the repository) is checked off before the first
  release; turning it on is a change of this flow.

- **The strict source guard is lexical.** `internal/ciguard`'s binary
  workflow guard and the release-metadata tripwire read text, never what
  runs, and are best-effort: the list of spellings they refuse, and of the
  ones they do not follow (`declare -x`, `set -a`, `eval`, `alias`,
  `xargs`, `find -exec`, `make`, BASH_ENV, LD_PRELOAD and PKG_CONFIG set
  where no env block shows them, Taskfile env and LDFLAGS, values built at
  run time), is in its header. The guarantee is the probe at each shipping
  step, and `TestHermeticBuildProbeRefusesEveryTagSpelling` is its test: a
  hermetic build hands the tag to `go build` through each of those
  spellings that can carry it, and the real probe refuses every binary,
  naming the tag. The probe reads the tags a binary records, not the code
  it holds: a build that compiles the exact code without the tag — an
  `-overlay` handed to `go build` through GOFLAGS by one of those
  spellings, or a source rewritten before the build — records no tag and
  passes it, and so does a binary whose recorded tags were edited.
- **The docs build reads the changelog.** CHANGELOG.md and the archived
  majors are commit text, and the VitePress pipeline — its markdown-it
  plugins, the Vue template compiler, Vite's asset transforms — reads
  directives, bindings and imports in any page it compiles. The changelog
  pages never enter it: `docs/changelog.md` and `docs/changelog/vN.md` are
  frontmatter-only stubs, `docs/.vitepress/changelog-inert.mjs` renders the
  sources (CHANGELOG.md, `docs/changelog/archive/vN.md`) with its own
  markdown-it — raw HTML and every plugin off, a fixed set of tags and
  attributes, https links only, images as their alt text, the writer's why
  fold as the one disclosure, links paired by nesting. The page data
  carries the result base64-encoded, an alphabet that spells no Vite or
  Rollup placeholder, and the theme mounts it with `v-html`, which Vue never
  compiles. The lean chunk a first visit hydrates with carries no body: the
  theme reads it from the server-rendered page. The local search index, a
  module of the bundle too, receives the top-level release headings only,
  in `[0-9A-Za-z.() -]`. A line opens
  at most eight containers, and a render whose closing nonce is missing
  fails the build rather than publish a truncated history. The VitePress
  markdown renderer refuses the changelog sources, which `vitepress dev`
  would otherwise compile. `docs/scripts/changelog-inert.build.test.mjs`
  holds the guarantee on a real `vitepress build` of a hostile changelog,
  and the docs build runs it. The release flow still refuses a section
  with an HTML comment, a `<<<` line, a C0 control character other than
  newline and tab or DEL, a second release heading (`# [`, `## [`, or one
  to three `#` before a version), and details or summary markup other than
  the why fold — case folded on ASCII only, as HTML folds a tag name and
  the writer's expressions match. The writer keeps commit text within
  those bounds: it
  escapes a comment opener (`&lt;!--`), a line-opening `<<<` (`&lt;<<`), a
  line-opening heading, blockquote, fence or container (a backslash), a
  `<details` or `<summary` prefix outside a code span (`&lt;`), `![` and
  `[[toc]]`, and turns a C0 or C1 control character other than
  newline and tab, DEL, U+2028, U+2029 and the bidirectional marks,
  embeddings, overrides and isolates into a space. It cuts a subject, a
  header and a note at 2000 characters, a scope at 100 and a why at 500,
  keeps at most 50 references per entry — none whose owner, repository
  and issue run past 40 characters — and 3 notes per commit, linking the
  rest, and cuts an unknown type's heading at 40. That is hygiene: a
  section has no size bound, since merged commits cannot be shortened.
  The GitHub Release body has a hard limit: the API refuses one past
  125000 characters, in a unit GitHub does not document. `releaseBody`
  bounds it in UTF-8 bytes, at least as many as UTF-16 units or code
  points: the section whole within 100000 bytes, and otherwise its longest
  prefix of whole entries within them — every why fold closed, no group
  heading left without its entries; the bare release heading when the
  heading line alone is past the bound — then a line pointing to the raw
  CHANGELOG.md at the tag, which keeps the whole section (the raw file,
  since CHANGELOG.md is past the size GitHub renders, and the docs site
  is not deployed while the repository is private). The docs site renders
  the section whole. The API commit carries CHANGELOG.md whole; its
  mutation's size limit is measured only up to 2.1 MB of JSON.
  `TestTheWriterOutputAlwaysPassesTheSectionBounds` holds it on
  2000 seeded hostile commits through the real parser and writer. Attrs
  stay off on every page. The section bounds stop there: a code span, an
  HTML-block opener, a list-nested fence, container or `<<<`, and an
  `<img` get no bound of their own — the inert renderer and GitHub's
  sanitiser keep them inert, and every new bound risks refusing a
  legitimate section, which blocks every release. The `docs.yml` build job
  holds a read-only token; only its deploy job writes to Pages.
- **`docs.yml` and `release_sha`.** The site is the branch's latest
  state. A dispatched docs build whose branch moved past the release
  commit builds the tip when the tip contains it, and fails (and alerts)
  when it does not; the release commit itself builds as before.
- **Not verified live.** The Actions API calls `releaseflow` makes — a
  run, its jobs (`filter=all`), its artifacts by name and an artifact's zip
  (a redirect to blob storage) — and GitHub's answers about job windows
  against a commit's committer date (2 minutes of skew allowed) are
  exercised against a fake, and so is the `run_attempt` under which a
  re-run lists a job it carried over, and the order of the workflow-runs
  listing that finds a `docs.yml` run on a moved branch: newest first,
  which GitHub does not document (a review observed it live on cli/cli
  and nodejs/node).
  So is `GET /orgs/{org}/packages/container/charts%2Fiterion` under the
  job token:
  the package must be linked to the repository (package settings →
  Manage Actions access) for `GITHUB_TOKEN` to read it, which is checked
  before the first release. So is the repository's artifact retention
  (`GET /repos/{owner}/{repo}/actions/permissions/artifact-and-log-retention`,
  at least the intent's 90 days), and whether a finished job's runtime
  token can still upload or delete artifacts of its run — the intent's
  lower bound assumes the prepare job's cannot once it completed. Two more
  premises rest on third-party reports only: that a run's attempts never
  overlap (GitHub offers no re-run while the run is in progress), which
  the window selection's disjointness rests on; and that "Re-run all
  jobs" deletes the run's earlier artifacts while "Re-run failed jobs"
  keeps them (actions/upload-artifact#585, GitHub community discussion
  #17854).

### Empirical checks (probes of 2026-12-11, under the owner's token; the refs were deleted)

1. `createCommitOnBranch` produced a commit GitHub marked verified (reason
   `valid`, committer GitHub).
2. A 1.6 MB file — the real CHANGELOG.md — passed in one mutation (2.1 MB of
   JSON). The mutation's size limit is not measured; CHANGELOG.md grows with
   every release.
3. A stale `expectedHeadOid` is refused ("Expected branch to point to …").
4. An annotated tag created through REST (`POST /git/tags` + `/git/refs`)
   was **unsigned** under a user token. GitHub signs a tag only for a request
   authenticated as a bot or an App, so the answer under `GITHUB_TOKEN` comes
   from the first release run, and decision 2's tag rule waits on it.
   `releaseflow` sends an explicit tagger and date (the daily cap reads the
   tag's date), which may itself decide that answer.

Still to observe at the first release under the job token:
- whether GitHub accepts the marker tags (`refs/tags/releaseflow-pending-vX.Y.Z`)
  through `POST /git/refs` and `DELETE /git/refs`;
- whether a commit `GITHUB_TOKEN` writes reports `wasSignedByGitHub` and
  `isValid`. If it does not, reconcile adopts no pending release (it stops
  the run and names the commit); a release finished in its own run does not
  depend on it, since it uses the commit the mutation returned;
- whether the tag is signed;
- the `workflow_run` chain Tests → Version → Release (dispatch) →
  brew-update.

## Amendment — the release app writes the release commit (2026-12-14)

At publication the repository ruleset 18857412 was disabled: it refused the
release commit (no bypass for the job token) and every merge (`revi/review`
is required and Revi posts no verdict). `main` was left with
`deletion` and `non_fast_forward` alone, so a red pull request could merge.
The owner decided on 2026-12-14 to restore the required checks, and to keep
the release automatic through a dedicated app. GitHub Actions cannot be a
bypass actor of a repository ruleset (the API answers 422), so the job
token cannot carry the release commit past them.

- **The app.** `iterion-cloud-release` (App ID 6208162), owned by
  `iterion-cloud` and installable on that account only, without a webhook.
  It is installed on `iterion-cloud/iterion` alone, with `contents: write`
  and the mandatory `metadata: read`, and nothing else. Its private key is
  a secret of the environment `release`. That environment admits `main`'s
  workflow runs alone (a custom branch rule, not "protected branches"), and
  admins cannot bypass it. This supersedes "no long-lived App private key is
  stored in GitHub" for this one key.
- **One step holds the token.**
  - `version.yml`'s `publish` job enters the environment and mints an
    installation token narrowed to this repository's contents
    (`create-github-app-token`, pinned by SHA). The action revokes the token
    when the job ends.
  - Only the write step receives it, as `RELEASE_COMMIT_TOKEN`.
    `releaseflow` writes the release commit with it (`createCommitOnBranch`)
    and nothing else. The markers, the tag, the Release and the dispatches
    stay on the job token.
- **The tag is never created with the app's token.** A tag pushed by an app
  starts the `push: tags` runs of `release.yml`, `release-images.yml` and
  `image.yml`, a second time after the dispatches.
- **The release commit starts no run.** Its body opens with a `[skip ci]`
  paragraph, and the trailers stay last. An app's push starts the `on: push`
  runs its paths match (`docs.yml`, `image.yml`, `trivy.yml`), where the
  job token's started none. With the paragraph, the release's only runs are
  still `version.yml`'s dispatches, unchanged.
- **Adoption goes by identity.** `findRelease`, read by reconcile and
  `verify-tag` too, adopts a release commit only when:
  - its author's noreply address, read raw (`%ae`, which no `.mailmap`
    rewrites), carries the account id: the app's
    (`368886220+iterion-cloud-release[bot]@…`), or the job token's for the
    releases written before it (`41898282+github-actions[bot]@…`);
  - GitHub signed it, and the single parent, the run, its intent and the
    derivation prove it is the release.

  A name alone is refused. `publish` checks the identity of the commit it
  has just written, before the tag: a release written under another one
  stops there, pending. The token is read once and leaves the environment,
  so no child process of `publish` inherits it.
- **The ruleset follows the first release through the app.** `main` regains:
  - `pull_request`, squash only;
  - `required_status_checks` on `test`, `vendor-check`, `golangci` and
    `brand`. `revi/review` stays out while Revi posts no verdict.

  The app is its bypass actor for the release commit. The admin role keeps
  a bypass in `pull_request` mode (owner, 2026-12-14): an admin still merges
  a pull request `--admin` — the parked-gate merge, the train's admin squash
  (`scripts/ci/train/land.go`) — but nothing pushes `main` directly. The
  four checks are pinned to GitHub Actions (integration 15368), so a status
  posted by hand through the statuses API does not count. The app's bypass
  itself is proven by the first release after the ruleset.

## Amendment — a release is proved on its recorded change, not re-derived (2026-12-16)

Decided by jo on 2026-12-16 (#4402), after v7.57.0 shipped no binary.

**What failed.** `verify-tag` (the `ref` job of `release.yml` and
`desktop-release.yml`) and `reconcile` adopted a release commit only when a
fresh derivation over its base had the intent's digest. Both run main's
helper as of their own run (`ref: main`), not the helper that cut the
release, and two things made that re-derivation diverge from the cut:
- the release commit itself. Once it lands on main, main's floor registry
  carries the numbers the cut wrote into its pins, and the aligner valued a
  pin from that registry: a pin the cut realigned from `next` read as
  released and dropped out of the derivation (v7.57.0, `bundle.TierSince`);
- any change on main since the cut to what derives a release: a floor pin
  added, renamed or removed, the aligner, the corpus reader, the changelog
  header. `desktop-release.yml` runs only on dispatch, a `release.yml`
  re-run re-runs `ref` against main's tip, and `reconcile` always runs on a
  later main.

**Decision.**
1. `verify-tag` and `reconcile` hold the release commit to its intent: its
   change over the base — each path modified in place, a regular
   non-executable file on both sides (held apart, since no digest covers a
   mode) — must have the digest the intent recorded, which the cut's own
   derivation computed. They no longer re-derive it. The intent's provenance
   (the run the `Release-Run` trailer names, its publish job, the window the
   intent was created in) is proven through the Actions API as before.
2. The derivation reads each floor pin's release from the base's source;
   the registry of the build that runs it only names the pins. That holds
   a release line's cut, which main's build derives over the line's base,
   and the recovery of a run that lost its intent, which still re-derives
   with main's build of its moment.
3. Admissibility is unchanged: main's hold and bounds judge the facts the
   intent recorded (event, input, the base's release, the recommendation).
4. The commit's change must have the shape a release writes, whatever the
   intent records (`releaseShape`): package.json's and the chart's version,
   and the engine floor of a shipped bot's or example's manifest whose
   parent floor is `next` — each byte for byte what the cut's writers
   produce over the parent for the version — a release literal a cut
   claims (`"next"` or the next minor above the release the parent's
   CHANGELOG.md carries below the version, not the
   version itself) at a position floorsalign rewrites (the value of a
   package-level const or var named `*Since`, or an int-keyed entry of its
   map), rewritten to the version with every other byte of its file the
   parent's, and the CHANGELOG and corpus golden, which are data nothing
   executes; any other path, or any other edit, is refused. And all of
   them: every pin and every shipped manifest a cut claims is realigned, as
   the cut realigns them at once — a release that leaves one behind ships a
   floor its own build refuses (#4402's sister PR). On main's tree, every
   package-level `*Since` value under pkg/ (outside testdata/ and vendor/,
   which floorsalign and the shape both skip) holding a release literal is
   a registry pin, and every pin is named `*Since` (two tests). A release
   line is derived over main's registry, so a `*Since` pin the line alone
   carries is claimed by the shape and not realigned by the cut; the cut
   judges its own derivation by the shape (in decide, which the intent step
   and publish both run) before recording its intent or writing anything,
   so such a cut — like any cut the shape would refuse — is refused there,
   never cut, tagged, its Release published, then refused at verify-tag.
   The release a cut follows is the newest one the parent's CHANGELOG.md
   carries below the version, as floorsalign reads it. The shape runs neither the aligner,
   the corpus reader nor the changelog header; it shares the aligner's
   reading of the release a cut follows (a residual below). Decided by jo on 2026-12-16 after the review below.

**What it gives up, and why the shape is there.** The re-derivation was a
second, independent calculation of the commit's content. Without it, the
content rests on the intent artifact, and the intent's origin is proven by
time windows only: it must be created after the run's prepare job completed
and inside the publish job's window, but that prepare job, which runs
release-it and its dependencies and is untrusted by design, holds an
artifact token of the same run. Whether that token stays usable once its
job ended is a platform property this record does not rely on: if it does,
a planted intent plus a commit by another writer on main or a release line
— which the rulesets keep to the release app — would publish any in-place
change the intent named (a rewritten `release.yml`, proven in the
fixture). The shape keeps that to data and version numbers: what such a
release builds is the parent's code with the floors a cut would realign
set to the version. A wrong CHANGELOG text or a re-pinned corpus golden still
passes it, and the re-derivation no longer catches a cut whose own code was
wrong.

**What stays exposed.** The recovery of a run that lost its intent ("Re-run
all jobs") re-derives with main's helper of its moment. A floor pin added
or renamed on main since the cut makes that re-derivation fail: every later
reconcile reports that the check could not run, and retries. A pin the cut
realigned, removed since, or a changed aligner, corpus reader or changelog
header, makes it differ:
reconcile reports the honest commit as one its run could not have written
("never publishes it"). Either way the release falls to an operator reading
the run's logs; run the recovery before main moves. The recovery holds
its commit to the shape as well, as the run's cut held its derivation in
decide: a derivation by main's helper of the moment that the shape refuses
(a release line's `*Since` pin main's registry lacks, left at `next`) is a
release its own build refuses, and reconcile reports it as one its run
could not have written, never as one to publish by hand. The shape, on every
path, recomputes bytes with main's writers of the moment (`setPackageVersion`,
`setChartVersion`, `bundle.PatchManifest`) and judges with its readers
(`bundle.NewestChangelogReleaseBelow`, `bundle.NextMinor`,
`bundle.DecodeManifest`, `bundle.ParseEngineConstraint`): a change on main
to the bytes one renders, or to what one accepts, refuses the releases
written before it. The CHANGELOG.md a release carries is data the shape
does not hold, yet the next cut reads from it the release it follows, and
so which pins it may claim: a planted release's forged heading could let
the next release realign a pin to its version early (pin values only, as
floorsalign would read the same file).

**What a later main keeps reading.** A tag's `ref` job runs main's helper
with the command line frozen in that tag
and environment (`GH_TOKEN`, `REF`; `TestTheRefJobsCommandLineIsAContract`);
an intent is read from its 90-day artifact in the format it was written
(`TestTheIntentIsAPersistedFormat`); a release commit and its tag carry the
Release-Flow line of their day, and every line the flow ever wrote stays
read (`flowTrailers`, `TestAnOlderFlowTrailerIsStillThisFlows`: read as
foreign, a pending release's marker would be deleted as an attempt that
never landed); and the names a release already written carries — its
subject, its Release-Base and Release-Run trailers, its author, the run's
workflow and job names, the intent's artifact, the markers' prefixes —
stay read (`TestARealReleaseIsStillReadAsOne`, over v7.57.1's commit and
tag). Changing any of them is a migration that keeps reading the
older form, never an edit of the golden.

## Options considered

- **An `iterion-cloud` App right away.** A drop-in replacement for the
  step. Its key would be a secret readable from any branch's workflow, the
  2026-12-05 vector: on Free, environments protect a secret on public
  repositories only. Rejected.
- **A self-hosted octo-sts.** It keeps the key out of GitHub, but it is a
  token-minting service to operate and audit, which is token-bureau's role.
  Rejected.
- **The Team plan.** It brings rulesets and protected environments to the
  private repository now. It costs money for a rule that becomes free at
  publication. Rejected.
- **Re-signing history.** It changes every SHA and breaks the tags,
  `sum.golang.org` and the incident's evidence, and a signature made today
  attests nothing about the past. Rejected: a signed audit tag on the
  audited commit is the alternative.

## Consequences

- No long-lived secret sits in GitHub until publication.
  `renovate.yml`, which mints its token from an App key, has none to run
  on in that window.
- The brew-tap pull request needs one human click: its `pull_request` runs,
  created by `GITHUB_TOKEN`, wait in the approval-required state until a
  user with write access approves them. main-watch's quarantine
  and revert pull requests are in the same position; the workflow is inert
  in this organisation anyway (`main-watch.yml:82` names the previous one).
- The release flow is reworked:
  - release-it's tag rollback on a rejected push (`version.yml:64-74`) and
    the `--follow-tags --atomic` invariant go. The API compare-and-swap
    covers the commit only; the tag is a second call, so a release commit
    without its tag is detected and repaired;
  - every run the release commit's push starts on `main` today
    (`docs.yml`, `image.yml`, `trivy.yml`) is dispatched instead, so the
    move to the job token loses none of them (amended: `trivy.yml` is
    not dispatched, and 🧪 Tests and `windows.yml` are when the release
    writes into their paths);
  - the ciguard release tests, `ci/arc-runner/baked-actions.txt`,
    [the merge policy](../merge-policy.md#releases-and-the-queue) and
    [the release line](../agents/workflow/release-line.md), which put the
    token-bureau App on the rulesets' bypass lists, change with it.
- The signed-commit rule holds only from publication. Until then the
  barrier is that only the owner pushes to `main`, and signs.
- Before the ruleset, the producers it would refuse or block change: the
  engine's server-side merge push and the engine's unsigned bot heads.
- The desktop updater's signing key (`UPDATER_ED25519_PRIVATE`,
  `desktop-release.yml:527`) signs artefacts, not git objects. Its rotation
  is not decided here.

## Amendment — the release app creates the release tag too (2026-12-17)

A signature of `release.yml` at `refs/tags/<tag>` proves the workflow as
committed at the tag, run on the tag's commit, and whoever creates a `v*` tag
chooses that commit; ruleset 29414691 restricted the update and the deletion
of `v*` tags, not their creation (#4427). The owner decided on 2026-12-17:

- The ruleset gains a `creation` rule whose only bypass is the release app
  (`iterion-cloud-release`, Integration 6208162), applied once the flow below
  is on `main`.
- `scripts/ci/releaseflow` creates the tag's ref with the app's token (the
  annotated tag object, which is no ref, stays on the job token).
- The `reconcile` job keeps no key: a pending release whose tag is missing
  (a publish job that stopped between its commit and its tag) is deferred,
  and `reconcile` names its tag on its `tags` output. A dedicated job,
  `reconcile-tag`, runs only then: it enters the environment `release`, mints
  the app's token as publish does, and runs the whole reconciliation with
  it, which finishes those releases. Two jobs now
  reach the key, publish and reconcile-tag; `gate` waits for both, a skipped
  reconcile-tag included. `internal/ciguard`'s release-app guard and the
  release pins hold the two jobs step for step.
- A `release/*` ruleset (creation restricted, pull request, no force push,
  no deletion, the app as bypass) is set beside it, so no writer can open a
  line the flow would release on.
- This supersedes the 2026-12-14 rule that the tag is never created with the
  app's token. A tag the app creates is a push by an app, which starts the
  `push: tags` runs of `release.yml`, `release-images.yml` and `image.yml`
  unless their head commit's message carries a skip instruction: the
  release commit's `[skip ci]` paragraph is what keeps those runs from
  starting a second time beside the dispatches. GitHub documents the skip for
  pushes, not for tags in particular, so the first release cut after this
  change is watched: each tag workflow must run exactly once, as the
  dispatch (`releaseflow`'s dispatch reader lists `workflow_dispatch` runs
  only, and would not see a duplicate).
- reconcile-tag runs the helper's `reconcile-tag` subcommand, which requires
  the app's token: an empty token fails the job rather than defer again and
  end green. The jobs after it carry a status function and require each job
  they need to have succeeded, since GitHub applies a skip to every job down
  the chain — a skipped reconcile-tag would otherwise skip prepare and
  publish in every run.
- Requiring an approval on `main` was considered and withdrawn: the owner is
  the only writer and authors every pull request, GitHub forbids approving
  one's own, and every merge would go through the admin bypass, which skips
  the required checks too. The release verifiers refuse instead a release
  commit that a merged pull request brought (#4452).
