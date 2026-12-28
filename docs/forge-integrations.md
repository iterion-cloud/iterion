# Forge integrations (connect a repo, auto-provision)

**Audience.** Org admins who want to wire a GitLab/GitHub/Forgejo repo to a
bot (e.g. Revi on merge-request open) without the manual
PAT→secret→binding→webhook→forge-hook chain.

This is the **outbound** complement of [inbound webhooks](webhooks.md):
inbound (`pkg/webhooks`) authenticates deliveries the forge sends *to*
iterion; forge integrations (`pkg/forge`) hold the admin credential that
lets iterion call *out* to the forge to register that delivery — and the
bot-secret binding — in one action.

Diagram: [Flow — connect a forge, enable a bot on a repository](diagrams/flow-forge-connect-enable-bot.md)

## What it does

In the studio a bot is added to repositories from the bot itself: its page
(`/bots/<name>`) carries the setup checklist, whose **Add to repo** opens
the add-to-repo drawer — pick repositories, set each one's cron, merge gate
and issue labels, review the dry run, Enable. A repository page's **Add
bots** opens the same drawer with the repository fixed. A team with no forge
yet is sent to **Connect GitHub/GitLab…** (`/integrations/connect`), which
comes back to the drawer with the new repository selected. The old
`/integrations/bind?bot=…&repo=…` links redirect to these flows.

The forge account itself is plumbing, under **Integrations → Repositories**
(`/integrations`):

1. **Connect a forge** once — OAuth (when an OAuth app is configured) or
   paste a personal access token (the fallback, and the only path for
   self-hosted instances with no registrable OAuth app). **On GitHub only
   the GitHub App mode is accepted**: a GitHub PAT or OAuth connection is
   refused (see [GitHub: only App connections serve runs](#github-only-app-connections-serve-runs)). iterion validates
   the token (`GET /user`), reads the identity, vets the token (see
   [What a pasted token must be](#what-a-pasted-token-must-be)), and stores
   the credential **sealed**. On **GitLab**, the OAuth path offers *Post as a dedicated
   project bot* (on by default): the OAuth grant stays the admin credential,
   and every repository enabled afterwards gets its own bot — see
   [GitLab: OAuth as the bootstrap, a project bot per repository](#gitlab-oauth-as-the-bootstrap-a-project-bot-per-repository).
2. **Enable a repo** — pick a repo the credential can administer, check the
   forge-capable bots (each shows the events it subscribes to + its manifest
   rationale), pick the **`Merge gate`** posture when one of them gates
   merges (`Gate merges`, the default, or `Advisory only` — the
   `gate_enabled` pin of
   [merge-gate.md](merge-gate.md#disabling-the-gate-per-repo--first-review-only-re-review-on-demand))
   — offered only for a repo not yet enabled on this connection; an enabled
   repo changes it on the repo page — optionally name the issue labels that
   start the bots (**`Start only on these issue labels`**) and click Enable.
   An empty list or a bare `*` admits any label the bot reacts to. You can
   paste labels separated by commas, tabs or line breaks. Removing all chips
   clears a stored filter. Once the saved list is known, restoring it in
   the editor leaves the filter out of the request so a concurrent change
   survives. The preview says
   `Will deliver to:` and the hook URL about to be registered; the
   connection's **`Webhook delivery`** row above it pins another base for a
   forge that cannot reach this deployment's public URL
   ([webhooks.md](webhooks.md#when-a-forge-cannot-reach-the-deployments-public-url)).
   In one server action iterion:
   - derives a team-scoped **managed `forge_token`** secret from the
     connection (created once per connection);
   - creates (or extends) the iterion **webhook config** for that repo, with
     an immutable `iwh_` secret per webhook identity, the events the bots need,
     and a per-webhook `SecretOverrides` pin to the managed token;
   - calls the forge API to **create the webhook** on the repo pointing at
     iterion's inbound URL with that `iwh_` secret;
   - records a **`RepoIntegration`** join row.

Disable retires the integration, deletes the forge hook and schedules, and
retains verification tombstones. The connection-level managed secret survives
until disconnect. Re-enable reserves a fresh webhook identity after cleanup.

Both halves drawn from the code — the GitHub App connect, then the enable's
fixed write order; the step table, the guards that refuse and the collections
written live on [the flow page](diagrams/flow-forge-connect-enable-bot.md).

```mermaid
sequenceDiagram
    participant U as team admin
    participant ST as studio
    participant S as server
    participant G as GitHub
    participant DB as store

    U->>ST: create a GitHub App
    ST->>S: POST /forge/oauth-apps/github-manifest
    S->>DB: put forgePending, one-time, 10 min TTL
    S-->>ST: post_url, manifest, agent-binding cookie
    ST->>G: POST settings/apps/new, from the operator browser
    G->>S: GET /api/forge/github/app-manifest/callback with code and state
    S->>S: take the state once, constant-time cookie compare
    S->>G: ConvertManifest with the code
    G-->>S: app id, slug, client creds, private key issued once
    S->>DB: forge_oauth_apps create, secret and key sealed
    U->>S: POST /forge/connections with mode app
    S->>DB: put forgePending pinning the oauth app id
    S-->>U: install_url for the App slug
    U->>G: install the App on the chosen repositories
    G->>S: GET /api/forge/github/app/callback with installation_id and state
    S->>S: take the state once, cookie compare, team from the state
    S->>G: VerifyInstallationOwnership, shared platform App only
    S->>G: InstallationInfo, what the owner approved
    S->>G: MintInstallationToken, runtime or watch-only permissions
    S->>DB: forge_connections create, token sealed, purpose stamped, active
    S->>DB: audit_events forge.connection.created
    S-->>U: 302 back to the wizard with the connection id
```

```mermaid
sequenceDiagram
    participant U as team admin
    participant S as server
    participant O as orchestrator
    participant DB as store
    participant G as forge
    participant OA as org admin

    U->>S: GET /forge/repo-bots/preview with connection and bots
    S-->>U: events, scopes, secret names, commands, conflicts, no writes
    U->>S: POST /forge/repo-bots with connection, repo, bot ids, options
    S->>DB: read the team and its parent org
    alt the org requires provision approval
        S->>DB: forge_provision_approvals create, request verbatim
        S->>DB: audit_events approval_requested, team and org trails
        S-->>U: 202 pending_approval, nothing exists forge-side
        OA->>S: POST /orgs/{id}/provision-approvals/{id}/approve
        S->>S: derivation chokepoint, the approver's live session (a PAT is 403)
        S->>DB: staleness checks on integration, bot set, repo, connection
    end
    S->>O: Provision the request
    O->>DB: connection, integration by tenant and connection and repo, previous config
    O->>DB: generic_secrets create, admin token re-sealed, egress hosts pinned
    O->>DB: forge_connections stamp managed_secret_id
    O->>DB: bot_secret_bindings upsert, one per enabled bot
    O->>O: command map and bot rules
    O->>DB: reserve versioned integration and immutable sealed webhook identity
    O->>DB: webhook_configs create or update, the enforcement half
    O->>G: upsert the repo hook with inbound URL, secret, native events
    O->>DB: repo_integrations CAS activates the webhook and records settings
    O->>G: re-mint the github_app token for the provisioned repo set
    O->>DB: scheduled_bots replaced for the integration
    O-->>S: ProvisionResult with integration, webhook, hook, created
    S->>DB: audit_events forge.integration.provisioned
    S-->>U: ProvisionResult
```

## What a bot declares (`forge:` in its manifest)

A bot opts into auto-provisioning with a `forge:` block in its
`manifest.yaml` — advisory, discovery-time metadata (like `dispatch_vars`),
read by the orchestrator, not the runtime:

```yaml
forge:
  events: [pull_request, pull_request_comment]  # normalized; mapped per provider
  token_scopes:
    pull_requests: write
    repository: read
  secret: forge_token            # the pin name: forge_token, gitlab_token or github_token (any other is refused at load); main.bot declares no secret for it
  webhook:
    launch_vars: { pr_review_mode: summary }
    min_replier_role: developer
    author_allowlist: [dependabot[bot], "*dependabot[bot]"]  # react only to these authors
    author_scope: exclusive   # ...and keep them off every other co-enabled bot
  rationale: |
    Shown in the enable dialog so the operator sees why each scope is asked.
```

Normalized event vocabulary (mapped to the forge's native names by
[pkg/forge/event_map.go](../pkg/forge/event_map.go)):

| normalized | GitLab | GitHub | Forgejo |
|---|---|---|---|
| `pull_request` | `merge_request` | `pull_request` | `pull_request` |
| `pull_request_comment` | `note` | `issue_comment` | `issue_comment` |
| `issue_labeled` | `issues` | `issues` | `issues` **and** `issue_label` |

(GitLab's native names `merge_request` / `note` are translated a second
time — to the boolean request-body fields `merge_requests_events` /
`note_events` — inside the GitLab admin client when the hook is created.)

**Forgejo and Gitea split an issue's life over two subscriptions.** `issues`
carries the issue's opening, its edits and its closes; every label change is
delivered only to a hook that also subscribes `issue_label` (both arrive with the header value
`issues`). A `label_updated` delivery carries the issue's whole resulting
label set and names neither the label it added nor an id its replay keeps, so
iterion diffs it against the label set it remembers for that issue —
[the label memory](webhooks.md#label-memory). Three
consequences for an operator:

- a **hand-created** Forgejo/Gitea webhook must tick *Issue label* beside
  *Issues* for the label trigger; the zero-touch opening needs *Issues* alone;
- an integration **provisioned before** the `issue_label` subscription keeps
  its hook's event list until its next provision that changes the bot set —
  a no-op re-provision reconciles nothing on the forge;
- the first label change iterion ever sees for an issue launches nothing:
  it cannot tell which label that change added. The delivery's row says so
  and what to do — remove and re-apply the label.

Unknown events / scope keys / levels fail manifest parsing
([pkg/bundle/manifest.go:validateForgeRequirements](../pkg/bundle/manifest.go)).

The scope keys are `pull_requests`, `repository`, `issues`, `webhooks`,
`statuses`, `approvals`, `merge`, `reviewers`, `actions`,
`security_alerts` and `security_alerts_org`, each at `read`, `write` or
`admin`. Most are informational — they size the requested OAuth scope and are
shown in the enable dialog. Eight mint a **capability into the run's publish grant** — read from the
manifest of the bundle the launch runs, so a team bundle shadowing a catalogue
slug without declaring them holds none — and a bot that does not declare one
never holds it:

| scope | grant capability | what it lets the run ask the server to do |
|---|---|---|
| `approvals` | `approve` | approve the merge request ([merge gate](merge-gate.md)) |
| `merge` | `merge` | arm merge-when-pipeline-succeeds, with the verdict's `merge_method` as named: `merge` (the default when absent), `squash` or `rebase`; any other value refuses the publish (400). GitHub arms all three; GitLab arms `merge` (squash off) or `squash` and refuses `rebase` in band (`merge_error`): its project merge method, not an arming, decides how commits land |
| `reviewers` | `reviewers` | request reviewers on escalation |
| `actions` | `dispatch_workflow` | dispatch one workflow of the grant's repository (`POST /api/v1/forge/dispatch-workflow`) |
| `security_alerts` at `read` | `security_alerts_read` | read the grant repository's code-scanning and Dependabot alerts and its scanning analyses (`POST /api/v1/forge/security-alerts`) |
| `security_alerts` at `write` | `security_alerts_read` + `security_alerts_dismiss` | also dismiss an alert, under the server's policy and the schedule row's `security_alerts_mode` pin (`POST /api/v1/forge/dismiss-alerts`) |
| `security_alerts_org` at `read` | `security_alerts_org_read` | read the Dependabot alerts of a GitHub organization the team's security-read App connection is installed on (`POST /api/v1/forge/security-alerts`, kind `org_alerts`) |
| `review_bots: [<slug>…]` (not a scope: a list beside `token_scopes`) | `review_launch` | launch a listed bot on a pull request the run opened (`POST /api/v1/forge/launch-review`, [forge-review-launch.md](forge-review-launch.md)) |
| `issues` at `read` or above | `issues_read` | read issues of the grant's repository by number, bounded, and on a pull-request grant the issues its pull request closes (`POST /api/v1/forge/read-issues`) |
| `pull_requests` at `read` or above, pull-request launch | `pr_thread_read` | read the discussion of the grant's pull request, bounded (`POST /api/v1/forge/pr-thread`) |
| `pull_requests` and `statuses` at `read` or above, pull-request launch | `gate_history_read` | read the gate history of the grant's pull request: the connection's identity, the reviews with their edit record, a commit's statuses with their authors and this server's record of which bot published each, the head's check rollup — whole or refused (`POST /api/v1/forge/gate-history`, GitHub) |
| `issues` at `write` | `issue_comment` | comment on an issue or pull request of the grant's repository; on a pull-request launch, on its pull request only (`POST /api/v1/forge/issue-comment`) |
| `issues` at `write`, launch bound to no pull request | `issue_upsert` | create or update the bot's own issue, found by the marker the server writes into it (`POST /api/v1/forge/issue-upsert`) |
| `pull_requests` at `write`, pull-request launch | `pr_thread_reply` | reply in the discussion of the grant's pull request: inside a review thread, or on its conversation (`POST /api/v1/forge/pr-thread-reply`) |
| `pull_requests` and `repository` at `write`, launch bound to no pull request | `pull_open` | open a pull request from a branch the run pushed onto the default branch, or answer the open one of that branch (`POST /api/v1/forge/pull-open`) |
| `merge` at `write`, pull-request launch | `merge_now`, `merge_enqueue`, `merge_dequeue`, `merge_disarm` | merge the grant's pull request now, put it in or take it out of its base's merge queue (a GitLab merge train), take its auto-merge down (`POST /api/v1/forge/merge-now`, `merge-enqueue`, `merge-dequeue`, `merge-disarm`) |

(`statuses` is what makes a bot a required check; alone it mints no capability.)

`push: none|branches|pr_head|state_ref` (beside `token_scopes`, absent =
`none`) is what a run of the bot may push to its repository through the
runner's git gateway; anything but `none` requires `repository: write`. The
server decides each run's allowance at the launch chokepoint
(`pkg/server/git_push_allowance.go`), stores it on the run (write-once) and
seals it beside the clone credential; every resume re-seals the stored value.
An untrusted run pushes nothing; `branches` is any branch but the default one
and `iterion/state/*`, `iterion/run-*`; `pr_head` is the head branch of the
same-repository pull request the verified webhook payload names (never a
launch var — on every other lane it is `none`); `state_ref` is
`refs/heads/iterion/state/<bot-slug>`, from the launched bot id, never a
`state_branch` var. The catalog's declarations are pinned by
`bots/forge_push_catalog_test.go`.
The runner builds the gateway (`pkg/gitgateway`) per claim from the sealed
allowance, the clone credential (its token re-read on every request, fed by the
credential's mid-run refresh) and the run's repository URL
(`pkg/runner/git_gateway.go`); the sandbox of a trusted run binds its listener
before the container starts and points the container's git at it through
`GIT_CONFIG_*` (`url.<gateway>/r/0.git.insteadOf=<repo URL>`, a per-run bearer
as `http.<gateway>/.extraHeader`, the gateway host in `NO_PROXY` —
`pkg/runtime/sandbox_git_gateway.go`). An untrusted run, a run on the host and
a noop driver get none of it. The gateway is the container's only way to the
forge with the run's rights: the clone keeps no credential (no store, no
`credential.helper`), and the runner's own git — the clone, the bank, the LFS
upload, the workspace checkpoint, pushed from the host clone — presents the
token through its environment. A subbot child pushes through its parent's
gateway and is refused adoption when its own allowance is wider. The upstream
waits `ITERION_GIT_GATEWAY_RESPONSE_TIMEOUT` (default `10m`) for the forge's
answer to one request; `ITERION_GIT_GATEWAY_MAX_PACK` bounds one push (2 GiB).
Both are the operator's: a stored bot variable may not set them. git probes the
gateway before a push larger than `http.postBuffer` (1 MiB): the gateway
answers that lone flush packet itself, and judges the push that follows.

**The runner's git reads no git config file of its host.** The clone, the
fetches, the bank, the LFS upload, the workspace checkpoint, the gateway's
commands and the engine's own commands in a run's clone (under
`<work dir>/repos`) read no global or system git config file, the XDG config
included, and copy no template into the run's repository: those are files a
run executing on the runner host as the same user (the noop driver) can
write, and a filter or driver they define would run on the next run's
repository — the one its `.gitattributes` selects — with that run's token in
the environment. The network commands also take nothing from the runner
user's home (a fresh empty `HOME` per command): a `.netrc` there would hand
its credentials to whatever host a team names. What still applies: the
repository's own config, and the git config the runner's process environment
carries (`GIT_CONFIG_COUNT` with `GIT_CONFIG_KEY_n` / `GIT_CONFIG_VALUE_n`, an
operator's `insteadOf`), which a run cannot write. Trust a private forge's CA
with `GIT_SSL_CAINFO` in the runner's environment, not with `http.sslCAInfo`
in a config file. When `git-lfs` is on the runner's `PATH`, the runner hands
git the filters `git lfs install` would have written, so LFS paths are still
smudged and uploaded without a global config.

**After the run, the runner's forge-facing commands read no configuration of
the run's clone.** The bank push, its ref reads and its LFS upload, the
parked attempt ref and the workspace checkpoint run in a repository the
runner owns (`newForgeRepo`): a fresh temporary directory whose
`remote.origin.url` is the validated repository URL, whose object store is
the clone's (linked in) and whose `lfs.storage` is the clone's LFS store.
The clone's `.git/config`, `config.worktree`, include files, `.lfsconfig`
and hooks are never read by them: a remote, a proxy, a CA or a program the
run wrote there does not divert the token, and the push still lands on the
validated forge. The workspace preparation (clone, fetch, checkout, base ref,
restore) is the one step whose commands run in the clone itself: they run on
a clone the runner has just made, before the run starts.

**Per-run clone token (GitHub App connections).** When a repo-targeted run's
clone credential is a GitHub App connection's managed secret, the publisher
does not seal the connection-wide installation token as the run's
`CloneCredential`: the server mints the run its **own** installation token
(`pkg/server/run_clone_token.go`), with `repositories: [<the run's repo>]` and
exactly the permissions the run writes with — `contents: write,
metadata: read` when its sealed push allowance is `branches`, `pr_head` or
`state_ref`, or when the run is trusted and its bot writes the repository:
its manifest declares `forge.token_scopes.repository: write`, or its served
workflow declares `worktree: auto` itself (an unset field, which resolves to
the auto default, does not count). The runner banks the run's commits
host-side to `iterion/run-<id>` with this token. The flag is
`store.RunGitPush.RepositoryWrite`: the manifest half is decided at the
launch chokepoint, the workflow half by the run service on the workflow it
compiles for the publish (`runview.settleWorkflowRepositoryWrite`), never
from launch vars, and it is stored write-once with the push allowance (kept
on resume and fork). `contents: read, metadata: read` otherwise (a pure
reader such as review-pr). A catalog bot that commits in its workspace
without a `worktree: auto` declaration says so with
`forge.token_scopes.repository: write`; `bots/forge_repository_write_catalog_test.go`
holds the write/read split of every catalog bot; nothing else (a token GitHub
answers with more is revoked and the launch refused). The token never reaches
the agent: the git gateway bounds the agent's pushes by the allowance. A clone URL whose owner is not the
installation's account is refused. The token lives in a per-run record
(generic secret scoped `iterion:run-clone`, out of every team's secret list),
which is the `CloneCredential.Ref` the runner re-reads at claim and every five
minutes. The forge credential sweep (one elected replica, every 10 minutes)
re-mints it when less than 20 minutes remain while the run is live — queued,
running, held warm at a human gate, or failed with its message still queued
for redelivery — and never otherwise; a resume mints a new one and retires
the earlier record. Once the run is no longer live, the run-terminal event
and the sweep revoke it (`DELETE /installation/token`, idempotent) together
with the token the last refresh replaced, and delete the record, after a
30-minute grace that covers the runner's bank push after the final status
write; a record no run claims (a launch that failed after the mint) is
revoked after 15 minutes. A revocation the forge refuses keeps the record and
is retried by the next pass, logged. A failed mint refuses the launch — never
a fallback to the connection-wide token. Other connections (GitHub PAT/OAuth,
GitLab, Forgejo) keep sealing the stored value. The token reaches the run as
its clone credential only — never as a generic secret, never mounted: the
server resolves it itself and refuses a workflow that declares
`forge_token`, `gitlab_token` or `github_token`.

The three **run reads** (`issues_read`, `pr_thread_read`, `gate_history_read`)
are how a bot reads the forge: no run holds a forge token it could call the
API with.
Every repo-targeted launch of a bot declaring them is minted a grant: a
pull-request launch's grant is bound to its repository and its pull request
(`pull_number`); any other repo-targeted launch — an issue webhook, a board
card, a studio or API launch on a repository, a repo-bound schedule — is minted
a grant bound to its one repository and to no pull request, carrying
`issues_read` alone. The run also receives `forge_provider` (`github`,
`gitlab`, `forgejo`) and the endpoint vars `forge_read_issues_url`,
`forge_pr_thread_url`, `forge_gate_history_url` for the reads its grant
carries. Each call names its `run_id`; the server checks the run holds the
grant, is trusted, of the grant's tenant and still running, then reads with
the connection's live credential through the egress chokepoint — on a GitHub
App connection, a token minted for the one call, narrowed to the one
repository and the read permissions of its endpoint. Sizes are bounded
(`pkg/server/forge_run_reads.go`: 20 issues per call, 16 KiB per issue body,
200 comments and 256 KiB per thread, gate-history pages of 100 up to the
dependency guard's own bounds, 4 MiB per answer); a gate history past its bound
is refused `forge_read_incomplete`, never truncated. A provider without the
read answers `501 forge_read_unsupported` (Forgejo names no closing issues and
no review thread by id; the gate history is GitHub's).
The four **run writes** (`issue_comment`, `pr_thread_reply`, `issue_upsert`,
`pull_open`) replace the forge API writes a bot used to make with its token,
under the same checks, minted on the same lanes, with the endpoint vars
`forge_issue_comment_url`, `forge_pr_thread_reply_url`,
`forge_issue_upsert_url`, `forge_pull_open_url`. On a GitHub App connection
each write mints a token narrowed to the one repository and the write its
endpoint needs (`issues: write` for an issue, `pull_requests: write` for a pull
request). A text past its bound (`pkg/server/forge_run_writes.go`: 60 KiB per
body, 256 bytes per title) is refused, never cut. `issue_upsert` finds the
bot's issue only by the marker `<!-- iterion:issue-upsert bot=<bot> key=<key> -->`
the server appends, among the open issues carrying the request's first label
(10 pages of 100 at most, else refused `forge_write_search_incomplete`); a text
carrying a marker is refused. `pull_open` serves only a run whose stored push
allowance is `branches` (any other, or none, is refused
`forge_write_run_push_not_branches` before the forge is asked), refuses the
default branch and the engine's namespaces (`iterion/state/*`,
`iterion/run-*`) as a head, and never merges or arms anything. A write grant loses its writes when the last run
holding it is over and expires five minutes later
(`forgeWriteGrantPostRunGrace`), unless a gate repair or a deferred verdict
still needs it, writeless.
The four **merge gestures** (`merge_now`, `merge_enqueue`, `merge_dequeue`,
`merge_disarm`) are the merge-now doors of a gating bot that merges what it
audited (`pkg/server/forge_run_merge.go`); the arming stays the
`publish-review` verdict's. They are minted with the `merge` scope on a
pull-request launch only, with the endpoint vars `forge_merge_now_url`,
`forge_merge_enqueue_url`, `forge_merge_dequeue_url`, `forge_merge_disarm_url`,
and retire with the run writes. A call names the grant's pull request and the
full head `sha` it decided on; the server re-reads the pull request and refuses
a closed one (`forge_merge_pull_not_open`) or a moved head
(`forge_merge_head_moved`), never retargets. `merge-now` and `merge-enqueue`
also require the gate verdict this grant posted through `publish-review` to be
`success` on that very sha (`forge_merge_no_green_gate_verdict`). `merge-now`
then requires the forge's own verdict that the merge bypasses nothing
(GitHub: `MERGEABLE` and `CLEAN`, `UNSTABLE` or `HAS_HOOKS`; GitLab:
`mergeable`), refuses a base with a merge queue (`forge_merge_queue_required`)
and a method the repository does not allow (`forge_merge_method_not_allowed`;
empty picks squash, merge, rebase in that order), and merges pinned to the sha.
`merge-enqueue` refuses a base without a queue (`forge_merge_no_merge_queue`).
`merge-dequeue` and `merge-disarm` take a commitment down and need no verdict;
each answers `done: false` when there is nothing to take down. On a GitHub App
connection each gesture mints a token for the one repository: `contents: write`
and `pull_requests: write` for the merge, `pull_requests: write` (and
`contents: read`) for the others. Forgejo answers `501`. The merge state they
decide on is the gate-history kind `merge_state` (GitHub and GitLab): head,
mergeability and its provider detail, the armed auto-merge, the base's merge
queue and the pull request's entry, the allowed methods, and the repository's
own auto-merge switch (`auto_merge_allowed`, GitHub; null where the provider
names none).

Every grant is **bound to its runs**: the launch chokepoint binds it to the
run it is about to create, a fork and a pinned launch are added to it. Every
grant surface — the run reads and writes, the security alerts, the dispatch,
the review launch, `publish-review`, `pull-request` and `delivery-preflight` —
acts for the run the request names (`run_id`, in the body or the
`pull-request` query), which must be one the grant is bound to, or, when it
names none, for the grant's one run; a grant several runs share needs the
`run_id`. That run must hold the grant, be trusted, of the grant's tenant and
still running, and a pull-request grant acts on its own pull request only. A
grant bound to no run is refused `grant_bound_to_no_run`.

The four merge-gate and dispatch scopes mint at `write` (or `admin`).
The operator pin `forge_publish_mutations` set to anything but `true` strips
every capability that changes the forge — the run writes among them — and
leaves `security_alerts_read`, `security_alerts_org_read` and the three run reads standing: a disarmed repository's posture bot keeps reporting and hides
nothing. The security-alert surface, its guards and the App permissions it
needs are in [forge-security-alerts.md](forge-security-alerts.md).

`actions` is the opt-in of [`workflow-kick`](../bots/workflow-kick/README.md):
the server dispatches the named `*.yml` on the repository's default branch
(sent fully qualified, `refs/heads/<branch>`, never a same-named tag) with a
GitHub App token minted for that one call
(`{actions: write, metadata: read}`, the one repository), so the Actions
permission never rides the connection's managed token that every run mounts —
the App installation must grant `Actions: Read and write` for that per-call
mint to succeed. Only a repo-bound schedule of such a bot is minted the
capability — a pull-request, API or board launch never is — at the tick,
carrying `dispatch_workflow` alone, bound to the **one workflow file** the
schedule row's `workflow` var names (any other file is refused,
`workflow_dispatch_workflow_outside_grant`), dispatching it **once per grant**,
and bound to **no pull request**: the review and gate endpoint (`POST /api/v1/forge/publish-review`, its commit
status and verdict gestures included), the pull-request read, the delivery
preflight and the server's own gate repairs refuse it with `403
grant_bound_to_no_pull_request` before any forge call, so a schedule's run can
never post a review or paint a required check such as `revi/review` on any
head of the repository. In Valkey such a grant lives under a key namespace of
its own, which a server older than the binding does not read: mid-rollout, an
older replica answers it "unknown token" rather than honouring it as a
pull-request grant. A pull-request launch's grant is otherwise unchanged.

Enabling **several** bots on one repo (a reviewer + a dependency guard)
is the common case: the orchestrator writes one `BotRule` per
co-enabled bot, and an inbound delivery fans out to every rule that
claims the event and admits the author. A bot that sets
`author_scope: exclusive` claims its `author_allowlist` as MINE —
provisioning adds those logins to every other co-enabled bot's denylist,
so a general reviewer stops double-reviewing the dependency PRs the
guard owns. See [Inbound webhooks § Per-bot routing](webhooks.md#per-bot-routing--co-enabling-several-bots-on-one-repo)
for the runtime fan-out, idempotency, and the suffix-wildcard author
match (`*renovate[bot]`).

## The managed-token design

The connection's admin token (OAuth user token / installation token / PAT)
is used **only** to manage iterion's footprint on the forge — create hooks,
list repos. It is **never** what a bot posts with. Instead the orchestrator
derives a managed, team-scoped generic secret from it and pins it on the
webhook via `SecretOverrides` under `forge_token` (Tier-0 in
`ResolveGenericWithBindings`). For a repo-targeted run the publisher resolves
`forge_token`, `gitlab_token`, `github_token` itself — the workflow declares
none of them — and seals the first that resolves as the run's
`RunBundle.CloneCredential`, bound to the forge's origins (a GitHub App
connection's is swapped for a per-run installation token). The runner presents
it from its own git only; it is never mounted as a file or an env var, and
every forge read or write the bot makes goes through the server with the
run's grant. A run whose push allowance writes the repository and for which no
clone credential resolves is refused at launch; any other repo-targeted run
clones anonymously. OAuth/App tokens are kept fresh by a
background worker ([pkg/forge/refresh.go](../pkg/forge/refresh.go)) that
re-seals the connection blob, then rewrites the managed secret's plaintext;
PAT connections never refresh.

### Renewing a token (in place, keeping the connection)

A connection whose credential dies is repaired **in place** — the repository
integrations, forge hooks, minted project bots and managed secret all stay
put, and the row goes back to `active`. The studio's connection card carries
the gesture (team admins); the API accepts the same two shapes.

- **A PAT connection — Replace token.** GitLab project and group access
  tokens MUST expire (365 days at most on a default instance): on the forge,
  **Rotate** the token (GitLab keeps the same bot user and issues a new value
  with a new expiry), then paste the new value into the connection card's
  **Replace token** action, or `PATCH /connections/{conn_id}` with
  `{"pat": "<token>"}` alone. The server WhoAmIs the new token BEFORE writing
  anything and refuses (422) one that belongs to a different account — the
  hooks were registered by the first account's token — unless the move is
  deliberate (`"allow_account_change": true`, audited as such). The token is
  resealed under the same connection id and the managed `forge_token` secret
  is rewritten, the same two writes the refresh worker makes; the value is
  never logged (audit: `forge.connection.token_replaced`).
  The new token is vetted as on connect ([What a pasted token must
  be](#what-a-pasted-token-must-be)).
- **An OAuth connection — Re-authorise.** A connection whose grant died
  (refresh refused, `needs_reauth`) shows **Re-authorise** on its card
  (`POST /connections/{conn_id}/reauthorize`): the same OAuth flow with the
  connection id pinned in the signed state. The callback verifies the
  authorisation completed as the SAME forge account (a different one is
  refused — the repositories' minted bots hang off the first account's
  grant), seals the fresh token pair into the existing row, clears
  `status_reason`, and audits `forge.connection.reauthorized`. The refresh
  sweep skips `needs_reauth`/`revoked` rows — a dead credential is never
  retried against the forge — so this gesture is the only way back.

> Note on *identity* (vs envelope): "never what a bot posts with" means the
> **sealing envelope** differs (`forge_conn:<id>` → `generic_secret:<id>`), not
> the credential — the managed secret holds the **same token value**, so a bot
> acts as the **connection's identity** on the forge. Who that is, how it relates
> to the iterion user who launched the bot (it doesn't — different planes),
> least-privilege, and GitHub vs GitLab vs Forgejo are documented in
> **[forge-permissions.md](forge-permissions.md)**.

### What a pasted token must be

A pasted token (`mode: pat`, or `PATCH {"pat": …}`) becomes a team
credential every bot of the team acts with. Both routes refuse, with a 400
naming the remedy and never the token:

- **A person's own session token** — GitHub's `gho_` (an OAuth user token,
  what `gh auth login` stores) and `ghu_` (a GitHub App user-to-server
  token). Refused by shape, before the token leaves iterion.
- **A GitHub App installation token** — `ghs_`: minted by an App for one
  installation and valid one hour, it dies before the bots use it. Refused
  by shape; connect in GitHub App mode (`mode: app`) instead, where iterion
  mints the installation's tokens itself.
- **A token another forge issued** — a GitHub prefix (`ghp_`,
  `github_pat_`, `gho_`, `ghu_`, `ghs_`, `ghr_`) under `gitlab` or
  `forgejo`, a GitLab prefix (`glpat-` and GitLab's other token prefixes)
  under `github` or `forgejo`. Refused by shape: iterion would present it
  to an instance that did not issue it.
- **A token that never expires.** GitHub reports an expiring token's date in
  the `GitHub-Authentication-Token-Expiration` header of `GET /user`; GitLab
  in the `expires_at` of `GET /personal_access_tokens/self`.
- **A scope iterion does not need.** GitHub classic tokens report theirs in
  `X-OAuth-Scopes`; allowed: `repo` and its sub-scopes, `security_events`,
  the `*:repo_hook` scopes, `workflow`, `read:org`, `read:user`,
  `user:email`, `read:discussion`, `write:discussion`, `read:packages`,
  `read:project`, `project`. A fine-grained token reports no scopes (its
  grants are per repository). GitLab allows `api`, `read_api`, `read_user`,
  `read_repository`, `write_repository`, `self_rotate`.
- **A token the forge does not describe** — on GitLab an OAuth access token
  (the introspection answers 404) — or one it reports revoked or inactive.

Paste instead a GitHub fine-grained token limited to the served
repositories, a classic token with an expiry and only the scopes above, or
use the GitHub App mode; on GitLab a personal, project or group access token
with an expiry. Forgejo exposes neither an expiry nor an introspection
endpoint: its tokens are vetted by shape only. The policy is
`pastedTokenPrefixRefusal` and `pastedTokenFactsRefusal`
([pkg/server/forge_pat_policy.go](../pkg/server/forge_pat_policy.go)); the
shape half is `connection.PATPrefixRefusal`
([pkg/connection/forge_pat_prefix.go](../pkg/connection/forge_pat_prefix.go)).

A pat connection stored before the policy is re-vetted by shape — not by
the forge's facts — every time the server opens its token for use
(`connection.ForgeAdminToken`, the lanes that bind the managed secret that
copies it, and a run's merge): a token the shape policy refuses is no
longer presented to the forge by the server, and a run whose credential is
that managed copy is refused at launch (see
[GitHub: only App connections serve runs](#github-only-app-connections-serve-runs)). The connection's
lanes fail, the server log names the connection id, and
`GET /api/teams/{id}/forge/connections/{conn_id}/health` answers the
refusal in `live_error`, with the remedy — replace the token in place
(`PATCH {"pat": …}`) or reconnect in GitHub App mode.

The `forge_base_url` a connect, an OAuth-app registration or a GitHub App
manifest sends is refused (400) when it carries credentials
(`user:password@`), a query or a fragment — an empty `?` or `#` included,
since iterion appends the API path to the base — a scheme other than
`http`/`https`, or no host. A path is kept: a GitLab served under a
sub-path is a real instance. The one gate is `connection.ParseForgeBaseURL`;
the OAuth-app store applies it again before it writes.

## GitHub: only App connections serve runs

A run hands its forge credential to an agent whose shell can read it. On
GitHub the only credential iterion hands a run is a GitHub App installation
token: minted by iterion, short-lived, bounded to the installation. A PAT or
OAuth connection holds a person's own long-lived token with the reach of
their whole account, so ([`pkg/server/forge_run_credential_policy.go`](../pkg/server/forge_run_credential_policy.go)):

- **Creation.** `POST /teams/{id}/forge/connections` with `provider: github`
  and `mode: pat` or `mode: oauth` (or no mode) answers 400 naming the App
  mode; a GitHub OAuth flow already pending is refused at its callback,
  before its code is redeemed. A re-authorisation of an existing connection
  is not a creation and is not refused.
- **Launch.** The cloud publisher asks the server to vet every workflow
  secret a run resolved before anything is sealed
  (`cloudpublisher.SetRunForgeSecretsVetter`; a publisher without the vetter
  refuses every run that resolved one). The launch is refused, with an error
  wrapping `cloudpublisher.ErrRunForgeCredentialRefused` and the remedy
  *migrate to a GitHub App connection*, when a secret is:
  - the managed secret of a GitHub PAT or OAuth connection, under any name;
  - the managed copy of a stored personal access token of a refused kind
    (`connection.StoredPATRefusal`: a GitHub OAuth, user or installation
    token, or a token another forge issued);
  - a hand-entered forge credential (`forge_token`, `gitlab_token`,
    `github_token`) carrying a GitHub token prefix, on a GitHub lane, or on a
    laneless run cloning a GitHub forge (github.com or an
    `ITERION_WEBHOOK_FORGE_HOSTS` GitHub host). A hand-entered token is the
    same class as a PAT connection's managed copy: the same pasted personal
    token, which nothing mints or bounds per run.
  The refusal applies to resumes too: the resume re-resolves its secrets.
- **Existing connections.** A GitHub PAT or OAuth connection keeps its
  server-side uses (hooks, repository listing, server-side publishing). The
  connection views (`GET …/forge/connections`, `…/health`, the PATCH
  answers, the repository rows and the bot setup checklist) report it
  `degraded` with the remedy in `status_reason`, and `run_credential:
  "refused"`; the stored row is unchanged, so the refresh worker and the
  server-side lanes are too. Migrate: connect GitHub in App mode, enable the
  repositories on it, then remove the PAT or OAuth connection.
- **GitLab OAuth is flagged, not refused.** A GitLab OAuth connection that
  does not post as project bots hands its runs the authorising account's own
  token: its views carry `run_credential: "flagged"` with the remedy
  (reconnect with `bot_identity=project_token`), and each launch on its
  token logs a warning naming the connection. Its runs still launch.

## GitLab: OAuth as the bootstrap, a project bot per repository

GitLab has no GitHub-App equivalent: an OAuth grant acts as the person who
authorised it, so a connection made with it would post reviews as that
person and — through the bot-author guard, which treats the connection's own
account as iterion's identity — stop auto-reviewing that person's own merge
requests. The alternative, a hand-made project access token per repository
(name, expiry, Maintainer, `api`), is the three-step path this one replaces.

A GitLab OAuth connection made with `bot_identity: "project_token"` (the
wizard's *Post as a dedicated project bot*, `forge.Connection.BotIdentity`)
keeps the OAuth grant as the **admin** credential — list repositories, create
hooks, mint — and gives every enabled repository its **own** identity:

- **Enable mints the bot.** `Provision` calls
  `POST /projects/:id/access_tokens` with the grant (name `iterion-bot`, role
  **Developer** — Maintainer only when one of the repository's bots declares
  the merge-gate `merge` scope at write, since arming
  merge-when-pipeline-succeeds on a protected branch needs the role allowed
  to merge there (`forge.projectBotAccessLevel`); a token GitLab answers at
  another role is revoked and the enable refused — scope `api`, which notes,
  commit statuses and approvals need, and an expiry — always named, since a GitLab that
  requires the key refuses a request without one: the **lifetime bound**,
  seven days by default (`forge.ProjectBotLifetime`; the operator moves it
  with `ITERION_FORGE_PROJECT_BOT_LIFETIME_DAYS`, clamped to 7–365 days, a
  value past the default logged as a widening; never a bot variable), then shorter ladder steps
  until the instance or group policy accepts one; the rotation walks the same
  ladder when a policy shrank after the mint), reads the
  bot user's login with the minted token, seals the token as the
  integration's **own** managed `forge_token` secret (never the connection's,
  which is shared by every repo), gives the bot the iterion-bot avatar, and
  records the bot on the integration (`project_bot`: login, token id, expiry).
  The webhook config carries the login as `bot_login`, which the actor guard
  reads in place of the connection's account: the authorising person stays a
  reviewable author, the bot's own echoes are still recognised. A mint that
  nothing records — a hook the forge refuses after it — is revoked on the
  way out.
- **Rotation.** The same ticker as the OAuth refresh sweeps every minted
  bot and rotates the token **as the bot itself**
  (`POST /projects/:id/access_tokens/self/rotate`, asking for the lifetime
  the forge granted at mint, capped by the bound) once half its lifetime has
  passed — three and a half days under the default week. A token whose expiry
  lies past the bound (one minted for a year before the bound existed) is
  rotated down to it at the next tick, whatever its age. A token already dead
  is rotated through the admin grant instead. The secret
  is rewritten first, the row second: a crash in between leaves a row that is
  still due and a secret that works. A refusal is recorded on the integration
  (`project_bot.rotation_error`, shown on the Integrations tab) and retried
  each tick; a bot inside the first half of its lifetime (and within the
  bound) is never rotated, so the sweep cannot churn. A rotation keeps the
  bot's role (GitLab's rotate takes no role): a bot minted Maintainer before
  the least-privilege rule, or whose repository's bots changed, keeps its
  role until the repository is disabled and re-enabled, which mints a new
  bot (`project_bot.access_level` records the role; absent means a bot
  minted Maintainer before it was recorded). Each replica's first forge
  sweep logs a WARN naming every bot whose role is above what its
  repository's bots call for (`forge.OverPrivilegedProjectBots`), with the
  integration, connection and tenant.
- **Re-minting an over-privileged bot at Developer.** No admin endpoint
  re-mints a bot in place; the procedure is the disable/enable pair, per
  repository the WARN names:
  1. Note the repository's enabled bots (Integrations tab, or
     `GET /api/teams/{team}/forge/repo-bots`).
  2. Disable the repository's bots (Integrations tab, or
     `DELETE /api/teams/{team}/forge/repo-bots/{integration_id}`): the old
     token is revoked on GitLab and its secret deleted.
  3. Enable the same bots again (`POST /api/teams/{team}/forge/repo-bots`
     with the connection, the repository and the bot ids): a new bot is
     minted at the role its bots call for — Developer unless one declares
     the merge-gate `merge` scope.
  4. Check `project_bot.access_level` on the integration (30 = Developer) and
     that the WARN is gone after the next restart.
  Do it when no run is live on the repository: a run pins the old bot's
  secret, which the disable deletes. The
  board's "merge" and `runs merge` act with the connection's grant, not the
  bot, so they keep working at Developer on a protected target branch.
- **Disable revokes.** Deprovision revokes the token (as the bot first, then
  through the grant) and deletes the integration's secret with the row.
- **Refusals are typed.** A mint GitLab refuses — the account below
  Maintainer on the project, or project access tokens switched off on the
  group or instance; GitLab answers both with one 400 — comes back as
  `403 project_bot_not_permitted` carrying GitLab's own message and both
  remedies; the pasted-token path stays available.
- **Launches.** A repo-targeted launch (studio, scheduler) pins the
  repository's own secret, and is refused with 409 for a repository that has
  no minted bot yet: the bot is minted by the enable, nothing else can stand
  in for it. The board lane (a promoted card launching a bot) resolves its
  forge token by the team-wide bot binding, which a per-repository token
  cannot be, so on such a repository it finds no token rather than another
  repository's — making that lane repository-aware is a follow-up.

- **Studio board writes.** A card pushed to a forge issue, or a pull
  request opened from a card, post as the repository's minted bot — the
  same writer as the review lane — never as the person whose grant
  bootstrapped the connection; that person is recorded in the team's audit
  log (`forge.board.issue_pushed`, `issue_updated`, `pull_opened`,
  `pull_merged`, with the connection, repository, number and the identity
  that posted). A pull request **merged** from a card is the operator's
  gesture and goes out under the connection's grant (`posted_as:
  connection`), as does `runs merge` of a run whose pinned forge secret is
  the repository's bot (`forgeTokenForRun`): the bot is minted at
  Developer, which cannot merge into a protected target branch. Listing and
  reading pull requests keep the grant. A
  repository with no minted bot — never enabled, or its bots disabled —
  answers `409` to the write (enable the repository's bots first) rather
  than posting as the person. A pull request opened from a card carries an
  invisible marker in its description, so the webhook lane reviews it as
  human work although its author is the bot (a bot run's own pull request
  stays unreviewed); an author allowlist on the webhook still applies, so a
  marked pull request is filtered when the bot is not an allowed author. A GitHub App connection already posts as the App on
  both lanes; this makes the two forges agree (#2681).

The existing `pat` path (a token the operator created by hand) is unchanged,
and a GitLab OAuth connection made without the option keeps posting as the
authorising account, as before.

### Platform OAuth apps

OAuth apps are registered per team, per provider, per instance — except
when one application has to serve every team: a self-managed GitLab whose
applications are created at group level by its administrators, say. A
super-admin registers it **once**, under the platform (studio: **Admin →
Forge OAuth apps**, `/admin/forge-apps`; API: `POST /api/admin/forge/oauth-apps`
with `client_id`, `client_secret`, `forge_base_url` and, optionally,
`webhook_base_url`), and every team's connect wizard offers *Continue with
OAuth* on that instance. The connect flow and the token refresher resolve
the team's own app for the instance first, then the platform's; a team's
listing shows platform apps read-only (`platform: true`). Deleting a platform
app is refused while a connection of any team still authenticates through it.

An app's `webhook_base_url` is the hook base every connection made through
it inherits unless it pins its own — the one place an instance-wide fact
("this forge only delivers to these hosts") is said once, by whoever
registered the application, instead of once per connection
([webhooks.md](webhooks.md#when-a-forge-cannot-reach-the-deployments-public-url)).
Registering an app with a `webhook_base_url` — on the team route or the
platform one — takes a live session, like the connection's own pin: a
personal access token is refused (`403`); an app with no base stays open.

## Configuration (cloud)

The Mongo stores (`forge_connections`, `repo_integrations`,
`forge_oauth_apps`, `forge_provision_approvals`, `forge_board_bindings`) and the
routes are wired automatically in `iterion server` cloud mode. OAuth apps are
registered **per team, per provider, per instance** at runtime via the
`/api/teams/{id}/forge/oauth-apps` store — the legacy process-global
`ITERION_FORGE_*_OAUTH_*` env map has been replaced and is no longer read.
A `(tenant, provider, base URL)` with no registered app offers only the PAT
path; register one (or use the GitHub App-manifest flow) to enable OAuth, with
no redeploy.

`PublicURL` must be set (the OAuth redirect + the forge hook URL are built
from it).

## Security envelopes

- Connection tokens are sealed with AAD `forge_conn:<id>`; the managed
  secret keeps the existing `generic_secret:<id>` AAD; a **self-service
  manifest-created** GitHub App's private key is sealed in the
  `forge_oauth_apps` store (AAD `forge_oauth_app_key:<id>`), while the
  legacy **platform-global** GitHub-App key lives in deployment config. No
  token is ever logged or placed in a URL.
- **A forge credential reaches only the origin it is bound to.** The server
  presents a forge credential only to an origin (scheme, host, port — exact,
  no subdomain) that server-controlled data binds to it, and checks it on
  every request it sends, redirects included
  ([`pkg/server/forge_egress.go`](../pkg/server/forge_egress.go)):
  - a connection's token, and the managed secret a connection or a
    repository integration owns (`ManagedSecretID`), reach the connection's
    base URL — set at creation, never PATCHed — and, for `github.com`,
    `api.github.com`;
  - any other stored secret (a hand-entered `forge_token`) reaches the
    canonical SaaS origin of the lane's provider (`github.com`, `gitlab.com`,
    `codeberg.org`) or a host the operator lists in
    `ITERION_WEBHOOK_FORGE_HOSTS` for that provider (an entry
    `<provider>:<host[:port]>`, e.g. `gitlab:gitlab.corp.example`) — never a team
    connection's host, which a team admin chooses, and never a host listed
    for another provider;
  - a bot binding's `allowed_hosts` only narrows that set; an empty result
    refuses;
  - every redirect that changes origin is refused, so a forge answering 3xx
    toward another host never receives GitLab's `PRIVATE-TOKEN` (which Go
    forwards across domains).

  `https` is required in strict outbound mode (cloud, or a non-loopback bind).
  A refusal names the refused origin and the credential's provenance, never
  the origins it is bound to: delivery rows are team-readable, and a
  hand-entered secret's origins are the operator's host list. For a
  hand-entered secret it spells the one entry that would admit the refused
  origin, in the list's scoped form (e.g. `gitlab:gitlab.corp.example`, or
  `forgejo:git.example:8443` with a non-default port) — never the entries
  already listed.

  What this guarantee does not cover:
  - an OAuth app's client secret and the codes it exchanges go to the base
    URL of the app's own record (`forge_oauth_apps`), which whoever
    registered the app chose;
  - a run's clone credential handed to the runner in its sealed bundle is
    bounded by the origins the server bound it to, not by this chokepoint;
  - the `iterion issue import` CLI presents the caller's own token to the
    base the caller names, in the caller's process;
  - credential-less public requests (the GitLab client's Gravatar probe, the
    GitHub App-manifest conversion) go through the plain forge client: they
    carry no forge credential.
- `Connection.ForgeBaseURL` is threaded onto `webhooks.Config.ForgeBaseURL`.
  That pin selects the forge a delivery addresses, and resolves only when the
  delivery's own payload host matches it; it authorizes no credential.
  On a pinned webhook every lane also refuses a payload whose subject URL
  (PR, MR, comment, issue) is off the pin, and a launch whose clone URL's
  origin (scheme, host, port) is not the pin's.
  `ITERION_WEBHOOK_FORGE_HOSTS` (operator-only, comma-separated
  `<provider>:<host[:port]>` entries, provider `github`, `gitlab` or
  `forgejo` — e.g. `gitlab:gitlab.corp.example,forgejo:git.example:8443`)
  does two things, each per provider: with no pin, it bounds the payload
  hosts a delivery on that provider's lane may address; and it lists the
  self-hosted forges a hand-entered secret may reach on that lane. An entry
  without a provider is refused: the server does not start. Leave it empty
  on a deployment whose forges are all connected.
- The `iwh_` webhook secret is minted server-side. On a hook iterion
  provisions through a connection it is **never shown** — iterion holds both
  ends. On a webhook created or rotated by hand through the webhook API it is
  returned **once**, in that response. It is sealed per webhook epoch and
  reused across retries, including requests that outlive their lease. Legacy
  hooks migrate to a new URL; disable/re-enable rotates the epoch. See
  [ADR-138](adr/138-forge-provisioning-immutable-identities.md).
- Insufficient scope (the token can't create a hook) surfaces as a
  structured `insufficient_scope` 403 so the studio can prompt to reconnect
  with broader scope or paste a PAT.
- A forge that refuses the hook's address answers a structured
  `hook_url_refused` 422 that quotes the forge's own message and names the
  remedy for the case — no public URL, a public URL that is not an absolute
  http(s) URL, a pin the forge does not accept, or a base to pin
  ([details](webhooks.md#hook-url-refused)).

## API

All under `/api/teams/{id}/forge/`. Mutations require a team admin or owner, and
so do the `/repo-bots/preview` and `/connections/{conn_id}/repos` reads; listing
connections and integrations, connection health and the GitHub-App grant refresh
are open to a team member. The OAuth callback is a public IdP redirect target
authenticated by signed state + an agent-binding cookie:

| Method | Path | Purpose |
|---|---|---|
| GET | `/connections` | list connections |
| POST | `/connections` | connect (`mode: pat` \| `oauth` \| `app`) → `{connection}`, `{authorize_url}`, or `{install_url}` (GitHub-only `app`) |
| PATCH | `/connections/{conn_id}` | pin or clear the hook base (`{"webhook_base_url": "<base>" \| ""}`, sent alone; a pin takes a live session — a personal access token is refused `403` — a clear does not, see [webhooks.md](webhooks.md)), toggle `security_read_enabled`, or replace a PAT connection's token (`{"pat": "<token>"}`, sent alone — see [Renewing a token](#renewing-a-token-in-place-keeping-the-connection)) |
| POST | `/connections/{conn_id}/reauthorize` | OAuth connections: start the re-authorisation of the EXISTING connection (dead grant, `needs_reauth`) → `{authorize_url}`; the callback seals the fresh pair into the same row |
| DELETE | `/connections/{conn_id}` | disconnect (deprovisions every repo first) |
| GET | `/connections/{conn_id}/health` | stored + live connection and token health |
| POST | `/connections/{conn_id}/refresh` | GitHub App only: re-probe installation grants, persist them, and mint a fresh token |
| GET | `/connections/{conn_id}/repos?search=&page=` | repo picker (admin-capable only) |
| GET | `/api/forge/oauth/callback` | **public** OAuth redirect target |
| GET | `/repo-bots` | list active integrations with the effective issue-label filter and the webhook’s `auto_implement_on_open` setting |
| GET | `/repo-bots/preview?connection_id=&bots=` | events + scopes + conflicts + the merge-gate posture (`gates_merges`) and the hook base (`hook_base_url`), no writes |
| POST | `/repo-bots` | enable `{connection_id, repo, bot_ids}` → `ProvisionResult`, or `202 {pending_approval, approval_id}` when the org requires an org admin's approval — nothing is created forge-side until then. The approval replays the request's bots, routing and pool, so it takes the approver's live session whatever the request stands for (a personal access token is refused `403`); the queue (`GET /api/orgs/{id}/provision-approvals`) names those choices on each record (`credential_choices`) |
| PATCH | `/repo-bots/{integration_id}` | update an integration — bot set and/or operator settings |
| DELETE | `/repo-bots/{integration_id}` | disable |

Both write routes also carry the repo's **operator-owned** settings —
`launch_vars`, `overlap`, `hold_labels`, `label_allowlist`,
`auto_fix_on_gate_failure`. They live on the integration because provisioning
rebuilds the whole webhook config from the manifests: anything set only on that
config is wiped by the next enable/update — **except** the operator-only
webhook fields with no integration half (`review_request_logins`,
`authorized_repliers`, `key_overrides`, rate/monthly limits, …), which the
rebuild carries forward from the previous config precisely because the webhook
PATCH is their only storage (see `carryOperatorWebhookSettings`). Omitting a
field keeps the stored value; an explicit empty list clears it (durable on
Mongo — `hold_labels`/`label_allowlist` carry no `omitempty` for exactly that
reason). When the integration and the config disagree on one of these fields
(a PATCH the integration never caught up with, or a crashed write), the silent
adopt resolves it the same way every time: **the config wins** — it is the
only out-of-band write surface and, with enforcement-first ordering, never
the stale half — and the provision converges the integration to it.
`label_allowlist` on the linked webhook determines which freshly applied
issue labels can trigger bots. It has no effect on a separate issue-open
trigger. GET reports this active list, omitting it when empty. When a legacy
webhook has no value and the integration still has a saved list, GET also
reports `label_allowlist_on_enable`. Studio shows that list for editing
because Enable would restore it. An explicit `[]` on the webhook keeps the
filter cleared across Enable.

On the PATCH, `bot_ids`
itself is optional — absent keeps the stored bot set, an *empty* list is a
400 (removing the last bot is the DELETE).

`launch_vars` has the sharpest rule, because it carries pins like
`gate_context`: a non-nil map is the **exact** desired set — an empty map
clears every pin, and a non-empty map that would drop keys the repo pins
today (on the integration OR the config — the baseline is both stores) is
**refused** (400) with each key named, unless
`"launch_vars_replace": true` makes the whole-map replacement explicit. A
partial write never applies silently. And an *absent* map adopts the stored
one only when the two stores agree: on a diverged pair the silent adopt is
refused too (`ErrProvisionDiverged`, naming the keys — a deliberate drop is
indistinguishable from a stale store, so the echo or the replace flag is
demanded explicitly). The two stores the settings live on
(integration = report, webhook config = enforcement) are written
enforcement-first; the operator-settings write additionally reads both back,
and every divergence — there or on the full rebuild path — fails loudly
and converges on re-run. Switching `gate_context` is
a procedure, not just a PATCH — see [merge-gate.md](merge-gate.md#switch-gate).

## Provider support

| Provider | Mode(s) | Status |
|---|---|---|
| GitLab | OAuth **+ project bot** · OAuth · PAT | live ([pkg/forge/gitlab](../pkg/forge/gitlab)) |
| GitHub | **GitHub App** (OAuth App · PAT: existing connections only, no run receives their token) | live ([pkg/forge/github](../pkg/forge/github)) |
| Forgejo / Gitea | OAuth · PAT¹ | live ([pkg/forge/forgejo](../pkg/forge/forgejo)) |

¹ Forgejo OAuth-token API auth uses the Gitea `token` scheme like the PAT
path; validate against a live instance before relying on the OAuth (vs PAT)
mode there.

The **GitHub App** mode (a third connect option for GitHub) authenticates
with a per-installation token minted on demand from the App private key
(RS256 JWT → `POST /app/installations/{id}/access_tokens`, cached in the App
client and re-minted ≈60 s before its ~1 h expiry — distinct from the
`RefreshWorker`, whose 5-minute lead rewrites the managed `forge_token` for
OAuth/PAT refresh-token connections). The operator installs
the App via `github.com/apps/<slug>/installations/new?state=…`; GitHub's
"Setup URL" must point at `<PublicURL>/api/forge/github/app/callback`. The
App posts as itself (`<slug>[bot]`), needs no user seat, and uses
fine-grained per-repo permissions. Config:

```
ITERION_FORGE_GITHUB_APP_ID
ITERION_FORGE_GITHUB_APP_PRIVATE_KEY_FILE   (PEM; or _PRIVATE_KEY inline)
ITERION_FORGE_GITHUB_APP_SLUG
ITERION_FORGE_GITHUB_APP_CLIENT_ID
ITERION_FORGE_GITHUB_APP_CLIENT_SECRET
```

The client credentials are what proves at the install callback that the
installation belongs to the authorizing user; an install of the **shared
platform** App without them is refused `412`
([forge-permissions.md](forge-permissions.md#enabling-the-shared-app--the-non-negotiable-part)).

After changing a GitHub App installation's permissions, run
`iterion remote forge refresh <connection-id>` (or call the refresh endpoint)
to pick them up immediately. The response separates the installation's live
grants from the permissions carried by the newly minted token; those can differ,
and the token is what acts.

Adding a provider = implement the `forge.Admin` interface (+ an
`OAuthExchanger`/`TokenRefresher` for OAuth) and register it in the server's
provider dispatch; the orchestrator + studio are provider-agnostic.
