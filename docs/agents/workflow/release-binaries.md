# Release binaries — a CLI binary ships only once its rebuild equals it

How `release.yml` builds, compares, signs and attaches the six CLI binaries
([ADR-188](../../adr/188-a-release-binary-ships-only-once-a-rebuild-from-its-tag-equals-it.md)),
what each job may do, and which test pins what. The release flow around it
(version, tag, dispatch) is [release.md](release.md) and
[merge-policy](../../merge-policy.md#how-a-release-is-written).

## The jobs, in order

| Job | Does | May not |
|---|---|---|
| `ref` | Refuses every ref but a release tag the release flow recorded; outputs `version`. | — (pinned to desktop-release.yml's, `internal/ciguard/testdata/release_pins`) |
| `toolchain` | Resolves one Go: the newest patch of the tag's `go.mod` minor (`setup-go` with `check-latest`); outputs `go`. | Build anything. |
| `frontend` | Builds the studio once (`build-cli.sh frontend`), probes and uploads the tar; outputs its tree hash `tree`. | Differ from the rebuild's frontend: `reproduce` must hash its own build to the same `tree`. |
| `build-binaries` | Six legs, all on `ubuntu-latest`, darwin's included (`CGO_ENABLED=0`: the host does not enter the output). Each builds one binary through `build-cli.sh binary` with the frontend tar, probes, uploads it unsigned. | Hold `id-token`, sign, hash for the release, write an SBOM. |
| `reproduce` | Rebuilds all six and the frontend from a depth-1 clone of the tag through `reproduce-cli.sh`, which re-executes itself under `env -i` (each `go build` under its own); outputs `sums` and `frontend`. | Hand anything on as an artifact: any job of the run could replace it. |
| `sbom` | Installs syft as `_sign-image.yml` does (release archive, sha256 pin), writes both SBOMs of the linux/amd64 candidate through `cli-sbom.sh` under `env -i`, probes, uploads; outputs `sums`, the binary's sha256 and the SBOMs'. | Hold `id-token` or any write scope; run an `anchore/` action. |
| `verify-and-sign` | Downloads the six candidates of this attempt, runs `verify-cli.sh compare` against `reproduce`'s outputs, then from the compared copies writes the sidecars, takes `sbom`'s SBOMs only if they hash to its `sums`, are JSON text and its binary is the compared one (`verify-cli.sh sbom`), probes, re-checks every binary in the signing step, signs with cosign keyless, checks the set and uploads it; outputs its digests `set`. | Run any step but the pinned ones, before the comparison or after it. |
| `release` | Checks out `main`, downloads the signed set alone, probes it, checks its file list and digests against `set` (`verify-cli.sh check-digests`, last before the attach), attaches. | Download anything but the signed set; run any other step. |

`publish-chart` runs beside them and signs its own chart until the chart's
slice.

## Where each toolchain comes from

| Who | Go | Node |
|---|---|---|
| `build-binaries` | `actions/setup-go`, exactly `toolchain`'s version | — (the frontend tar) |
| `frontend` | — | `actions/setup-node`, `.node-version` |
| `reproduce` | go.dev, `scripts/ci/fetch-go.sh` → `REPRODUCE_GOROOT` | nodejs.org, `scripts/ci/fetch-node.sh` → `REPRODUCE_NODEROOT` |
| `verify-and-sign`, `release` | go.dev, `fetch-go.sh`, on `PATH` through one exact `GITHUB_PATH` line (the probe's `go version -m`) | — |

The rebuild takes every toolchain from another channel than the side it is
compared with, so one altered toolchain cannot build both. `fetch-go.sh`
requires the archive's sha256 to be the one entry go.dev's JSON listing gives
for that file; `fetch-node.sh` requires it to be the one line the release's
`SHASUMS256.txt` gives. Both trust the distributor's published digest over
TLS, no more: no signature is checked. `REPRODUCE_NODEROOT` reaches only the
recipe's frontend build (its `bin` first on that build's `PATH`), never the
job's `PATH`.

`reproduce-cli.sh` first re-executes itself under `env -i`, carrying `PATH`,
`TMPDIR` (`/tmp` when unset), the `RELEASE_*` and `REPRODUCE_*` variables, with a fresh `HOME`,
`GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null` and `NODE_OPTIONS`
(the build's heap) written by the script: no git configuration of the step
(`GIT_CONFIG_*`, its `HOME` or `XDG_CONFIG_HOME`) and no Node, npm or
corepack setting of the step reaches git or the frontend build; the git Go
runs to stamp the revision still reads the runner image's system
configuration, in both recipes alike. The re-executed run refuses any other
exported variable named as a shell identifier, and any function. The first
`bash` still reads a `BASH_ENV` file: the workflow guards refuse `BASH_ENV`.

## The trust boundary (option A)

The guarantee covers the build jobs — `frontend`, `build-binaries`,
`reproduce` — and their toolchains: a build that strays (an overlay through
GOFLAGS, a source rewritten before the build, an edited buildinfo, a file
swapped before upload) fails the comparison before anything is signed. It
does not judge the tree: a committed change to the source, or to both the
build and the recipe, builds equal on both sides; that stays the review's.
`verify-and-sign` and `release` trust their SHA-pinned actions and what
those install: anything executing in the job holding the OIDC token can sign
what it likes. What runs there is kept to a minimum and pinned step for step.

## Consumers: the signature, never the sidecar

A `.sha256` sidecar is not signed: whoever can replace a release asset
replaces the binary and its sidecar together. A consumer of a CLI binary
outside `release.yml` authenticates it through
`scripts/ci/verify-release-cli.sh TAG DIR BINARY...` (T0.2): `cosign
verify-blob` under `release.yml@refs/tags/<tag>` exactly, issuer, repository,
the tag's commit ([or its original](release-images.md)) and ref pinned, on a private copy it hashes;
gh and cosign run under `env -i`, each with a HOME of its own; a `COSIGN_*`,
`SIGSTORE_*` or `TUF_*` variable stops it. It prints the sha256 of the bytes it
verified, and nothing until every binary verified. Signatures stay P-256
until S1. A tag counts only on its version's release commit on main or a
listed line. A signature binds bytes, not a platform: a
swapped name is a refusal of service, never unsigned bytes.

- The Homebrew tap: `update-brew-tap.sh` takes the formula's four hashes from
  it alone and reads no `.sha256`; a binary that does not verify stops the
  run before anything is written, and `brew-tap-resolve.sh`, choosing a tag,
  passes over a release whose binaries lack their `.sig` or `.pem`. The run's
  later steps run main's scripts, never an open tap PR's branch copies. The
  cask's ZIP has no `release.yml` signature: its hash is the downloaded
  bytes' (#4364). The tap PR's `brand` check re-verifies the formula's
  hashes.
- Not yet: the public `install.sh` still compares the sidecar (#4423).
- The images and the desktop packages call it once their slices consume the
  CLI; the versioned bundle schema ships with I1, its first consumer.
- `release_cli_verify_test.go` runs the script over fake gh and cosign (exact
  argv; a refusal prints nothing); the tap's own tests hold its side.

## What the guards pin, and which test owns each pin

All in `internal/ciguard`.

- `TestTheCLIReleaseSignsOnlyWhatItsRebuildEquals` (`reproducible_cli_test.go`),
  over release.yml: the build matrix, the rebuild's targets and the
  downloads equal `verify-cli.sh`'s `targets=`; the rebuild and the signed
  set travel as job outputs; no `setup-go` in `reproduce`,
  `verify-and-sign` or `release`, `fetch-go.sh` before the comparison, one
  `GITHUB_PATH` line; `reproduce` uses no `actions/setup-node`; `toolchain`, `reproduce`,
  `verify-and-sign` (before and after its comparison) and `release` pinned
  step for step, every key GitHub honours on a step compared (`uses` with
  its owner and repository case-insensitively and its ref a full commit
  sha, the rebuild's env map exactly); no other job signs or holds `id-token`; `build-binaries`,
  `reproduce`, `verify-and-sign` and `release` on the literal
  `ubuntu-latest`; no `if` or `continue-on-error` on a comparing job or step;
  every artifact name carries the run attempt. What reaches a step is an
  allowlist: no `env:` or `defaults:` at the workflow level; on a CLI job
  (`ref` to `release`) no `env:`, `defaults:`, `container:` or `services:`,
  each step's `shell` absent or `bash`, no `working-directory`, no key the
  guard does not read; no `BASH_ENV`, `ENV`, `BASH_FUNC_*`, `SHELLOPTS` or
  `BASHOPTS` in a step's env; no `env:` on a probe step.
- `TestTheDryRunRunsTheReleaseRecipes`: `reproducibility.yml`'s jobs are
  release.yml's step for step, every key (the version aside), its `verify` job is
  `verify-and-sign` up to the comparison plus the altered candidate, the
  same runner, Node and execution pins, `contents: read` only, its triggers.
- `TestTheCLIRecipesWriteTheirGoEnvironmentOut`: both recipes' `go build`
  under `env -i` with the written-out environment, the `go env` check, the
  ldflags, one tree hash, `.node-version` one exact version.
- `TestTheReleaseRecipesRunAsTheJobsInvokeThem`: the jobs' own steps end to
  end over a fixture repository; the rebuild builds its frontend with
  `REPRODUCE_NODEROOT`'s node and corepack, not the `PATH`'s; under git
  configuration (`GIT_CONFIG_*`, `HOME`, `XDG_CONFIG_HOME`) and Node
  settings it writes no marker and gives the clean outputs, and a function
  a `BASH_ENV` file defines does not reach it (the first `bash` still reads
  that file: the workflow guards refuse `BASH_ENV`).
- `TestTheRecipesRefuseATreeBeyondItsCommit`: a dirty or hidden tree.
- `TestAnOverlayBuildDoesNotEqualItsCleanRebuild`: what `verify-cli.sh`
  refuses (`compare`, `recheck`, `check-set`, `check-digests`).
- `TestFetchGoInstallsOnlyThePublishedArchive`,
  `TestFetchNodeInstallsOnlyThePublishedArchive`: the installers refuse an
  unlisted digest, zero or two listed entries; `fetch-node.sh` also a
  malformed version, an existing destination and an archive without an
  executable `bin/corepack`.
- `TestNoReleaseShipsUnprobed` and its breach witnesses
  (`exact_release_source_test.go`): the exact-tag probe immediately before
  every shipping step; the one probe seal (`check-digests`) admitted in
  release.yml's `release` job only; the `GITHUB_ENV`/`GITHUB_PATH` lines and
  toolchain variables a binary workflow may write.

A change to these jobs or scripts updates the test that pins it in the same
change, with the mutation it was seen red on.

## The dry run

`reproducibility.yml` runs `toolchain`, `frontend`, `build-binaries`,
`reproduce` and `verify` (the comparison, then an altered candidate the
comparison must refuse) with version `0.0.0`: nothing signed, attached or
published. It runs on a pull request touching a recipe, an installer, the
frontend build, `.node-version`, `go.mod`, `vendor/` or the two workflows,
on a push to `main` touching those or `studio/**`, and on dispatch. It must
be green on `main` before a release ships.

## Reading a failed comparison

- `verify-and-sign`'s comparison step names each differing binary with both
  sha256 and prints the candidate's `go version -m`. The rebuild's
  buildinfo is in the `reproduce` job's log: `reproduce-cli.sh` prints
  `go version -m` of every binary it built (`build-cli.sh` does the same in
  each build leg). Diff the two: a different `go` line, build setting or
  `vcs.*` value points at the toolchain or the tree; identical
  buildinfo with different bytes points at an input the buildinfo does not
  record (an overlay, the frontend).
- "the frontend rebuilt from the tag hashes to …": the two frontend builds
  differ; compare the `frontend` job's `tree` with `reproduce`'s `frontend`.
- "the candidate set is not one binary per target": a missing, extra or
  misnamed artifact of this attempt.
- On a tag, a mismatch is a failed release, never a bypass: the run keeps
  both sha256 sets and both buildinfos, the release is superseded, the cause
  fixed on `main`, a new tag cut (ADR-188 decision 8).

## Re-runs: only *Re-run all jobs*

Every artifact name carries `${{ github.run_attempt }}` and each job reads
its own attempt's names only. *Re-run failed jobs* or a re-run of one job
finds no artifact of its attempt and fails; re-run all jobs.
