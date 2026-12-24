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
history beneath it. Any other commit pushed to the PIC is refused, even one
that copies a replay exactly but is not signed by an accepted key.

The clone also records the last tip it delivered, under
`refs/pic-delivery/pic/main`, after each push (never after a dry run). Two
PIC tips are refused against that record. One that does not descend from it:
someone moved the branch back, and the next run would replay those commits a
second time. And a commit of GitHub's `main` pushed after it: its commits
would stay unsigned for good. Without a record (a fresh clone), the tip is
trusted on its own checks and the script warns.

`--accept-tip <sha>` pins one PIC tip the operator has inspected. It lifts
those two record refusals, and it forgives a signature whose accepted key has
since expired or been revoked. Nothing else: the tip must still carry a valid
signature by an accepted key, and every other check runs. A forged tip, or
one signed by a key nobody accepted, stays refused, pinned or not. The script
warns about each thing the pin overrode.

A source tag on a delivered commit that the PIC lacks is recreated on the
PIC's counterpart, including a tag on a first-mirror commit. An annotated tag keeps its message,
cut before its own signature the way git cuts it (at the last signature
block), and becomes a tag signed by the operator. A message that does not
end with a newline (the GitHub API stores them so) gains one: a signature
must start a line for git to find it. A message that holds a `-----BEGIN`
block is delivered with a warning, since GitLab cuts the signature at the
first such block and may show that tag unverified. A lightweight tag stays
lightweight. A tag that cannot be placed is reported as a warning and left
alone. That covers four cases: the PIC already holds it on another commit,
it tags another tag, it is not a tag object, or its commit was delivered by
an earlier run. The one tag that does stop the commits is a tag the PIC
refuses on push (a protected-tag rule), because the push is atomic:
`--no-tags` delivers the commits without any tag. The tags of that run's
commits are then lost for good, since a later run never recreates a tag on a
commit an earlier run delivered.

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

Git runs with replace refs ignored and in the C locale, and every check
runs the signing program the script resolved. A repository with grafts, a
shallow one, a SHA-256 one, and a `pic` remote set as a mirror are refused.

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
   The script ignores case for ASCII letters only.
4. **The key type.** OpenPGP only (`gpg.format` unset or `openpgp`). Every
   key able to sign must be RSA ≥ 3072 or ECDSA P-384/P-521, the delivery
   key and every `--accept-key` alike: the script refuses an Ed25519 or a
   smaller key unless `--allow-weak-key` is passed
   ([pq-crypto](../.agents/skills/pq-crypto/SKILL.md)).
5. **After a key rotation**, the PIC's tip is signed by the previous key.
   While that key is neither expired nor revoked, pass it with
   `--accept-key <previous fingerprint>`. Once it is, its signature no longer
   verifies now: inspect the tip, then add `--accept-tip <its sha>`. If the
   expired one was only a signing subkey of your current key, the pin alone
   does. Inspecting means: `git verify-commit --raw <sha>` shows `EXPKEYSIG`
   or `REVKEYSIG` and then `VALIDSIG` with the previous key's fingerprint.
   An `ERRSIG`, a `BADSIG` or no `VALIDSIG` is a forgery: never pin it. Pass
   the options on each run until a delivery has pushed a new tip.
6. **The delivery record**, once per clone, before its first delivery:
   `git update-ref refs/pic-delivery/pic/main 50268816243bde9fa0f7f8e179503e39bd96e765 ""`
   (the first mirror push; the empty value refuses to overwrite a record
   already there), so that even the first run refuses a tip moved back.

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
| `pic/main … claims to replay … but is not a verified replay` | the PIC's tip carries a `GitHub-Commit:` line but fails a check. `signed by …, not by …` or `0 valid signatures`: a forgery, or a previous key you have not accepted (`--accept-key`). `the signature does not verify now (expired or revoked key)`: step 5. Any other line: a forgery; never pin it. |
| `pic/main … does not descend from the last delivery recorded here` | the PIC branch was moved back or rewritten since this clone's last push. Inspect it; `--accept-tip <sha>` if it is right. |
| `pic/main … is a commit of origin/main pushed after the last delivery recorded here` | someone pushed GitHub's commits to the PIC directly. Inspect it; `--accept-tip <sha>` delivers on top of it, leaving those commits unsigned. |
| `--accept-tip … is not pic/main …` | the pin names another commit than the PIC's tip: the branch moved since you inspected it. |
| `--accept-key … signs with …` | the accepted key is weak; `--allow-weak-key` if you mean it. |
| `… the source history was rewritten` | GitHub's `main` no longer contains the last delivered commit. |
| `parent … is neither delivered by this run nor on pic/main as is` | a merge whose branch starts at a commit an earlier run delivered; not supported. |
| `source commit … holds a NUL byte` / `declares a non-UTF-8 encoding` | a message the replay cannot copy exactly. |
| `shallow repository` / `… rewrites parents` / `a SHA-256 repository` | deliver from a full SHA-1 clone without grafts. |
| `remote.pic.mirror is set` | unset it: a mirror push cannot take the delivery's refspecs. |
| `ls-remote --tags … failed` | a forge did not answer when the tags were listed: run again, so that no tag is lost. |
| `push to pic refused: nothing was delivered` | the PIC branch moved during the run, or a tag appeared there: run again. If the PIC refuses one of the tags (a protected-tag rule), allow it for your account, or deliver with `--no-tags`. |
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
