# Delivering `main` to the PIC GitLab

Development and landing happen on GitHub. The operator delivers `main` and the
tags to the PIC GitLab
(`pic.sg.social.gouv.fr:socialgouv/produits-dnum/studio-tech/iterion/iterion`)
by hand, with `task pic:deliver`. Both forges hold the **same history**: the
same commits under the same ids, each one **Verified** on both (#4860).

## Why the same commits can be verified on both

GitLab marks a commit Verified only when the key that signed it is uploaded
to a GitLab account, and the committer email is a verified email of that
account and a user id of the key. GitHub asks the same of its own accounts. So
every commit of `main` is written and signed by the operator, and a release by
CI, with keys and emails both forges know
([every commit of main is signed by a key main lists](merge-policy.md#every-commit-of-main-is-signed-by-a-key-main-lists)),
and a delivery has nothing left to rewrite.

A commit that GitHub's own merge writes is the exception to avoid: its
committer is `GitHub <noreply@github.com>` and its key is GitHub's, which no
PIC account holds.

## Deliver

From a full clone, on a machine that reaches the PIC over SSH and holds the
signers' public keys. The Claude Code sandbox hides both, and will not do.

```sh
task pic:deliver              # reads and checks, pushes nothing
task pic:deliver -- --push    # the same, then pushes
```

[`scripts/pic/deliver.sh`](../scripts/pic/deliver.sh) reads `main` and the
tags on both forges, by their full names, and fetches what the PIC lacks by
object id: no local branch, tag or remote-tracking ref takes part. Then:

1. **It only adds.** The PIC's `main` must be in the history of GitHub's
   `main`, and a tag both hold must be the same object. Nothing in the script
   forces, moves or deletes a ref.
2. **It checks what the PIC will show.** Every commit the PIC's `main` gains
   or that a new tag brings, and every release tag (`v*`), must carry a good
   signature by a key of [`scripts/ci/main-signers`](../scripts/ci/main-signers),
   as `main` lists them, whose user ids name the committer's (the tagger's)
   email. A key of [`scripts/ci/release-signers`](../scripts/ci/release-signers),
   which CI signs releases with, does for a release tag (`v*`) and for the
   release commit it names, or named before the release was retracted; no other
   commit passes under it. A release tag must also stand under the name it was signed with. The
   other tags travel unread, but for `releaseflow-pending-*`: the release
   workflow deletes these markers and moves them, so they stay on GitHub.
3. **It pushes once.** The push is atomic: `main` and every tag, or nothing.
   The outcome is read back on the PIC, whatever git's exit code says.

Exit 0 means delivered, nothing to deliver, or a dry run that would deliver;
1 means refused, and stderr says why; 2 is a usage error.

| option | what it does |
| --- | --- |
| `--push` | delivers; without it, the run is dry |
| `--no-tags` | delivers `main` alone |
| `--allow-unverified` | delivers what the PIC cannot verify, and names it |

## Refusals

| stderr | cause and fix |
|---|---|
| `… is not in the history of GitHub's main` | someone pushed to the PIC directly, or one of the two histories was rewritten. Look at the PIC's tip first; only a rewrite the operator decided is pushed by force, by hand. |
| `… tag(s) name another object on each forge` | a tag was moved on one side. Tags do not move: find out who moved it. `--no-tags` delivers `main` meanwhile. |
| `… object(s) the PIC cannot verify as the operator's` | each line names one, and why. `signed by a key this keyring lacks`: GitHub's own merge wrote it, or a signer whose public key this machine has not imported. `not signed`, `… does not list`, `… has no valid user id for …`: it reached `main` or the tag outside `land.sh` and the release. `a key for releases alone, and no release tag names it`: the release key signed something else, or a release's tag was deleted without its [retraction](merge-policy.md#releases-and-the-queue). Find out which; if no tag is missing, treat the key as leaked ([ADR-197](adr/197-main-is-one-signed-history-on-every-forge-and-ci-signs-its-releases-with-a-key-of-their-own.md)). `main` is never rewritten, so such a commit stays: `--allow-unverified` delivers it, and the PIC shows it unverified. `its signature does not verify`: the key expired or was revoked, or the object was altered. `its tag object is signed as …`: a signed tag was copied under another name. |
| `the PIC does not hold the delivery` | git's own message follows. A protected-tag rule of the PIC refuses the whole push: allow the tag for your account, or pass `--no-tags`. When git's message shows the refs updated, another delivery followed yours: run again. |
| `whether it holds the delivery is not known`, `the push was sent: run this again` | the PIC could not be read after the push, or the script was stopped. Run again: it delivers, or says there is nothing to deliver. |
| `this clone is shallow` | deliver from a full clone (`git fetch --unshallow`). |

## Once per operator

1. **The remote.** Add it from the primary checkout (the `.git/config` it
   writes is shared by every worktree):
   `git remote add pic git@pic.sg.social.gouv.fr:socialgouv/produits-dnum/studio-tech/iterion/iterion.git`.
2. **The key on both forges.** Upload the public key
   (`gpg --armor --export <fingerprint>`) to your PIC account (Preferences →
   GPG keys) and to GitHub.
   The release key of [`scripts/ci/release-signers`](../scripts/ci/release-signers)
   goes there the same way, with its own email.
3. **The email.** Add the committer email (`git var GIT_COMMITTER_IDENT`) to
   both accounts and confirm it. It must also be a user id of the key.
4. **After a key rotation.** Keep the old key on both accounts, neither
   expired nor revoked there: it is what verifies the commits it signed.

## State and limits

- The PIC's `main` stands at `50268816` (2026-12-24), a commit of the history
  GitHub's merges wrote. Until the full re-signing of the history (#4860),
  every delivery is refused: the commits after it carry GitHub's signature.
- The tests are [`internal/picdeliver`](../internal/picdeliver/doc.go): they
  run the script against scratch repositories with throwaway keys.
