# The release line — hotfixes while main is held for a major

Once the first breaking change (a `!` commit such as `feat!:`) lands on `main`,
the [major hold](../../merge-policy.md#the-major-hold) refuses every patch and
minor cut from `main` until an operator dispatches the exact `N+1.0.0`. Fixes
that cannot wait for the major ship from a **`release/vN` maintenance line**
instead (#3551). The line is dormant until an operator creates it: no
`release/*` branch exists, and nothing changes `main`'s releases.

## What the workflows do with a line

- **`version.yml` is ref-aware.** Its dispatch takes a `ref` input — `main` by
  default, or a `release/vN` (`N` a positive number of at most four digits, no
  leading zero) `main` lists as a line (§ below). [`scripts/ci/release-line-ref.sh`](../../../scripts/ci/release-line-ref.sh)
  validates it from `main`'s tree before any git command reads it, and
  refuses anything else (a feature branch, a tag, `refs/heads/…`, a second
  line). The workflow itself is dispatched from `main` (`--ref main`); the
  input picks the line. The automatic release (after a green heavy run)
  releases `main` only, whatever the input says. `scripts/ci/releaseflow`
  (built from `main`'s tree) plans the cut on the line's tip — its last
  release, its own history — and derives `chore: release vN.x.y`; CI signs it
  onto the line with its tag
  ([how a release is written](../../merge-policy.md#how-a-release-is-written)).
  A line release dispatches the tag's workflows only, unless a workflow's
  push filter starts on a `release/*` branch.
- **The guards are `main`'s.** Every trusted job of `version.yml` checks out
  `main` and runs `main`'s copies of the major hold and the latest predicate
  over the line's facts. The tag
  workflows that read the predicate again — `release.yml`'s release edit and
  `_build-image.yml`'s `:latest` — check out `main` for it, so a line's own
  edit to either script judges nothing, and a predicate fix on `main` reaches
  every line's next tag. Those two workflow files themselves run from the
  tag's tree: only the `release/*` ruleset below keeps a line from editing
  the call.
- **The line never cuts a major.**
  [`scripts/ci/release-major-hold.sh`](../../../scripts/ci/release-major-hold.sh)
  on `release/vN` releases `patch`, `minor`, a blank input (the recommended
  bump) or an explicit `N.x.y` above the line's last release, and refuses
  `major`, any other major's version, a version at or below the last
  release, a prerelease or a number past eight digits (its tag, or the next
  bump of it, would be a last release no later run can judge), a line whose
  commits recommend a major (a breaking commit on the line), a line whose
  last tag is not a `vN.x.y`, and an automatic run. On `main` the same
  hold refuses an older major's version (`7.44.1` once `v8.0.0` is out) and
  names the line that ships it, once `main` lists it (`0.x` has none): release-it tags any valid version it is handed, and a
  stray `v7` tag on `main` becomes the base of every later bump there.
- **A maintenance release is not the latest.**
  [`scripts/ci/release-line-latest.sh`](../../../scripts/ci/release-line-latest.sh)
  answers one question for three readers: is this version below a stable tag
  (a higher major, or a higher minor or patch of its own major), or a
  prerelease? Then `releaseflow` creates and edits the GitHub release with
  `make_latest: false`, the softprops edits of `release.yml` and
  `desktop-release.yml` say `make_latest: false` too (neither generates notes:
  the body is the committed CHANGELOG section, `version.yml`'s), and
  `_build-image.yml` publishes the images without moving `:latest`. Before the major exists, a line release is the
  newest release and is the latest as usual.
- **Renovate** reads `main` only until the line exists: its config is added
  when the line is created (below), because declaring a line pattern switches
  Renovate to multi-base mode on `main` too.
- **The tap never walks back.** `brew-update.yml` taps the newest tag at or
  above the formula's, so a `v7` hotfix after `v8.0.0` leaves the tap on `v8`.

## Creating the line — an operator gesture, at hold time

First, once, the repository settings — **before** any `release/*` branch
exists, so no line is ever open to direct pushes: a `release/*` ruleset
mirroring `main`'s (pull request, required checks, no force push, no
deletion) plus **restrict creations**, so only an admin creates a line. The
release commit and its tag are pushed by the release app, or by the operator
([landing the cut](../../merge-policy.md#landing-the-cut)): the app bypasses the
line's ruleset, and the admin role must too, in `always` mode as on `main`
(ruleset 29796623 has it in `pull_request` mode). The release verifiers
(`scripts/ci/verify-release-cli.sh`, `verify-release-image.sh`) take a
line's tags only once their `release_lines` lists it: the pull request that
opens the line adds `release/vN` to both, and to the list
`internal/ciguard` expects them to ship (`releaseLinesShipped`), after the
ruleset exists (any writer can create a branch of that name before it). A line's tags verify
while its branch exists: retiring it by deleting the branch makes them
unverifiable, so freeze it instead while any of its releases runs.

Then, when the first breaking change lands, create the line from the **last
`main` commit before it** — every non-breaking commit merged until then
belongs to the old major. The line's last tag must be that major's newest
release: a line cut from an older tag releases below it, and its releases are
then not the latest.

**Check the base is ADR-187-compatible before cutting the line.** The tag's
workflows run from the line's tree, by dispatch: a base older than the move to
the job token carries a `release.yml` with no `workflow_dispatch` trigger, or
one still calling token-bureau, and its release would be tagged with nothing
to publish it. The base must carry `scripts/ci/releaseflow` and the
`release.yml` whose `ref` job guards every publication — any `main` commit
after the ADR-187 release-flow change. Check it before the push below:

```bash
# FIRST_BANG = the sha of the first breaking commit on main
git show "${FIRST_BANG}^:.github/workflows/release.yml" | grep -q '^  workflow_dispatch:' &&
  ! git grep -q 'uses: SocialGouv/token-bureau@' "${FIRST_BANG}^" -- .github/workflows/release.yml .github/workflows/release-images.yml .github/workflows/image.yml &&
  echo compatible
```

`version.yml` refuses the same thing on every line release, before anything
is written: its publish step checks the line's tree with `main`'s helper.
The line's release commit is also derived by `main`'s floors aligner and
corpus reader, over `main`'s syntax-floor registry: a line that lacks one
of `main`'s pins (a floor added on `main` after the line was cut), or whose
corpus golden is in an older format, is refused before any write, the
error naming the backport (the pins under `pkg/bundle` and `pkg/parser`,
the golden format of `internal/corpusreading`). The line's
`scripts/changelog-writer.mjs` must carry `main`'s `HEADER` too: the
section is checked against `main`'s.
A base before the move needs the release workflows backported to the line, in
a reviewed pull request, before its first release. **Tags cut before the
move are never finished, replayed or published by the API flow**: it acts on
its own markers only (`refs/tags/releaseflow-pending|done-vX.Y.Z`), which no
old release has; `release.yml` publishes no tag without one, and an old
tag's own `release.yml` has no dispatch trigger.

```bash
git fetch origin main --tags
# FIRST_BANG = the sha of the first breaking commit on main
git push origin "${FIRST_BANG}^:refs/heads/release/v7"
```

Last, Renovate, in a pull request to `main`: declare the lines and keep them
to security fixes. With two `baseBranchPatterns`, Renovate runs in multi-base
mode — `main`'s update branches become `renovate/main-*` and its PR titles
end in ` (main)`. Add to `renovate.json`:

```json
"baseBranchPatterns": ["$default", "/^release\\/v[1-9][0-9]*$/"],
```

as the **last** package rule, so no later rule re-enables a dependency on the
line:

```json
{
  "description": "A release/vN maintenance line takes security fixes only: vulnerabilityAlerts (applied after every package rule) re-enables the one update that fixes a known vulnerability.",
  "matchBaseBranches": ["/^release\\/v[1-9][0-9]*$/"],
  "matchPackageNames": ["*"],
  "enabled": false
}
```

and `"enabled": true` in `vulnerabilityAlerts` — the alert rule forces that
object onto the update, and without the key it does not re-enable it. A
`matchBaseBranches` rule without `baseBranchPatterns` is a configuration
error, so the three land together. Record every gesture on #3551.

## Landing a hotfix — the double-landing rule

A fix that must ship before the major lands **twice**:

1. on `main`, as usual — `main` keeps every fix, and the next major ships it;
2. on `release/vN`, as a pull request targeting the line (a cherry-pick of the
   `main` commit, `fix:` subject, never a `!`), reviewed like any other.

Then release it:

```bash
gh workflow run version.yml --repo iterion-cloud/iterion --ref main \
  -f ref=release/v7 -f version=patch
```

A fix landed only on the line is lost at the next major; a fix landed only on
`main` waits for the major. The `ci:train` tool lands on `main` only — a line
pull request merges on its own checks.

## Retiring the line

The line lives as long as the old major is supported. Delete the branch (and
keep its tags) once no deployment runs vN; the ruleset stays for the next
line. `verify-tag` looks a tag up on the release lines that exist when it
runs, so a retired line's tags never publish again: re-run release.yml or
dispatch desktop-release.yml on them before deleting the branch.
