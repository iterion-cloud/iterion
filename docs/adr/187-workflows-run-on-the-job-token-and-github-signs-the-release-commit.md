# ADR-187 — Workflows run on the job's own token, GitHub signs the release commit, and main requires signed commits from publication

- **Status**: Accepted — the owner decided it on 2026-12-11; the implementation is pending: decision 1 while the repository is private, decision 2 at publication.
- **Date**: 2026-12-11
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

- **The dispatch list is computed, not listed.** `releaseflow` reads the
  release commit's own workflow definitions and dispatches each one its
  tag's push would start (at the tag) and each one its push onto the
  released branch would start, path filters applied to the committed diff
  (on the branch, with `source_sha` when the workflow declares it). For a
  release of `main` this is `release.yml`, `release-images.yml` and
  `image.yml` at the tag; `docs.yml` and `image.yml` on `main` with
  `source_sha`; and, without it (neither declares the input), 🧪 Tests on
  `main` when the release writes beyond the four paths `tests.yml` ignores
  and 🪟 `windows.yml` when it writes into its path filter (both on a
  `cmd/release-floors` realignment of `pkg/` pins) — a heavy run, as every
  dispatched Tests run is.
- **`trivy.yml` leaves the list.** Its image scan already follows
  `image.yml`'s completion through `workflow_run`, which a dispatched run
  fires too; a filesystem scan of a release commit, which changes no
  lockfile, adds nothing to the pull-request and weekly scans.
- **A dispatch on a branch builds the release commit or nothing.**
  `docs.yml` and `image.yml` take a `source_sha` input and fail when the
  branch moved past it: that later push starts its own runs.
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
  its only details or summary markup, at most 100000 UTF-16 units (GitHub
  refuses a Release body past 125000) — and derives the tree in a worktree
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
    bounds come from the publish job's own attempt: a later attempt of the
    run (a re-run, its prepare skipped or still queued) neither moves them
    nor strands the release. A re-run of a publish job that already
    uploaded its intent fails on the duplicate artifact name (409); the
    release stays pending and the next run's reconcile finishes it from the
    first attempt's intent.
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
  step; a hermetic build as that guarantee's test is a follow-up.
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
  and the docs build runs it. The release flow still refuses a section with a
  comment or a `<<<` line, the writer still writes them as text, and attrs
  stay off on every page. The `docs.yml` build job holds a read-only token;
  only its deploy job writes to Pages.
- **`docs.yml` and `source_sha`.** A dispatched docs build whose branch
  moved past the release commit fails rather than build the tip: that
  later push starts its own docs build, which contains the release.
- **Not verified live.** The Actions API calls `releaseflow` makes — a
  run, its jobs (`filter=all`), its artifacts by name and an artifact's zip
  (a redirect to blob storage) — and GitHub's answers about job windows
  against a commit's committer date (2 minutes of skew allowed) are
  exercised against a fake. So is `GET
  /orgs/{org}/packages/container/charts%2Fiterion` under the job token:
  the package must be linked to the repository (package settings →
  Manage Actions access) for `GITHUB_TOKEN` to read it, which is checked
  before the first release. So is the repository's artifact retention
  (`GET /repos/{owner}/{repo}/actions/permissions/artifact-and-log-retention`,
  at least the intent's 90 days), and whether a finished job's runtime
  token can still upload or delete artifacts of its run — the intent's
  lower bound assumes the prepare job's cannot once it completed.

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
