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
     token-bureau needs it. `release.yml` keeps its workflow-level
     `id-token: write` (`release.yml:14`): cosign keyless signing uses it in
     `build-binaries` (`release.yml:137-149`).
   - Every workflow runs on the job's `GITHUB_TOKEN`, scoped by its
     `permissions:`. `release.yml` and `desktop-release.yml` upload their
     assets with it, under `contents: write`.
   - Release and version commits are created through the GitHub API, with
     the GraphQL mutation `createCommitOnBranch`, so GitHub signs them.
     Its `expectedHeadOid` is a compare-and-swap on the branch: the commit
     lands only on the head it was built from. The mutation updates a branch
     only; the tag `vX.Y.Z` is a second API call. release-it computes the
     version and writes the files; the API commit carries them. The
     brew-tap commit is written the same way, on its branch.
   - Downstream workflows are chained with `workflow_dispatch`: a push by
     `GITHUB_TOKEN` starts no `push` run, a dispatch does.
     `version.yml` dispatches `release.yml`, `release-images.yml` and
     `image.yml` at the tag's ref, and `docs.yml`, `image.yml` and
     `trivy.yml` on `main`, as the release commit's push does today,
     under `actions: write`. `release.yml`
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
    move to the job token loses none of them;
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
