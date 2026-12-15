# ADR-189 — Hosted runners are the CI, and the CI is the gate

- **Status**: Accepted — the owner decided it on 2026-12-15 (D1–D4 below, #4332 and #4333). It is implemented in slices: D1 and D2 under #4332, D3 under #4333.
- **Date**: 2026-12-15
- **Deciders**: jo (the decisions), Claude (the record)
- **Relates to**: [ADR-105](105-ci-build-cache-on-the-org-runners.md) (the build cache on the org's runners, which D3 retires) · [ADR-173](173-experimental-delivery-mode.md) (the delivery mode and its CI layers) · [ADR-187](187-workflows-run-on-the-job-token-and-github-signs-the-release-commit.md) (the job token) · [merge policy](../merge-policy.md) · [review and merge](../agents/workflow/review-and-merge.md) · #3738 (CI on demand) · #4238 (the move to hosted runners) · #4297 (closed: its premise is gone)

## Context

**The runners.** Since 2026-12-13 the CI has run on GitHub-hosted runners (#4238): `vars.CI_SELF_HOSTED` is `off`, and every `runs-on` falls back to `ubuntu-latest`. The repository is public, so hosted minutes cost nothing. The organisation's plan caps concurrency at 20 jobs. A light pull-request run takes 19 jobs; the queue measured at most 2 minutes (2026-12-14).

The self-hosted path is still wired:
- `CI_SELF_HOSTED` appears 45 times, the `arc-runners` routing 56 times, and `arc-canary` 35 times;
- `ci/arc-runner/` holds the runner image, and two workflows build runner images;
- about a dozen `internal/ciguard` tests guard the pools and the canary.

Every CI change pays for two routings, one of which does not run.

**The gate.** Today a session owes the full local gate before a merge (`task check` plus `task ci:golangci`). It takes 30 to 40 minutes under the machine's usual load, and it has been killed by earlyoom. No workflow runs `task check` itself (the `brand` job in `tests.yml` says so). CI runs most of its members in jobs of their own; the `go test`-shaped ones (`map:check`, `skills:check`, `dsl:check`, `test:goldens`) run inside `test-unit`'s shards. Several tasks of its closure never fail a required check (read on 2026-12-15 against `.github/ci-gate-map.yaml`):
- four run in no workflow: `deadcode` (#3555, whose CI step was still pending), `templates:dispatch-bots:check`, `pi-ext:check` and `brand:check`. `restapi:check`'s freshness test already ran inside `test-unit`'s shards (`pkg/server`'s `TestTheGeneratedRESTInventoryIsFresh`), but not the task itself;
- two run only in jobs main's ruleset did not require: `fmt:check` in `fmt-check` (staged) and `chart:check` in `helm-lint` (advisory).

So the local gate is not a pure duplicate of CI: it is the only place where a failure of those tasks stops a merge.

**The merge.** When `main` moves between a green gate and the merge, a session rebases and re-gates. `main` takes about 20 commits a day (2026-12-12…14), so this cost comes up for a large share of pull requests. The repository ruleset does not require an up-to-date branch (`strict: false`). After a squash merge, the push run of `tests.yml` on `main` tests the merged tree.

## Decision

**D1 — The CI is the gate.** The gate is the required checks of a pull request's head, on `main`'s ruleset 29414654: `test` (which aggregates its legs), `vendor-check`, `golangci`, `brand`, and, since this decision, `fmt-check` and `helm-lint`. Every task of `task check` that runs a command of its own runs in a step of a required job — or of a leg `test` reads — or is named in a guarded exemption with its reason:
- `deadcode` joins `golangci`;
- `restapi:check` and `templates:dispatch-bots:check` join `test-unit`'s last shard;
- `pi-ext:check` joins `studio`, through `scripts/ci/pi-ext-check.sh`, which the task and the step both run;
- `fmt-check` (`fmt:check`) and `helm-lint` (`chart:check`, whose first step now reconciles the sub-chart archives as the task does) become required, in the required jobs' shape;
- `brand:check` needs the image tools devbox pins (magick, pngquant, oxipng), so its CI step comes in a second slice. Until then, a change to the brand assets, a generated copy or `devbox.lock` runs `task brand:check` before its push;
- `internal/ciguard`'s `TestEveryTaskCheckCommandRunsUnderARequiredCheck` reads `task check`'s closure from `Taskfile.yml`, the jobs a `ci:run` pull request runs from `tests.yml`, and the required rows of `.github/ci-gate-map.yaml`. Each task with a command of its own must be a required job's step byte for byte (the row's `inlined`) or be witnessed by a text a step of such a job runs, so deleting the step reddens it; the rest is named.

Advisory jobs (`govulncheck`, `nats-conformance`, the desktop vets, the docs jobs, the Windows lane) keep reporting and block nothing.

A session no longer owes the full local gate. Before a push it runs the tests of the packages it touched, and the member its change targets (`task studio:check` for the studio, say). The required checks then decide. `task check` stays the local command for a session that wants the whole picture before it pushes.

**D2 — A green gate survives a disjoint move of `main`.** At merge time, `main` may have moved past the pull request's base. The pull request still merges as it stands when both of these hold:
- `git merge-tree --write-tree <main> <head>` is clean;
- no path the pull request changes (base to head) also changed on `main` (base to `main`).

Otherwise the session rebases, pushes, and waits for CI again. The guarded merge command reads `main` when it runs, not when it was written, and carries the overlap check. It becomes one reviewed script in #4332's second slice; until then the session writes the checks into the command it hands the owner. The session that merged watches its squash commit's push run on `main` until it ends. A red run there is that session's to fix before anything else.

**D3 — Hosted runners are the CI's only runners.** The self-hosted scaffolding is removed:
- the `CI_SELF_HOSTED` switch;
- the `vars.CI_*_RUNNER` pools and the `arc-runners` routing;
- `arc-canary.yml`;
- `ci/arc-runner/` and the runner-image workflows;
- the `internal/ciguard` pool and canary guards.

ADR-105's decisions about the scale set lapse with it. Bringing self-hosted runners back would be a new decision, under a new ADR, re-wired from git history.

**D4 — The merge itself does not change.** Each pull request merges on the owner's direct go, through the guarded command: the head pinned by sha, the required check-runs of GitHub Actions (integration 15368) read back, no Release or Desktop Release run in progress, and `--match-head-commit`. D2's overlap check joins those conditions. The session names any red advisory check when it asks for the go.

## Consequences

- A pull request no longer pays for 30 to 40 minutes of local gate and its machine load. CI pays for the moved tasks instead, without a new job. Measured on the first slice's run (49516648186): `golangci` took about 7 of its 30 minutes (the lint 5 m 49 s, `deadcode` 58 s), the `pi-ext:check` step 2 s in `studio`, and the two `test-unit` steps seconds on its last shard. All of it stays under the longest `test-unit` shard.
- What the change gives up, and how each loss is covered:
  - The local gate ran members that CI did not. D1's wiring and its guard close that gap.
  - A semantic break between two disjoint pull requests now shows on `main`, in the push run, instead of before the merge. This is accepted. The merging session watches that run, and a red `main` is fixed first.
- Bringing back self-hosted runners stops being a one-variable switch.
- Documents that follow in the implementing changes:
  - `AGENTS.md` (the gate a session owes);
  - `docs/agents/workflow/review-and-merge.md` and `push-to-main.md`;
  - `docs/merge-policy.md`;
  - `docs/development.md`.
- The concurrency cap stays a watch item. `ci:run` keeps pull-request CI on demand (#3738). If the 20-job queue saturates in a measured way, the answer is a decision of its own, not a silent return to self-hosted runners.
