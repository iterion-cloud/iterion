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
three forms:

- **the exact commit this clone recorded** as its last delivery (below),
  trusted by its identity: its signature is not read again, so a key that
  has expired since never blocks the clone that delivered with it;
- **a commit of GitHub's `main` itself**, like the first mirror;
- **a replay** that passes the checks below and carries a signature that
  verifies now (gpg reports it `GOODSIG` and git exits 0; git 2.55's exit
  code alone is 0 even on an expired key's signature), over a digest other
  than MD5, SHA-1, RIPEMD-160 and SHA-224, by the delivery key or by a key passed with `--accept-key`.

No signature is ever forgiven, pinned or not: one whose key has expired or
been revoked counts as no signature. A signature covers the hashes of the
parents, so a trusted tip vouches for the whole PIC history beneath it. Any
other commit pushed to the PIC is refused, even one that copies a replay
exactly but is not signed so.

The clone also records the last tip it delivered, in its own config
(`pic-delivery.pic/main.tip`), after each `--push` run: a push, or a run with
nothing to deliver; never after a dry run. No fetch, refspec or tag can write
or shadow a config key, as they could a ref. Two
PIC tips are refused against that record. One that does not descend from it:
someone moved the branch back, and the next run would replay those commits a
second time. And a commit of GitHub's `main` pushed after it: its commits
would stay unsigned for good. Without a record (a fresh clone), the tip is
trusted on its own checks and the script warns.

`--accept-tip <sha>` pins one PIC tip the operator has inspected. It lifts
those two record refusals for that exact tip, and nothing else: the tip must
still be one of the three forms above. The script warns about each refusal
the pin lifted.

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

Git runs with replace refs ignored and in the C locale, and every OpenPGP
check runs the signing program the script resolved, with no minimum trust
level (the accepted fingerprints decide, not the keyring's ownertrust); a signature in another
format yields no OpenPGP signature, and is refused as such. Replays and tags
are signed over SHA-512 whatever `gpg.conf` says, by the key or the subkey
`user.signingkey` names (an exact `<subkey>!` included). A repository with grafts, a
shallow one, a SHA-256 one, and a `pic` remote set as a push mirror
(`remote.pic.mirror`) are refused.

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
5. **After a key rotation.** The clone that delivered last trusts its own
   record, whatever happened to the key since: nothing to do. Another clone
   reads the PIC's tip by its signature. While the previous key is neither
   expired nor revoked, pass it there with `--accept-key <previous
   fingerprint>`. Once it is, no option makes that signature count: record
   the tip in that clone instead, after inspecting it, with the exact sha
   you inspected, the one the refusal names:
   `git config --local --replace-all pic-delivery.pic/main.tip <sha>`
   (unlike step 6's seed, this replaces an older record). Never take it from
   `git rev-parse pic/main`: a tag of that name would shadow the branch.
   Recording a tip vouches for all the history beneath it, so inspecting
   means four things. `git verify-commit --raw <sha>` shows `VALIDSIG` with
   the previous key's fingerprint and `EXPKEYSIG` (an expiry), and no
   `REVKEYSIG` or `KEYREVOKED` (a revocation: ask why before trusting
   anything it signed). The commit's tree is GitHub's: `git diff <sha> <its
   GitHub-Commit sha>` prints nothing. And nothing unexpected lies beneath
   it: every commit between the last tip you trust and this one
   (`git rev-list --parents <trusted>..<sha>`) carries the tree and the
   author line of the GitHub commit its last line names, that GitHub commit
   is on GitHub's main (`git merge-base --is-ancestor <named sha>
   refs/remotes/origin/main`: the full ref name, since a tag called
   `origin/main` would shadow it), and each of its parents is in that range
   or a commit you already trust, a merge's second parent included.
6. **The delivery record**, once per clone, before its first delivery:
   `git config --local --get pic-delivery.pic/main.tip || git config --local pic-delivery.pic/main.tip <sha>`,
   which leaves a record already there untouched. `<sha>` is
   `50268816243bde9fa0f7f8e179503e39bd96e765` (the first mirror push) until
   a delivery has happened; after that, the PIC's tip once inspected
   (step 5). Seeding a later clone with the first mirror push would let a
   tip moved back to an earlier delivery pass, and no seed can catch a
   rewind made before it.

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
| `pic/main … claims to replay … but is not a verified replay` | the PIC's tip carries a `GitHub-Commit:` line but fails a check. `signed by …, not by …`: a key you have not accepted; if it is a previous key of yours, `--accept-key` (step 5), otherwise a forgery. `0 valid signatures`: unsigned, signed in another format, or by a key missing from your keyring; import the previous key if it is yours, otherwise a forgery. `the signature does not verify now (gpg: …)`: the gpg status words say why: `EXPKEYSIG` or `KEYEXPIRED` an expiry, `REVKEYSIG` or `KEYREVOKED` a revocation (step 5); anything else, a forgery. `weak digest`: signed over SHA-1, RIPEMD-160 or SHA-224; a forgery unless you know who signed it so. Then record that exact tip after inspecting it, with step 5's `git config --local --replace-all pic-delivery.pic/main.tip <sha>`: it is trusted by its identity from then on, never by that signature. Any other line: a forgery. |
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
| `reading pic-delivery.pic/main.tip failed`, `… holds N values`, `… is not a full commit sha`, `… which this repository lacks` | the record is unreadable, doubled, not a sha, or names a commit this clone has not fetched. Fetch, or set the one sha you trust: `git config --local --replace-all pic-delivery.pic/main.tip <sha>`. |
| `pushed, but recording … failed: record it by hand` | the delivery went out: `git config --local --replace-all pic-delivery.pic/main.tip <the sha it names>`. |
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
