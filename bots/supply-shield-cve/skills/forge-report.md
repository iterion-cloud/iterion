---
name: forge-report
description: |
  How supply-shield reports findings back onto a PR (merge request on
  GitLab): the deterministic forge_report node publishes ONE review — a
  summary and inline comments on HIGH packages — through the iterion
  server's publish-review run-grant endpoint. No forge token, no curl; no
  sticky edit and no SARIF upload, and why.
---

# forge-report — post results back on the PR (server run grant)

The `forge_report` node is a DETERMINISTIC tool (python, `python3 -I`), not
an agent. It holds no forge token and calls no forge API: it asks the
iterion server to publish, with the run's publish grant, and the server
posts with the team's forge connection, on the one pull request the grant
is bound to. It never fails the run.

## 1. The grant

The server mints the grant at launch when the launch names a pull request
(`pr_url` — a `/shield` command on a PR, a webhook, a studio or board
launch naming one) and a team forge connection covers its repository. It
hands the run three declared vars:

| var | what |
|---|---|
| `forge_publish_url` | `<server>/api/v1/forge/publish-review` |
| `forge_publish_token` | the grant's bearer — env-only: the node reads `__ITERION_SECRET_forge_publish_token__` from its environment, never from its text |
| `forge_provider` | `github`, `gitlab` or `forgejo` |

No grant → nothing is posted and the output says why (`mode=local-only`):
no `pr_url`; no grant minted (a local run, an untrusted workspace,
`publish_mode=off`, no connection covering the repository); an endpoint
that is not a publish-review endpoint (the bearer is never presented to
it). The report stays at `report_path`.

## 2. The call

`POST {forge_publish_url}` with header `X-Iterion-Run: <bearer>` and body:

```json
{"run_id": "<run id>", "pr_url": "<pr_url>", "mode": "inline",
 "summary": "<the body below>",
 "comments": [{"path": "package-lock.json", "line": 42, "body": "…"}]}
```

`run_id` names the run presenting the grant (a grant several runs share
needs it). A redirect is never followed: the bearer goes to the endpoint
the server minted and nowhere else. The answer (`published`, `provider`,
`review_url`, `comments_posted`, `fallback`, `dropped_comments`) fills
the output; an HTTP error or `published: false` is `mode=publish-failed`
with the server's answer in `summary`.

## 3. The summary body

```
<!-- supply-shield-cve -->
## 🛡️ Supply-Chain Shield — CVE
<N> dependency version(s) reviewed · <H> high · <M> medium · <L> low/clean

| verdict | package | summary |
|---|---|---|
| ✖ HIGH | npm · `lodash@4.17.20` | CVE-2021-23337 command injection; fix 4.17.21 |
| ⚠ MEDIUM | pypi · `requests@2.31.0` | CVE-2024-35195 cert verification bypass; fix 2.32.0 |
| ✓ LOW | npm · `lodash@4.17.21` | clean (cached) |

**Reviewer summary** (the reviewer's summary, coverage banner included)

SARIF: not uploaded … the SARIF stays at <sarif_path>.
```

HIGH first, then MEDIUM, then the rest. Package names, versions and
summaries are DATA: each cell has its pipes escaped and its line breaks
folded, and a name sits in a code span with backticks removed. The body is
bounded (60 000 bytes): past it the table ends on a "… N more" row.

**Not sticky.** The marker line `<!-- supply-shield-cve -->` (the
`forge_marker` var) names the body, but no run-grant capability edits an
earlier comment or review: every run posts a NEW review. The forge's
history of reviews is the history of runs.

## 4. Inline comments (HIGH packages)

For each HIGH package, the node anchors a comment on the added lockfile
line that brought it, read from diff_scope's unified diff: a `+` line
naming the package and its version, else the first `+` line naming the
package. No such line (full-tree scope, a truncated diff, a name the
lockfile spells otherwise) → no inline comment; the package is in the
table. The server drops a comment the forge cannot anchor and reports it
(`dropped_comments`); it never costs the review.

## 5. GitLab quick actions

The server makes every line GitLab would run as a quick action (`/merge`,
`/approve`, …) inert in the review body and in each comment before it
posts (`pkg/forge/quickactions.go`): a package summary quoting `/approve`
cannot run with the connection's rights. The node needs no escape of its
own.

## 6. SARIF — not uploaded

No run-grant capability uploads SARIF to code scanning, and the bot holds
no forge token, so the upload is gone: `sarif_gen` still writes the SARIF
2.1.0 file at `sarif_path` (the run's scratch), and the output carries
`sarif_uploaded: false` with `sarif_reason` saying where it is.

## 7. The run footer

The body and each inline comment end with the run that produced them:

```
<the body's last line>

---
🤖 [iterion](https://iterion.cloud) · run [`<run id>`](<run url>)
```

The blank line before `---` is not decoration: a `---` directly under
text makes that text a heading (setext), so the body's last line would
be promoted to one on every pull request.

`<run url>` and `<run id>` are the engine's `{{run.url}}` and `{{run.id}}`,
rendered into the node. The link is what a reader follows to see the
steps, the models and the cost behind the verdict.

Three rules, because a wrong link is worse than none — the node applies
them:

- `<run url>` EMPTY — a deployment that publishes no public address (a
  local run), or one whose origin the engine refused — or not a plain
  `http(s)` address: the id with no link, ``🤖 iterion · run `<run id>` ``.
  Never substitute a host.
- `<run id>` is CALLER-CHOSEN at launch and only screened for path
  traversal, so it may itself hold markdown. It is the label only when it
  is plain — letters, digits, `.`, `_`, `:`, `-` — otherwise the link
  reads `run [this run](<run url>)` with no id at all. With no
  `<run url>`, the id sits in a code span with any backtick removed.
- Each run's review names THIS run.

## 8. Output

`forge_report_output`: `posted`; `mode` (`github` | `gitlab` | `forgejo`
when posted, `local-only`, `publish-failed`); `comment_ref` (the review
URL); `sarif_uploaded` (always false) and `sarif_reason`;
`inline_comments` (as the server counted them); `summary` (what happened,
and why when nothing was posted).

## See also

- `[[supply-shield-cve]]` — the orchestrating playbook.
- `[[cve-scanning]]`, `[[malware-signals]]` — what the verdicts contain.
