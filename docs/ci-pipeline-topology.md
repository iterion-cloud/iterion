# CI image pipeline — topology

The image workflows are split so that **each deployable artifact's workflow
completion is that artifact's "ready to redeploy" signal**, and nothing a
deploy doesn't need ever sits on that signal. A CD watcher (an agent today, a
CD workflow tomorrow) keys on the completion of the workflow that owns the
image it redeploys.

## What deploys from what

| Target | Image it tracks | Built by | Signal = completion of |
|---|---|---|---|
| server pods, **prod** | `iterion@sha256:…` — the digest of the signed `iterion:vX.Y.Z` | `image.yml` (tag → multi-arch + signed) | `image.yml` on the tag |
| runner pods, **prod** | `iterion-runner-devbox@sha256:…` — the digest of `:vX.Y.Z` | `release-images.yml` (tag → multi-arch + signed) | `release-images.yml` |
| LLM gateway pods, **prod** | `iterion-llm-gateway@sha256:…` — the digest of `:vX.Y.Z` | `release-images.yml` (tag → multi-arch + signed) | `release-images.yml` |
| server pods, a `:edge` dev install | `iterion:edge` (rolling main tag) | `image.yml` (main → amd64) | `image.yml` on main |
| runner pods, a `:edge` dev install | `iterion-runner-devbox:edge` (rolling main tag) | `runner-image.yml` (main → amd64) | `runner-image.yml` |
| LLM gateway pods, a `:edge` dev install | `iterion-llm-gateway:edge` (rolling main tag) | `llm-gateway-image.yml` (main, when its sources change → amd64) | `llm-gateway-image.yml` |

Prod pins every image by digest in its GitOps values (server, runner and the
`sandbox: auto` image alike), so a prod deploy is a digest bump committed
there, never a tag that moves under a running ReplicaSet — see
[pinning the image](cloud-deployment.md#pinning-the-image). The `:edge` rows
are what an install tracking main redeploys from.

Sandbox images (`iterion-sandbox-*`) are pulled at bot-run time, so no
rollout waits on them: a `:edge` install takes them from `sandbox-images.yml`,
while prod's `sandbox: auto` digest is bumped from `release-images.yml`
alongside the runner's.

> ⚠️ **Signal-contract change — a redeploy watcher must be reconfigured.**
> Before this split, `image.yml` built the server AND the runner, so its
> completion meant *both* were ready. Now `image.yml` completes when only the
> **server** is ready; the runner `:edge` is published ~2-3 min later by
> `runner-image.yml`. **A CD/agent that redeploys a `:edge` runner must key on
> `runner-image.yml` completion, not `image.yml`** — otherwise it redeploys a
> one-cycle-stale runner. Server redeploy keys on `image.yml` as before. A
> prod bump keys on the release tag's workflows instead (`image.yml` for the
> server digest, `release-images.yml` for the runner and sandbox digests).
>
> Minor knock-on: `trivy.yml` image-scan runs on `image.yml` completion and
> scans `iterion-sandbox-*:edge`, which the nightly refold republishes — so
> those sandbox scans see a binary up to a day old (non-blocking; the tool
> bases change only on `sandbox/**`, so the content is near-always identical).

## Workflows

```
image.yml            server `iterion`             push main (amd64 :edge) · tags (multi-arch :vX.Y.Z, signed) · PR · dispatch (a release: at its tag, and on main with source_sha)
   └─ completion = SERVER redeploy signal
        │ workflow_run (main, success)
        └─▶ runner-image.yml   runner `iterion-runner-devbox:edge`  (amd64)   └─ completion = RUNNER redeploy signal

llm-gateway-image.yml   `iterion-llm-gateway:edge`   push main touching its sources (amd64) · PR · dispatch   └─ completion = LLM GATEWAY redeploy signal

sandbox-images.yml   bases + finalizes            push sandbox/** (bases→finalize) · schedule 03:37 UTC (finalize: refold :edge with main's binary) · PR
release-images.yml   runner + sandbox + LLM gateway @ :vX.Y.Z   push tags v* · dispatch at the tag  (await image.yml's server, then multi-arch + signed)
```

A release's commit and tag are signed and pushed by `version.yml`'s `sign` job,
or by the operator ([landing the cut](merge-policy.md#landing-the-cut)); the
commit's `[skip ci]` keeps the push from starting a workflow, so the landing dispatches `release.yml`, `release-images.yml` and `image.yml`
at the tag; `image.yml` on `main` with the release commit as `source_sha`
and `docs.yml` with it as `release_sha`; and 🧪 Tests and `windows.yml` on
`main`, which take no input, when the release writes into their push filters;
the dispatches on `main` other than `docs.yml`'s only while `main` is still
at the release commit
([how a release is written](merge-policy.md#how-a-release-is-written)).
A dispatched `image.yml` completion fires `runner-image.yml` like a push one;
`trivy.yml` is not dispatched, its image scan follows `image.yml`.

### Why the splits

- **Server is amd64-only on main** (`:edge`): OVH prod is amd64 (12/12 nodes)
  and `:edge` is an ephemeral dev tag, so the main build is never gated by
  the slower arm64 leg. On a **tag** the server is multi-arch + signed
  in-line — arm64 IS the release artifact, releases are infrequent, and the
  release digest is what prod pins.
- **Runner has its own workflow** so the server signal never waits on it (it
  bakes the server binary via `COPY --from`, i.e. it can only run *after* the
  server image). It is `workflow_run`-triggered off `image.yml` on main.
- **The LLM gateway has its own image and workflow** (`Dockerfile.llm-gateway`,
  [ADR-196](adr/196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md)): it compiles its own
  binary, so it waits for no other image, and it is pinned by its own digest, so
  a release of iterion restarts it only when that digest is moved.
- **Sandbox finalizes** re-run nightly (main's `:edge` binary onto the
  unchanged tool bases) and on `sandbox/**` pushes (fresh tools). Never on
  the deploy path. An `:edge` sandbox can lag the `:edge` server by up to a
  day ([#3742](https://github.com/iterion-cloud/iterion/issues/3742)): only an
  `:edge` server pulls it — a released server pulls the `:vX.Y.Z` sandbox
  `release-images.yml` builds on its tag — and the server ↔ runner relay
  drops an envelope it does not know, so the lag delays a claw change in
  sandboxed `:edge` runs without breaking them.
- **release-images.yml** builds the `:vX.Y.Z` runner + sandbox tags that
  `image.yml` no longer builds on a tag. It runs on the tag — a tag push, or
  version.yml's dispatch at the tag — so `github.ref` is the tag → correct
  checkout + semver tag naming, and its
  `await-server` job polls until `image.yml` has published `iterion:vX.Y.Z`,
  verifies its signature under `_sign-image.yml`'s identity and hands the
  verified digest on, before the runner and the finalizes `COPY` the binary — so the two workflows never race to publish
  the server tag.

### Staging manifests belong to one workflow run

`_build-image.yml` stages each architecture under
`<source-sha>-<workflow-run-id>-<architecture>`. Both the single-architecture
publication and the multi-architecture merge consume that same run's tags.
Main and release workflows can build the same source SHA with different labels
and inputs: SHA-only staging allowed a release merge to select a main build's
manifest and sign the wrong composition (#3198, observed on v5.29.2).

The key deliberately excludes `run_attempt`. GitHub can retry only failed jobs;
a successful architecture from the preceding attempt must remain available to
the merge. Different workflow runs remain isolated, including manual dispatches
and workflows triggered by another workflow's completion. Reusable callers
must use each image name for only one build configuration within a run.

Workflow success is the build-completion signal, not a substitute for checking
the published image: release qualification verifies both architectures, source
revision, version labels and the keyless signature before accepting its digest.

### workflow_run notes

- `workflow_run` triggers use the workflow definition from the **default
  branch** and fire for every `image.yml` completion (main, tag, PR). The
  downstream `prep` job guards to `conclusion == success && event == 'push' &&
  head_branch == 'main'` so only a successful main build refreshes the runner
  `:edge`; tags go through `release-images.yml`, PRs publish nothing.
- No cycles: nothing re-triggers `image.yml`, so the `image.yml → runner`
  fan-out terminates.

### The docs site can freeze silently — check for a stuck `pages` run

`docs.yml` serialises on `concurrency: group: pages` with
`cancel-in-progress: false`, so one run that never starts blocks the group
forever: every later run waits behind it as `pending`, and each new push
collapses the previous pending one to `cancelled`. The run list then shows an
unbroken column of `cancelled` and **no failure anywhere** — nothing is red,
the site simply stops updating.

Measured 2026-08-30: a `docs` run queued since 2026-08-12 held the group for
18 days. Every docs change in between — including a dead link that fails the
build — never reached the site. Cancelling the zombie freed the queue
immediately and the next run deployed.

The list view hides it, because a run queued weeks ago is far down the page.
Ask the API for what is actually stuck, not what ran recently:

```sh
gh api "repos/iterion-cloud/iterion/actions/runs?status=queued&per_page=20" \
  --jq '.workflow_runs[] | "\(.id) \(.name) \(.created_at)"'
gh run cancel <id>   # its Pages deploy already happened; the leftover job is a zombie
```

A quicker tell, when you only want to know whether the site is current:
`gh api repos/iterion-cloud/iterion/deployments --jq '[.[]|select(.environment=="github-pages")][0].created_at'`
— if that date is not recent, the group is stuck.
