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
the PIC lacks onto the PIC's tip:

- **Unchanged from the source commit:** the tree, the author, the author date
  and the message. The message gains one last line,
  `GitHub-Commit: <source sha>`.
- **The committer** is the operator delivering.
- **The signature** is the operator's OpenPGP key (`user.signingkey`, or
  `--key`).
- **The parents** are the PIC counterparts of the source parents, so a merge
  commit replays too.

The last line is how the next delivery finds where the previous one stopped.
It is also how a reader maps a PIC commit back to GitHub:

```sh
git cat-file commit <pic sha> | tail -n1      # → GitHub-Commit: <github sha>
git log pic/main --format=%H --grep='^GitHub-Commit: <github sha>$'
```

A source tag on a delivered commit that the PIC lacks is recreated on the
PIC's counterpart. An annotated tag keeps its message and becomes a tag
signed by the operator. A lightweight tag stays lightweight.

Before pushing, the script reads every object it wrote back from the object
database and refuses the delivery on any difference. It checks the tree,
the parents, the author line, the message, the last line, the committer, a
good signature by the expected key, the new tip's tree against
`origin/main`'s, and each tag's target, name and signature. The push is
atomic and never forces: if the PIC branch moved after the fetch, or one of
the tags appeared there, the whole delivery is refused.

## Once per operator

1. **The remote.** Add it from the primary checkout (the `.git/config` it
   writes is shared by every worktree):
   `git remote add pic git@pic.sg.social.gouv.fr:socialgouv/produits-dnum/studio-tech/iterion/iterion.git`.
2. **The key on the PIC.** Upload the public key to your PIC account
   (Preferences → GPG keys): `gpg --armor --export <fingerprint>`.
3. **The email.** Add the committer email (`git var GIT_COMMITTER_IDENT`) to
   the same account and confirm it. It must also be a user id of the key:
   the script refuses otherwise, since GitLab would not verify the commits.
4. **The key type.** OpenPGP only (`gpg.format` unset or `openpgp`): RSA ≥
   3072 or P-384 until GnuPG signs post-quantum, never Ed25519
   ([pq-crypto](../.agents/skills/pq-crypto/SKILL.md)).

## Deliver

From a checkout of this repository, on the operator's machine. SSH and
`gpg-agent` are needed, so the Claude Code sandbox, which hides both, will
not do.

```sh
task pic:deliver            # replays and verifies, pushes nothing
PUSH=1 task pic:deliver     # the same, then pushes
```

The output names every replay (`replay <github> -> <pic> <subject>`) and every
tag, then `verified N commits and M tags`. Exit 0 means delivered, verified,
or nothing to deliver; 1 means refused, and stderr says why; 2 is a usage
error. A dry run and the push that follows sign at different times, so
their SHAs may differ: only the pushed ones count.

## Refusals

| stderr | cause and fix |
|---|---|
| `committer email … is not a user id of key …` | the git identity and the key disagree; deliver with the email the key names. |
| `pic/main … is neither a replay nor a commit of origin/main` | someone pushed to the PIC directly. Look at that commit before anything else. |
| `… the source history was rewritten` | GitHub's `main` no longer contains the last delivered commit. |
| `source commit … already ends with a GitHub-Commit line` | a GitHub message ends like a replay, so the next delivery could not tell them apart. |
| `tag … is on pic at …, its delivered commit is …` | the PIC holds that tag elsewhere; decide which one is right before deleting either. |
| `verification failed, nothing pushed` | the replay is wrong: a bug of the script, never something to push past. |

## State and limits

- The PIC history holds GitHub's own SHAs up to `50268816` (the first mirror
  push, 2026-12-24), and replays after it. Older commits keep the signatures
  they had on GitHub.
- A full-history rewrite, re-signing everything, is planned. The parent
  mapping already handles merges, but a mode that starts
  from the root and force-replaces the PIC branch does not exist yet.
- The tests are [`internal/picdeliver`](../internal/picdeliver/doc.go). They
  run the script, and one mutant of it per verification guard, against
  scratch repositories with a throwaway key.
