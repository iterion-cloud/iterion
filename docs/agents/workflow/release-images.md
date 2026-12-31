# Release images — candidate, sign, promote

How a multi-arch image reaches its final tags (`:vX.Y.Z`, `:X.Y`, `:latest`
on a tag, `:edge` and `:main` for the sandbox bases), who may sign it, and
which test pins what. The amendment to
[ADR-188](../../adr/188-a-release-binary-ships-only-once-a-rebuild-from-its-tag-equals-it.md)
(tranche 0, T0.1 and T0.3) records the decision; the CLI binaries are
[release-binaries.md](release-binaries.md).

## The flow, for every multiarch build of `_build-image.yml`

| Job | Does | May not |
|---|---|---|
| `amd64` | Builds on buildkit-operator, pushes `<sha>-<run_id>-amd64`. Holds `id-token: write` for buildd's OIDC route auth only. | Sign (`sign: false` on the action), write a final tag on a multiarch build. |
| `arm64` | Builds natively, pushes `<sha>-<run_id>-arm64`. | Hold `id-token`. |
| `merge` | Stitches both into the candidate index `<sha>-<run_id>-candidate`, computes the final tags (`:latest` through `release-line-latest.sh`), outputs `image`, `digest`, `tags`. | Hold `id-token`, write a final tag, sign. |
| `sign` | Calls `_sign-image.yml` with the candidate digest, the final tags, `github.ref_name` and `github.sha`. | — (a call, no step) |

`_sign-image.yml` has two jobs, `sbom` then `sign`. Each starts by refusing
any run whose repository name and id are not `iterion-cloud/iterion`'s (the
id survives a rename and refuses a name squatter): the repository is
public, any repository can call a reusable workflow, and the certificate
names the called workflow whoever calls it. That gate is defence in depth:
its text is this repository's, but it runs on the runner the caller's
`ubuntu-latest` resolves to, which a foreign organisation may route to a
runner of its own. What refuses a foreign signature is the repository pin
every verifier carries (`--certificate-github-workflow-repository
iterion-cloud/iterion`): the certificate names the caller's repository.
Neither job checks anything out or receives a secret but the job token.

- `sbom` (`packages: read`, no `id-token`): checks the candidate (below),
  installs syft from its release archive, pinned by version and sha256 (no
  install script), runs it under `env -i` (PATH, its own HOME and Docker
  config, no token of the job) to write an SPDX SBOM of the index's
  `linux/amd64` image, hashes it and uploads it as an artifact named after
  the candidate digest and the run attempt.
- `sign` (`packages: write`, `id-token: write`), exactly these steps:
  1. log in to GHCR; install cosign;
  2. check the candidate: the image is a package of the repository owner,
     the digest a full `sha256:`, the commit a full SHA, every final
     reference a tag of that image outside cosign's `sha256-*` space; the
     raw index the registry serves hashes to the digest, is an index, and
     its platform manifests are exactly `linux/amd64` and `linux/arm64`
     (attestation manifests aside, each on `unknown/unknown` and bound to
     one of them);
  3. download the SBOM artifact and check it hashes to the `sbom` job's
     output;
  4. `cosign sign` (annotated `version`, `commit`) of that digest and
     `cosign attest` of the SBOM on it, the index digest, keyless, P-256
     until S1 decides the algorithm;
  5. `cosign verify` and `verify-attestation` of that digest under the
     identity `https://github.com/<repo>/.github/workflows/_sign-image.yml@<github.ref>`,
     the repository and the `commit` as the certificate's workflow
     repository and SHA: a failure stops here;
  6. promote: `imagetools create --tag <each final tag> <image>@<digest>`,
     which pushes the index's own bytes for a single index source;
  7. read every final tag back: its raw manifest must hash to the signed
     digest.

A failure before the promotion moves no final tag. The promotion pushes the
tags one by one, so a failure during it can leave some final tags moved,
each at the verified digest. The candidate and the per-arch staging tags
stay, as before.

The build jobs hold `packages: write`, so this flow does not decide which
tags exist: it decides which digests a verifier accepts. A digest that
passes the documented verify is one the signer signed for this repository,
at the tag and its commit.

Single-arch builds (main's `:edge` of the server and runner, branch builds)
keep the amd64 fast path: final tags straight from the staging manifest,
unsigned, as `:edge` always was. Its tags are the branch name and `:edge` on
main only, and it refuses a release-shaped tag (`v7.0.0`, `7.0`, `latest`)
that a branch named like a release would otherwise write unsigned.

## Who may sign, and which identity counts

A Fulcio certificate names the reusable workflow that holds the signing job
(`job_workflow_ref`), at the run's ref. Every job of `_build-image.yml` could
request a token naming `_build-image.yml`, the amd64 leg included, so that
identity proves nothing about which step signed. The signer's identity names
a workflow that builds nothing and runs only the pinned steps above: it is
the only identity verifiers accept from the first release under this flow.

- `docs/cloud-deployment.md` runs `scripts/ci/verify-release-image.sh TAG
  PACKAGE`, which verifies the digest the registry serves, pinning the
  certificate's repository (`iterion-cloud/iterion`), workflow SHA (the
  tag's commit) and workflow ref (`refs/tags/<tag>`), and prints that
  digest. A release commit whose message ends with `Original-Commit: SHA` is
  a re-signed copy: its signatures name that original, which both verifiers
  follow only when GitHub verifies the copy, both commits have one tree and
  one subject, and no pull request merged into `main` or a `release/vN` line
  brought the original. Which identity a tag carries is structural, and the script reads
  it: if `_build-image.yml` at the tag has a `uses:` line calling
  `_sign-image.yml`, only the signer's identity is valid; if it exists and
  does not (v7.56.3, for example), the `_build-image.yml` identity with the
  same pins, for that tag alone, never for a later tag, whatever fails; if
  it is missing (v0.1.0 to v0.24.0), the tag is refused. A failed read stops
  the script, never answers.
- `release-images.yml`'s `await-server` resolves `iterion:<tag>` to a digest
  once and requires `cosign verify` of that digest under the signer's
  identity for this repository, ref and commit; a tag that does not verify
  fails the job at once. It outputs the
  verified digest, and the runner and the five sandbox finalizes build
  `FROM ghcr.io/<owner>/iterion@<digest>` (`ITERION_IMAGE`). The finalize
  `BASE` stays `*-base:edge` (#4363).

## Why the signer is nested in `_build-image.yml`

Every caller builds through `_build-image.yml`, so every multiarch path goes
through the signer without a caller wiring it: the server (`image.yml` on a
tag), the runner, the LLM gateway and the finalizes (`release-images.yml`), the sandbox bases
(`sandbox-images.yml`). `_finalize.yml` calls `_build-image.yml` from a
five-leg matrix, and a matrix job's outputs do not aggregate per leg: a
caller-side signer could not get each variant's digest. Inside the call, the
digest goes from `merge` to `sign` as a job output. Nesting depth is three
from `image.yml` and four from `release-images.yml`, within GitHub's limit.

## The qualification

`release-qualification.yml` (dispatch only) calls `_qualify-image.yml`,
which builds a scratch image (`ci/release-qualification/Dockerfile`: one
text file, the probe stage) for both architectures, pushes it as a candidate
to `ghcr.io/<owner>/iterion-qualification`, calls the real signer from a
nested job and checks the outcome in a `verdict` job:

- `promote`: the run is green; the certificate verifies as
  `_sign-image.yml@<ref>` and not as `_qualify-image.yml`,
  `release-qualification.yml` or `_build-image.yml`; every final tag hashes to
  the candidate digest.
- `failed-signature`: the signer is handed a commit its certificate cannot
  name; its verify step fails, so the run is red by construction. The verdict
  job is green once the signature exists under the signer's identity for the
  real commit, the jobs API shows the sign job failed at its verify step with
  the promotion and read-back skipped, and no final tag exists.

Run it after a change to the signer, the promotion or cosign, and before the
first release under this flow. S1a (#4361) extends it to the signing
algorithms.

## What the guards pin

In `internal/ciguard/image_signer_test.go` unless named.

- `TestOnlyTheImageSignerSigns`: no workflow but `_sign-image.yml` runs
  `cosign sign`, `cosign attest` or `sign-blob` (release.yml's CLI and chart
  signers aside), every `cosign` in code is followed by a literal
  subcommand (so `"$(command -v cosign)" sign` is refused), both read after
  quote removal (`co''sign sign` is cosign), and every
  buildkit-operator call passes `sign: false`. The amd64 leg still holds
  `id-token: write`: code it runs could sign, under the `_build-image.yml`
  identity, which every verifier refuses.
- `TestTheImageSignerRunsItsPinnedSteps`, `TestTheImageSignerRefusesAForeignCaller`,
  `TestTheSBOMIsWrittenWithoutTheSigningToken`: `_sign-image.yml` job for
  job and step for step, the repository gate first in each job.
- `TestTheSyftDownloadIsPinnedByVersionAndSHA256`,
  `TestSyftRunsWithoutTheActionsRuntimeToken`: the syft install refuses an
  archive that does not hash to its pin, and syft runs without the job's
  tokens.
- `TestAMultiarchBuildPublishesOnlyThroughTheSigner`: `_build-image.yml`'s
  jobs are exactly `pr-validate`, `amd64`, `arm64`, `merge`, `sign`, each
  with pinned permissions (only `amd64` and `sign` hold `id-token`); every
  job's writes are the two staging pushes, the merge's candidate and the
  fast-path line under `if: ${{ !inputs.multiarch }}`; the fast-path tags
  are the branch and `:edge` on main; `sign` calls the signer with the
  candidate.
- `TestEveryReleaseImagePathGoesThroughTheSigner`: the callers of
  `_build-image.yml` ship nothing themselves and pass `multiarch` as pinned
  (the server on a tag, the release runner and finalizes, the sandbox
  bases); no workflow but `_build-image.yml` and `_sign-image.yml`'s
  promotion writes to a release package (`iterion`,
  `iterion-runner-devbox`, `iterion-llm-gateway`, `iterion-sandbox-*`), classified or not. That
  check reads package names in the workflow's text, a heuristic: a name
  the shell assembles (`${GITHUB_REPOSITORY#*/}`) escapes it, and the build
  jobs hold `packages: write` anyway. The guarantee is the verifiers' pins:
  a tag a stray write moves names a digest they refuse.
- `TestAwaitServerVerifiesTheSignedDigest`: `await-server` verifies the
  digest it resolved, under the signer's identity and the repository, with
  exactly those arguments (no identity regexp, no repeated pin), and hands
  on that digest even when the tag moves after the check; the runner and
  the finalizes build from it.
- `TestTheDocumentedVerifyNamesTheSigner`: the deployment runbook runs
  the script and decides no identity in its own code; any `cosign verify`
  it shows names the signer exactly, with every pin.
- `TestTheReleaseImageVerifyScriptDecidesFromTheTagsTree`
  (`release_image_verify_test.go`): the script over fake gh, docker, cosign
  and base64; each identity, its cosign arguments exactly, and every failed
  read refused before cosign runs.
- `TestTheQualificationStaysOnItsScratchPackage`: dispatch only, the leg
  callable from the qualification alone, every pushed reference in
  `iterion-qualification`.

`TestImageStagingCannotMixWorkflowRuns` (`image_staging_test.go`) runs the
merge step's shell over a captured registry: the candidate index takes this
run's two staging manifests, and the merge writes only that candidate.
