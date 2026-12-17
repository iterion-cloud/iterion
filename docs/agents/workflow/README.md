# Workflow — how work reaches `main`

| Leaf | Read it when |
|---|---|
| [worktrees.md](worktrees.md) | Before changing a file from an interactive session: the worktree default, the in-a-worktree test, the store commands, the git traps. |
| [review-and-merge.md](review-and-merge.md) | Opening, merging or unblocking a PR: the three review doors, auto-merge, Revi gate, parked gate. |
| [push-to-main.md](push-to-main.md) | Preparing a fresh worktree and landing an operator train: peer notice, full local gate, review, trailers and CI witnesses. |
| [adversarial-review-loop.md](adversarial-review-loop.md) | Before any push: why the round is required, budget, who pays, trailers. |
| [billy.md](billy.md) | The paused fixer lane, and its re-arm procedure. |
| [release.md](release.md) | Symbolic `next` floors, C168, mirrors, refused cuts, the changelog pipeline. |
| [release-binaries.md](release-binaries.md) | Changing release.yml's CLI jobs, their recipes or guards, or reading a failed comparison: the job order, each toolchain's channel, which test pins what. |
| [release-images.md](release-images.md) | Changing how a multi-arch image is signed or tagged, or verifying one: candidate index, `_sign-image.yml`, promotion, the qualification, which test pins what. |
| [sigstore-qualification.md](sigstore-qualification.md) | Moving a signature to another algorithm or cosign version: the S1a dispatch. |
| [release-line.md](release-line.md) | Shipping a hotfix while main is held for a major: the `release/vN` line, its creation, the double-landing rule. |
| [dogfood.md](dogfood.md) | Launching a catalog bot against this repo for real. |
| [module-rename.md](module-rename.md) | Rebasing a branch cut before the module moved to `github.com/iterion-cloud/iterion`: the script and the three-step recipe. |
| [debt-balance.md](debt-balance.md) | A finding outside the PR, a follow-up ticket, closing a chantier: triage at discovery, `debt:caused` / `debt:revealed`, the closure balance. |

Board mechanics live in [../../board-epics.md](../../board-epics.md); the
work-tracking contract is the root [AGENTS.md](../../../AGENTS.md).

After a change that affects generated artifacts, STAGE your doc additions and deletions first — the generators read the index (`git ls-files`), so an unstaged page is invisible to them — then run `task gen`, then commit the artifacts; `task gen:check` checks freshness. A doc edit needs no reading-golden re-pin: it pins by content, and the release cut re-pins it (`cmd/corpus-reading --cut`).
