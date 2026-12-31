# ADR-197 — Main is one signed history on every forge, and CI signs its releases with a key of their own

- **Status**: Accepted — the owner decided the signed history on 2026-12-30 and the release key on 2026-12-31. Built: the signed landing (#4866, #4879), the delivery of the same commits (#4874), the release landed under a signature (#4876) and, with this record, the release key. The rewrite of the older commits is pending and needs the owner's separate approval.
- **Date**: 2026-12-31
- **Deciders**: jo (the need, the decisions, the second key), Claude (the design, the record)
- **Amends**: [ADR-187](187-workflows-run-on-the-job-token-and-github-signs-the-release-commit.md) — GitHub no longer signs the release that lands
- **Relates to**: [ADR-189](189-hosted-runners-are-the-ci-and-the-ci-is-the-gate.md) (the gate `land.sh` holds) · [merge policy](../merge-policy.md#every-commit-of-main-is-signed-by-a-key-main-lists) (the rules in force) · [delivering to the PIC](../pic-delivery.md)
- **Serves**: [#4860](https://github.com/iterion-cloud/iterion/issues/4860)

`main` is the same history on GitHub and on the PIC GitLab, commit ids
included, and both forges verify every commit. The operator signs what he
lands. CI signs the releases it cuts, with a key that signs nothing else.

## Context

A forge marks a commit verified when three things hold: the signature is good,
its key belongs to an account of that forge, and the committer's email is
verified on that account and named by the key. GitHub signs what its own merge
button and its API write with a key no other forge can be given. A commit
written that way can never be verified on the PIC.

Signing a copy for the PIC instead gives the two forges different commit ids.
Every link, tag and release signature that names a commit then needs a
translation, and the two histories can only be compared through it.

Releases add a constraint. They are cut by CI, after a green heavy run, on the
commit that run proved. A first version kept every key out of CI: it wrote the
release commit on a branch of its own, and the operator signed the copy that
lands. Any landing on `main` makes a waiting cut stale, and several sessions
land on the same day, so a release needed the operator within the hour.

## Options considered

For the history:

- **GitHub's merge button.** Its commits are verified on GitHub alone.
- **A signed copy for the PIC.** Two histories, as above. This was the
  delivery's first form.
- **The squash is written and signed locally, then pushed.** One commit,
  verified on both. **Chosen**: `scripts/ci/land.sh`.

For the releases:

- **The operator signs each cut.** No key in CI, but a release waits for a
  person and is lost at the next landing. Kept as the way out when CI cannot
  land a cut.
- **The operator's key in CI.** One key to manage, but a workflow able to sign
  as the operator would make his signature worth nothing on any commit.
- **A key of CI's own, for releases alone.** **Chosen.** Its signature says
  which door wrote the commit, and the key can be replaced without touching the
  operator's.
- **The same, behind an approval in GitHub.** The waiting cut would go stale
  again.

## Decision

1. **Every commit of `main` is signed by a key `main` lists.**
   `scripts/ci/main-signers` holds the keys that sign any commit.
   `scripts/ci/release-signers` holds those that sign a release's commit and tag,
   and nothing else. No key is in both.
2. **Each reader holds the release key to releases.** `land.sh` reads
   `main-signers` alone. The release readers accept either list on a commit they
   have proven to be a release. The PIC's delivery accepts the release key on a
   release tag, and on the commit that such a tag names, or named before the
   release was retracted.
3. **CI signs in a job of its own.** `version.yml`'s `sign` job runs main's
   helper after `publish`. It proves the cut again, writes the same tree,
   parent, author and message under the release key, and pushes the commit and its
   tag in one atomic push with the release app's token.
4. **The key lives in the `release` environment**, as `RELEASE_SIGNING_KEY`. Only
   `main`'s workflow runs enter it. The release app's key is there already and
   may push `main` past its rules, so the new key lets nobody push who could not
   before. The helper reads it out of the environment before it starts any other
   program, keeps it in a keyring it deletes, and refuses a key that
   `release-signers` does not list.
5. **The identity is separate.** The key names `iterion release` and an email
   that is only used for this, verified on the owner's accounts of both forges.
6. **The key is RSA 4096 and signs over SHA-512.** GnuPG does not sign with a
   post-quantum algorithm yet, and both forges verify RSA. It expires after two
   years.

## Consequences

- A release appears by itself again, a job after it is cut. If `main` moves in
  between, the run ends green and the next heavy run cuts again.
- Whoever holds both the release key and a right to push `main` can publish a
  false release that both forges show as verified. The environment's branch
  policy keeps a pull request's runs away from the key; `internal/ciguard`'s
  release-app guard refuses the pull request that would hand it to another job.
- The operator's look at a cut is gone, so what CI may release is what `main`
  says: a dispatch takes a `release/vN` branch only once `main` lists the line.
- **Replacing the key.** Make a new one, list its fingerprint, register it on both
  forges, then replace the secret. Keep the old line: it names who signed the
  older releases.
- **A key that leaked** is revoked on both forges, its line removed and the secret
  deleted. GitLab then shows the releases it signed as unverified, and the
  readers here, which no longer find its line, refuse them.
- Without the secret, a cut waits for the operator's own command.
- The older commits of `main` are not verified on the PIC until the history is
  rewritten. Their trees, authors, messages and dates will not change; their ids
  will, and each rewritten commit names its original.
