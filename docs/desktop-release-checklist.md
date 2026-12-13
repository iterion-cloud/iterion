# Desktop — release checklist

Walk this checklist before pushing a `desktop-v*` (or `v*` if CLI + desktop release together) tag. It's the gate between "code is QA-clean on every platform" (covered by [desktop-qa-checklist.md](desktop-qa-checklist.md)) and "the release is published, signed, and announced".

A box left unticked is a release that ships broken. Resist the urge to bypass.

## 1. Code freeze

- [ ] All changes intended for the release are merged to `main`.
- [ ] CI is green on the head commit (lint, unit tests, e2e tests, Trivy).
- [ ] [docs/desktop-qa-checklist.md](desktop-qa-checklist.md) — assignment grid filled, every cell signed off.
- [ ] No P0 or P1 bugs labelled `desktop-qa` open against the release branch.

## 2. Versioning

- [ ] `package.json` version bumped (or `release-it` ran successfully and bumped it).
- [ ] `charts/iterion/Chart.yaml` `appVersion` matches `package.json` (CI guard would block otherwise; verify locally with `task chart:sync-version`).
- [ ] `CHANGELOG.md` updated — release-it writes it into the release commit itself; spot-check the new section for missing entries.

## 3. Signing prerequisites

These are **hard prerequisites** held outside the repo. Confirm each is current and accessible by the release operator before pushing the tag.

- [ ] **Updater signing key (ECDSA P-384)**: the `desktop-release` Environment admits `v*` tags only and names the owner as required reviewer, administrators not allowed to bypass, and its `UPDATER_SIGNING_KEY` secret holds, in PEM form, the private key matching `PublicKeyPEM` in `cmd/iterion-desktop/updatesig/updatesig.go`. If `PublicKeyPEM` has changed since the last release, see "Key rotation" below.
- [ ] **macOS Apple Developer ID**: `APPLE_DEVELOPER_ID_CERT` (.p12) and `APPLE_DEVELOPER_ID_CERT_PASSWORD` GitHub secrets present; `APPLE_NOTARIZE_API_KEY` (.p8) + `APPLE_NOTARIZE_KEY_ID` + `APPLE_NOTARIZE_ISSUER_ID` present. Cert validity > release date + 30 days.
- [ ] **Microsoft Authenticode**: `WINDOWS_SIGNING_CERT` (.pfx) and `WINDOWS_SIGNING_CERT_PASSWORD` (or SignPath / Azure Trusted Signing config) present. Cert validity > release date + 30 days.
- [ ] **GPG signing key for Linux**: `GPG_PRIVATE_KEY` and `GPG_PASSPHRASE` GitHub secrets present (for signing `.deb` + `.AppImage`). Public key published to the org's key server / `KEYS` file in the release.

If any of these is missing or expired:
- For the updater key: see "Key rotation".
- For Apple / Microsoft / GPG: pause the release until the operator with cert custody has refreshed the secret. Skipping signing on a public release is grounds to *not* ship.

## 4. Release-pipeline dry run (optional but recommended)

- [ ] On a feature branch, run `gh workflow run desktop-release.yml -f dry_run=true` (if the workflow supports it) or use a `desktop-vX.Y.Z-rc1` pre-release tag.
- [ ] Verify all 6 platform jobs succeed (macOS universal, windows/amd64, windows/arm64, linux/amd64, linux/arm64).
- [ ] Verify `generate-manifest.sh` produced valid JSON (`jq -e .` against the artefact).
- [ ] Verify the manifest's signature (`./scripts/desktop/verify-release.sh updater-p384.pub.pem iterion-desktop-manifest.json`), then that each artefact's `sha256sum` is the one the manifest lists.

## 5. Trigger the release

- [ ] Tag and push: `git tag v<X.Y.Z> && git push origin v<X.Y.Z>` (or use the `release-it` flow).
- [ ] Watch `desktop-release.yml` succeed end-to-end.
- [ ] Watch `release.yml` (CLI) succeed end-to-end (parallel job on the same tag).
- [ ] `brew-update.yml` taps the release when `release.yml` (📦 Release) completes green for its tag — the cask catches up with the desktop ZIP on the tap run Desktop Release's green completion starts — or dispatch it with `tag` to tap now. Open the tap pull request from the compare link in that run's summary (no workflow opens it), and merge it with the cask SHA once `brand` is green. If the desktop pass committed the cask to a tap pull request already open, approve its runs first ("Approve workflows to run"): a commit by the job token starts them waiting.

## 6. Post-publish verification

- [ ] `gh release view v<X.Y.Z>` shows all expected artefacts (the desktop bundles + manifest + manifest.sig + checksum + GPG sigs for Linux).
- [ ] Download and run a binary on each platform that wasn't covered by CI:
  - Open the .zip on a real Apple Silicon Mac → `/Applications/Iterion.app` opens cleanly via Gatekeeper.
  - Run the .exe-installer on a Windows host → SmartScreen accepts (post Authenticode warmup).
  - `chmod +x` and run the AppImage on Ubuntu → opens.
- [ ] Auto-update test: install vN-1 on a real machine, run `Help → Check for updates`, watch the upgrade complete.
- [ ] Brew tap: `brew update && brew install iterion-desktop` (or `brew upgrade iterion-desktop`) → installs vN.

## 7. Announcement (optional but expected for v1.0)

- [ ] Release notes drafted from `CHANGELOG.md` and the manifesto's "what's new" framing.
- [ ] GitHub Release body populated with the announcement.
- [ ] Blog post / changelog entry / tweet drafted.
- [ ] Update README.md "latest release" badges (if any).
- [ ] Update [why-iterion.md](why-iterion.md) "How to start" if the install URL or scaffolding differs.

## 8. Rollback contingency

If a release artefact ships a critical bug after publication:

- [ ] **Yank the manifest**: edit the GitHub Release to remove or replace `iterion-desktop-manifest.json` so existing users don't auto-update to the broken version. New users land on a stale version, which is preferred.
- [ ] **Re-tag a `vX.Y.Z+1` patch release** with the fix and publish; auto-update will lift users off the broken version.
- [ ] **Revert the brew cask** to the previous good version manually (the cask is `Cask/iterion-desktop.rb` in this repository). The revert holds only until the next nightly: `brew-update.yml` taps the newest release whose four CLI binaries exist — the broken one included — and catches the cask up with that release's `iterion-desktop-darwin-universal.zip` when the cask is behind it. So the revert lasts once a patch release with BOTH builds green exists (its ZIP then wins), or once that ZIP is deleted from the broken release; a desktop-only patch (its CLI build red) reaches the cask only through a `brew-update.yml` dispatch with its tag.
- [ ] **Communicate**: pin a notice on the GitHub Release describing the issue, recommended action, and patch ETA.
- [ ] **Post-mortem**: track the regression that escaped CI/QA; add a scenario to [desktop-qa-checklist.md](desktop-qa-checklist.md) so it can't recur.

## Key rotation (updater signing key)

The ECDSA P-384 key pair signing the manifest (which binds each artefact by its sha256) is the trust root for auto-update. Rotate it when:

- The private key is exposed (anywhere outside the GitHub secret store).
- The release operator with custody changes (transfer is itself an exposure window).
- It's been > 2 years since last rotation (defence-in-depth; algorithm is fine, custody isn't).

Rotation procedure:

1. Generate a new key pair offline: `./scripts/desktop/updater-keygen.sh ./new-keys`.
2. Put the new public key in `PublicKeyPEM` (`cmd/iterion-desktop/updatesig/updatesig.go`).
3. Cut a release with **both** the old and new public keys recognised — temporarily make `updatesig` accept either signature — signed with the old key; ship it and wait until > 95% of installs have updated.
4. Cut a follow-up release that drops the old public key.
5. Put the new key in the `desktop-release` Environment's `UPDATER_SIGNING_KEY` secret.
6. Securely destroy the old private key.

Without the dual-key bridge, users on the old version can't update past the rotation point because their embedded public key won't verify the new manifest. When the old private key is exposed, there is no bridge: a release it signs proves nothing, so the installs that embed it reinstall. That happened in December 2026, when the Ed25519 key was stolen and replaced by the P-384 one.

## What's not here

- CLI-only release process — covered by `release.yml` and the conventional-commits / release-it flow. The desktop release rides the same tag, dispatched by hand on it (`gh workflow run desktop-release.yml --ref v<X.Y.Z>`) while [#3740](https://github.com/iterion-cloud/iterion/issues/3740) holds its tag trigger off.
- Detailed cert provisioning (how to request an Apple Developer ID, etc.) — out of scope; once you have the cert, this checklist tells you how to use it.
- Marketing / press kit — that's a product call, not a release-engineering call.
