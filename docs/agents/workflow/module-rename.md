# Module path: `github.com/iterion-cloud/iterion`

The repository lives at `github.com/iterion-cloud/iterion`. The Go module and every reference to
the repository path follow it.

The rename landed as two commits:

- **R1** is the scripted rewrite, reproducible byte for byte. `scripts/org-move/rename-module.sh`
  rewrites every tracked text file except `vendor/` and `CHANGELOG.md`, then re-sorts the Go import
  blocks with `gofmt`.
- **R2** holds the edits the script cannot make: a URL pattern built in pieces, tests that model an
  organisation, hash-pinned goldens, documentation rows.

## The script

- **The path must stand alone.** It is replaced only when no name character follows it, so a
  companion repository such as `github.com/SocialGouv/iterion-veille` keeps its own name.
- **Other spellings are covered too.** It renames the path in any case, after `/` or `:` (an SSH
  remote), and in regular-expression spellings (`github\.com`); escaping is kept.
- **A line can keep the old path.** A line that names it on purpose, such as a migration note saying
  where the module came from, carries the marker `rename-module:keep`. In Markdown, write it as
  `<!-- rename-module:keep -->` at the end of the line. Without the marker, the next run rewrites the
  line, and every rebase step runs the script.
- **Running it twice is safe.** On a renamed tree it prints `nothing to rename`.
- **Its exit code says what happened.**
  - `0`: no unmarked line names the old path any more.
  - `1`: some still does; the files are listed.
  - `2`: git itself failed.

## Rebasing a branch that predates the rename

Rebase in three steps.

1. Rebase onto `R1`'s parent, the usual way:

   ```sh
   git rebase R1^
   ```

2. Replay the branch over `R1`, re-running the script after each commit:

   ```sh
   git rebase -X theirs --empty=drop --onto R1 R1^ \
     --exec 'scripts/org-move/rename-module.sh && git commit -a --amend --no-edit --allow-empty'
   ```

   `-X theirs` is safe here, and only here. Between `R1^` and `R1`, `main`'s only change is the
   script's output. Where both sides touched the same lines, the branch's version wins, and the
   `--exec` step renames it again.

3. Rebase onto `R2` the usual way, without `-X`:

   ```sh
   git rebase R2
   ```

   `R2`'s edits are not reproducible by the script. A branch that touches the same lines stops on a
   conflict here, instead of silently keeping the old text. Resolve the conflict by hand.

A conflict in step 1 or 3, or a modify/delete conflict in step 2, stops the rebase:

1. resolve it;
2. stage the result with `git add` or `git rm`;
3. run `git rebase --continue`.

In step 2 the `--exec` line re-runs the script after the commit.

### Stacked branches

Run the three steps on each branch of a stack, lowest first. Then put each upper branch back on its
renamed parent with a plain `git rebase <renamed-lower>`, which drops the parent's commits by
patch id.

Never combine `-X theirs` with `--onto <renamed-lower> <old-lower>`. In that range `main`'s change
is not only the rename, so `-X theirs` silently reverts it.

### Checking the result

```sh
scripts/org-move/rename-module.sh   # must print "nothing to rename" and exit 0
go vet ./...                        # compiles the tests too: a merge can bring back a dropped import
```

Commits are re-signed by your usual git configuration (`commit.gpgsign`). Push the branch with
`git push --force-with-lease --force-if-includes`.
