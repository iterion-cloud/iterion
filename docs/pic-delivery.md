# Delivering `main` to the PIC GitLab

Development and landing happen on GitHub. The operator delivers `main`
periodically to the PIC GitLab
(`pic.sg.social.gouv.fr:socialgouv/produits-dnum/studio-tech/iterion/iterion`).
`task pic:deliver` does it so that every delivered commit shows **Verified**
on the PIC (#4634).

## Why a plain mirror push is not enough

GitLab marks a commit Verified only when the key that signed it is uploaded
to a GitLab account, and the committer email is a verified email of that
same account and a user id of the key. Every commit `main` gains on GitHub is
a squash merge with committer `GitHub <noreply@github.com>`, signed with
GitHub's web-flow key `B5690EEEBB952194`. No PIC account holds that key, so a
mirror push shows "Unverified signature" on each of them. The PR author's own
signature never reaches `main`, because the squash replaces the branch's
commits.

## What a delivery does

[`scripts/pic/deliver.sh`](../scripts/pic/deliver.sh) fetches `origin/main`
and `pic/main` and reads both tips once. It then replays each `main` commit
the PIC lacks onto the PIC's tip. A replay is written byte by byte:

- **Copied from the source commit:** the tree and the author line, as
  stored. The message is copied without its trailing blank lines, then gains
  one last line, `GitHub-Commit: <source sha>`. That line joins a final
  trailer block, and is a paragraph of its own otherwise.
- **The committer** is the operator delivering.
- **The signature** is the operator's OpenPGP key (`user.signingkey`, or
  `--key`).
- **The parents** are the PIC counterparts of the source parents: the
  replay made in the same run, or the commit itself when the PIC holds it as
  is. A merge commit therefore replays too, as long as its parents were
  delivered in the same run or are on the PIC unchanged.

The last line is how the next delivery finds where the previous one stopped.
It is also how a reader maps a PIC commit back to GitHub:

```sh
git cat-file commit <pic sha> | tail -n1      # → GitHub-Commit: <github sha>
git rev-list pic/main | while read -r c; do
  [ "$(git cat-file commit "$c" | tail -n1)" = "GitHub-Commit: <github sha>" ] && echo "$c"
done
```

**What the PIC's tip is trusted for.** The script accepts the tip in one of
two forms. It can be a commit of GitHub's `main` itself, like the first
mirror. It can also be a replay that passes the checks below and is signed
by the delivery key, or by a key passed with `--accept-key`. A signature
covers the hashes of the parents, so a trusted tip vouches for the whole PIC
history beneath it. A commit pushed to the PIC by anyone else is refused,
even one that copies a replay exactly but is not signed by an accepted key.

A source tag on a delivered commit that the PIC lacks is recreated on the
PIC's counterpart. An annotated tag keeps its message, cut before its own
signature the way git cuts it (at the last signature block), and becomes a
tag signed by the operator. A lightweight tag stays lightweight. A tag that
cannot be placed is reported as a warning and left alone, and never stops
the commits. That covers four cases: the PIC already holds it on another
commit, it tags another tag, it is not a tag object, or its commit was
delivered by an earlier run.

Before pushing, the script reads back every object it wrote and refuses the
delivery on any difference:

- **Each commit:** exactly the headers `tree`, `parent`…, `author`,
  `committer` and `gpgsig`; the source's tree and author line; the expected
  parents; the operator as committer; the message, which must be the
  source's followed by the `GitHub-Commit:` line; and one good signature by
  the delivery key.
- **The new tip:** it holds `origin/main`'s tree and descends from the PIC's
  tip.
- **Each tag:** its headers, its message, and its signature.

Git runs with replace refs ignored, and every check runs the signing program
the script resolved. A repository with grafts, or a shallow one, is refused.

The push is atomic and never follows tags. It leases the PIC branch on the
tip read at the start, so the whole delivery is refused if the branch moved
since then, in either direction, or if one of the tags appeared on the PIC.

## Once per operator

1. **The remote.** Add it from the primary checkout (the `.git/config` it
   writes is shared by every worktree):
   `git remote add pic git@pic.sg.social.gouv.fr:socialgouv/produits-dnum/studio-tech/iterion/iterion.git`.
2. **The key on the PIC.** Upload the public key to your PIC account
   (Preferences → GPG keys): `gpg --armor --export <fingerprint>`.
3. **The email.** Add the committer email (`git var GIT_COMMITTER_IDENT`) to
   the same account and confirm it. It must also be a user id of the key:
   the script refuses otherwise, since GitLab would not verify the commits.
4. **The key type.** OpenPGP only (`gpg.format` unset or `openpgp`). Every
   key able to sign must be RSA ≥ 3072 or ECDSA P-384/P-521: the script
   refuses an Ed25519 or a smaller key unless `--allow-weak-key` is passed
   ([pq-crypto](../.agents/skills/pq-crypto/SKILL.md)).
5. **After a key rotation**, the PIC's tip is signed by the previous key:
   pass it once with `--accept-key <previous fingerprint>`.

## Deliver

From a checkout of this repository, on the operator's machine. SSH and
`gpg-agent` are needed, so the Claude Code sandbox, which hides both, will
not do.

```sh
task pic:deliver              # replays and verifies, pushes nothing
task pic:deliver -- --push    # the same, then pushes
```

The output names every replay (`replay <github> -> <pic> <subject>`) and every
tag, then `verified N commits and M tags`. Warnings go to stderr. Exit 0
means delivered, verified, or nothing to deliver; 1 means refused, and
stderr says why; 2 is a usage error. A dry run and the push that follows sign
at different times, so their SHAs may differ: only the pushed ones count.

## Refusals

| stderr | cause and fix |
|---|---|
| `committer email … is not a user id of key …` | the git identity and the key disagree; deliver with the email the key names. |
| `key … signs with …: use RSA >= 3072 or ECDSA P-384` | a weak signing key; change keys, or pass `--allow-weak-key` and say so. |
| `pic/main … is neither a replay nor a commit of origin/main` | someone pushed to the PIC directly. Look at that commit before anything else. |
| `pic/main … claims to replay … but is not a verified replay` | the PIC's tip carries a `GitHub-Commit:` line but fails a check or is not signed by an accepted key: a forged replay, or the previous key after a rotation (`--accept-key`). |
| `… the source history was rewritten` | GitHub's `main` no longer contains the last delivered commit. |
| `parent … is neither delivered by this run nor on pic/main as is` | a merge whose branch starts at a commit an earlier run delivered; not supported. |
| `source commit … holds a NUL byte` / `declares a non-UTF-8 encoding` | a message the replay cannot copy exactly. |
| `shallow repository` / `… rewrites parents` | deliver from a full clone without grafts. |
| `push to pic refused: nothing was delivered` | the PIC branch moved during the run, or a tag appeared there; run again. |
| `verification failed, nothing pushed` | the replay is wrong: a bug of the script, never something to push past. |

## State and limits

- The PIC history holds GitHub's own SHAs up to `50268816` (the first mirror
  push, 2026-12-24), and replays after it. Older commits keep the signatures
  they had on GitHub.
- A full-history rewrite, re-signing everything, is planned. A mode that
  starts from the root and force-replaces the PIC branch does not exist yet.
- The tests are [`internal/picdeliver`](../internal/picdeliver/doc.go). They
  run the script, and one mutant of it per verification guard, against
  scratch repositories with throwaway keys.
