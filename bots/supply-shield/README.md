# supply-shield (Shieldy) — global supply-chain malware shield

A PR / push-driven, **diff-scoped** malware gate for dependency changes.
Where `sec-audit-deps` (Depsy) runs a full-tree weekly audit emitting
only to the board, Shieldy inspects **only the dependency versions a
change adds or upgrades**, reuses a **shared cache** so a version is
analysed once, and **reports back onto the PR** (merge request on
GitLab) through the iterion server — the run holds no forge token. The CVE-focused sibling is `supply-shield-cve` (Code Red).

## What it does

1. **Diff-scopes** the run — diffs the changed lockfiles between
   `base..head` and inspects only the newly added/upgraded packages
   (`scope_mode=full` for a whole-tree pass).
2. **Analyses for malware** — js-x-ray AST analysis for npm (the
   @nodesecure analyzer no-package-malware relied on), install-hook +
   SHA-512 checksum-integrity, locale/homoglyph anomalies, osv/trivy CVE
   baseline, and an LLM **deep-read** of install scripts / entry points
   when heuristics are inconclusive.
3. **Anti-façade gate** — `coverage_gate` hard-fails when the scanner
   floor did not run, so a missing analyzer never reads as "0 malware".
4. **Shared store** — every `(ecosystem, name, version, checksum)` verdict
   (`kind: malware`) is cached and reused across runs / PRs / repos.
5. **Reports back** — one review on the PR (a summary + inline comments
   on HIGH packages) published by the server's run grant (GitHub /
   GitLab / Forgejo), plus board cards labelled `source:supply-shield`.
   The SARIF is written to the run's scratch, not uploaded.

## Run

```bash
# Diff-scope a PR working tree against main:
devbox run -- iterion run bots/supply-shield/main.bot \
  --var workspace_dir=$(pwd) --var base_ref=origin/main

# Whole-tree audit:
devbox run -- iterion run bots/supply-shield/main.bot \
  --var workspace_dir=$(pwd) --var scope_mode=full

# On-demand from the board / chat:  /shield <scope notes>
```

## Sandbox image

Names the stock class `image: sec`, which the binary resolves to
`ghcr.io/iterion-cloud/iterion-sandbox-sec` at its own release tag (`:edge`
for a dev build) — the image ships the scanner toolchain (js-x-ray +
osv-scanner + trivy + npm/pip/go SCA). On a bare host the scanners are
absent → `coverage_gate` fails the run rather than reporting a 0-finding
façade. A locally built image (from
[`sandbox/sec/Dockerfile`](../../sandbox/sec/Dockerfile)) is
`docker tag`ged to that reference. A stock class is the deployment's own
image, so the sandbox image policy (`ITERION_SANDBOX_IMAGE_ALLOW`,
[docs/sandbox.md](../../docs/sandbox.md)) admits it in cloud without a
digest. The image pin is
the only sandbox setting the bot carries (ADR-082): isolation, the
claude CLI and host-state mounts are platform defaults. No forge token
enters the sandbox.

## Shared cache

By default the cache lives under `${PROJECT_SCRATCH_DIR}` (sandbox-safe,
per-run). For true cross-run / cross-repo dedup point it at the host-wide
store:

```bash
--var cache_path=$HOME/.iterion/security-cache/packages.jsonl
```

(requires `host_state: auto` + a writable mount, or an unsandboxed run).
See [`skills/package-cache.md`](skills/package-cache.md).

## Forge reporting

`forge_report` is a deterministic tool node. On a pull-request launch
(`pr_url` set — a `/shield` command on a PR, or a launch naming one) the
server mints the run a publish grant, and the node posts ONE review —
the summary table + inline comments on the lockfile lines of HIGH
packages — through `POST /api/v1/forge/publish-review` with the grant's
bearer (`X-Iterion-Run`). The run holds no forge token
(`manifest.yaml` `forge:` declares no token scope, push `none`, no
secret: publish-review is served to every pull-request grant, and a
`pull_requests` scope would only mint the pull-request thread read and
reply this bot never calls). With no PR or no grant it posts nothing and says why
(`mode=local-only`; the report stays at `report_path`); a refused publish
is `mode=publish-failed`. It never fails the run.

Two gestures of the token era have no run-grant capability and are gone:
the sticky comment edited in place (each run posts a new review; the
`<!-- supply-shield -->` marker still names the body) and the SARIF
code-scanning upload (the SARIF stays at `sarif_path`, and the output's
`sarif_reason` says so). Details in
[`skills/forge-report.md`](skills/forge-report.md).

## Triggers

V1 ships the on-demand `/shield` command (scope `any` → runs on a PR or a
branch) + board launch. Automatic PR-open/synchronize and push-to-main
triggers (via the inbound-webhook / trigger spine) are a planned
follow-on.

## Skills

`supply-shield` (playbook), `diff-scope`, `js-xray`, `forge-report`,
`malware-signals`, `package-cache`, `lang-js` / `lang-py` / `lang-go` /
`lang-generic`, `iterion-board`. The `lang-*` / `malware-signals` /
`package-cache` skills are shared with `sec-audit-deps`; iterion has no
skill-sharing primitive yet, so they are duplicated per bundle (keep them
in sync when you touch one).
