# Iterion Desktop — Distribution

## Release flow

Pushing a `v*` tag triggers two GitHub Actions workflows in parallel:

1. **`release.yml`** (existing) — builds the CLI binaries for 6 platforms
   and attaches them to the GitHub Release.
2. **`desktop-release.yml`** (new) — builds the desktop binaries for the
   same 6 platforms, generates the manifest (each artefact's sha256), signs
   the manifest, and attaches everything to the same GitHub Release.

The two workflows do not collide because every desktop artefact is
prefixed `iterion-desktop-*`.

## Artefacts produced per release

```
iterion-desktop-darwin-universal.zip       # Iterion.app/, universal amd64+arm64, ditto-compressed
iterion-desktop-windows-amd64.exe         # portable
iterion-desktop-windows-amd64-installer.exe
iterion-desktop-windows-arm64.exe
iterion-desktop-windows-arm64-installer.exe
iterion-desktop-linux-amd64.AppImage
iterion-desktop-linux-amd64.tar.gz        # raw binary + desktop file/icon
iterion-desktop-linux-amd64.deb           # Debian/Ubuntu package with desktop + CLI
iterion-desktop-linux-arm64.AppImage
iterion-desktop-linux-arm64.tar.gz        # raw binary + desktop file/icon
iterion-desktop-linux-arm64.deb           # Debian/Ubuntu package with desktop + CLI
iterion-desktop-manifest.json
iterion-desktop-manifest.json.sig
```

## Auto-update flow

1. Running desktop polls `releases/latest/download/iterion-desktop-manifest.json`
   on startup (and every 4h thereafter, while the user has auto-check on).
2. Downloads `iterion-desktop-manifest.json.sig` and verifies it against
   the embedded public key, `PublicKeyPEM` in
   [`cmd/iterion-desktop/updatesig`](../cmd/iterion-desktop/updatesig/updatesig.go).
3. Selects the artefact for `GOOS/GOARCH`, downloads it, reading no more
   than the `size` the verified manifest names (one byte more fails the
   update).
4. Checks the artefact's bytes against the `sha256` the verified manifest
   carries (`updatesig.Download` does both).
5. Atomic-swaps the binary on disk (per-OS strategies in
   `updater_apply_*.go`).
6. Emits a `update:applied` event so the SPA can prompt for restart.

The user can also trigger updates manually via Settings → Updates → "Check
now".

The manifest is the one signed object of a release: ECDSA on NIST P-384
over the SHA-384 digest of `iterion-desktop-manifest\0` followed by the
manifest's bytes, an ASN.1 DER signature written in hex.
`scripts/desktop/sign-release.sh` makes it and refuses any file but the
manifest, and any key whose public half is not `PublicKeyPEM` (a signature
under another key would publish a release no binary accepts;
`UPDATER_EXPECTED_PUBLIC_KEY`, a PEM file, names another expected key, for
the tests' throwaway keys); `cmd/iterion-desktop/updatesig` checks it; that package's tests run
the real signer and manifest generator against the verifier. No artefact is
signed: a build job's output never goes through the key, so a compromised
build cannot obtain a signature that verifies as a manifest.

The manifest's `released_at` is the tagged commit's time, which the
`publish` job passes as `RELEASED_AT` (`generate-manifest.sh` takes the
current time without it): a replayed publish regenerates the same bytes,
which the signature already attached still verifies, since the upload never
overwrites a file.

Binaries released before the P-384 key embed an Ed25519 key whose private
half was stolen in the December 2026 incident. They verify nothing the new
key signs, so they never update themselves past it: reinstall them from the
release page.

## Signing setup

### One-time: generate the key pair, offline

```bash
./scripts/desktop/updater-keygen.sh <dir>
```

It writes `<dir>/updater-p384.pem` (the private key, mode 0600) and
`<dir>/updater-p384.pub.pem`, and prints the public key. Run it on the
release owner's machine: the private key never enters this repository.

### One-time: configure the repository

1. Paste the public key (the whole PEM the script printed) into
   `PublicKeyPEM` in `cmd/iterion-desktop/updatesig/updatesig.go` and
   commit. `TestTheShippedKeyIsAP384PublicKey` refuses anything but a P-384
   public key.
2. Create the `desktop-release` Environment, before any release tag runs,
   with a deployment rule for `v*` tags AND the owner as required reviewer,
   with administrators not allowed to bypass it, then put the private key
   (the whole `updater-p384.pem`) in its `UPDATER_SIGNING_KEY` secret. The
   reviewer is what guards the key: the workflow file runs from the tagged
   commit, so a `v*` tag can carry a workflow without the `ref` job, and
   only an approval lets a run read the secret. A ruleset restricting who
   creates `v*` tags narrows the risk but does not replace the reviewer: its
   "GitHub Actions" bypass admits every workflow's job token. The release workflow's `publish` job is the
   only one that declares the Environment, and it signs only the manifest it
   generates; the build jobs hold no key.
3. **Verify**: sign a manifest with
   `UPDATER_SIGNING_KEY="$(cat <dir>/updater-p384.pem)" ./scripts/desktop/sign-release.sh <dir>/iterion-desktop-manifest.json`,
   then `./scripts/desktop/verify-release.sh <dir>/updater-p384.pub.pem <dir>/iterion-desktop-manifest.json`
   prints `Verified OK`.

## Rollback

If a desktop release contains a critical bug:

1. Download the previous `iterion-desktop-manifest.json` from the prior
   tag and re-upload it as the latest tag's manifest. This stops auto-update
   from offering the bad version.
2. Optionally, untag the bad release on GitHub (or mark it as draft) so
   the static `releases/latest/...` URL falls through to the previous one.
3. The CLI release remains independent — `release.yml` artefacts are not
   affected.

## Future: code-signing

V1 ships unsigned. When code-signing is added:

- macOS: developer certificate + notarisation via `xcrun notarytool`. Hook
  point in `desktop-release.yml` is gated on `secrets.MACOS_DEVELOPER_ID_CERT_BASE64`.
- Windows: code-signing certificate via `signtool`. Hook point gated on
  `secrets.WINDOWS_CERT_BASE64`.

Adding either does NOT replace the ECDSA P-384 manifest signature — both
exist independently. The P-384 layer is the trust anchor for our update
channel; OS signing is only a UX improvement (Gatekeeper / SmartScreen).
