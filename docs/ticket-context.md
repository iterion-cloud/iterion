# Ticket conformance — plugging tracker tickets into a review

Revi (`bots/review-pr`) verifies that a PR actually delivers what its
ticket(s) ask for: it reads the referenced tickets, checks the diff
against the demand and acceptance criteria, posts a per-ticket verdict
(covered / partial / not covered / unverifiable) in the review summary
and the markdown report, and files genuine gaps as findings of category
`requirements` — which gate the merge like any other finding, per the
repo's `gate_severity`. `--var ticket_context=off` turns it off.

## Who reads the tickets

No agent does, and no agent holds a credential to. A deterministic step
of the workflow, `ticket_fetch` (`bots/review-pr/lib/nodes.bot`), reads
them before the reviewers run and hands them over as one block of data;
the reviewers judge, per
[bots/review-pr/skills/ticket-context.md](../bots/review-pr/skills/ticket-context.md).

- **The forge's own issues** (the common case, no configuration). The
  references: `--var ticket_refs="#123 #456"` when set (exactly those),
  else the issues the forge says the PR closes and the `#N` refs and
  same-repository issue URLs of the PR title/body (they arrive as
  `scope_notes`) and branch name. `ticket_fetch` reads them through the
  server's `POST /api/v1/forge/read-issues` with the run's grant
  (`X-Iterion-Run`), which the server mints from the bot's
  `issues: read` scope ([forge-integrations.md](forge-integrations.md),
  the run reads): 20 issues per call, 16 KiB per body, the grant's own
  repository only.
- **An external tracker** (`tracker_api_base`, Jira & co) is **not
  read**. Its tickets are reported `unverifiable`, with that reason:
  iterion serves a run no external-tracker read, and the run vetter
  refuses a `tracker_token` to a workflow a model drives
  ([secrets.md](secrets.md)). A connector action (`jira.issue.search`)
  would read it without a credential in the run, but the cloud runner
  wires no connector catalog yet, and a workflow carrying an `action:`
  node is refused at admission there.

Every reference that is not read — no grant on the run, the server's
refusal (its status, code and reason), an issue of another repository,
past the read bound, an external-tracker key — is listed with its reason
and reported `unverifiable — <reason>`; it never fails the review and
never silently disappears.

For a local CLI run without a server, no grant is bound: the tickets are
reported unverifiable.

## Isolation & org layout (who manages what)

The tenancy model (ADR-048) already carries the governance:

- **1 org = the client organization** (SSO, roster, monthly budget,
  audit). **1 team = 1 product team** = the billing AND secrets
  boundary: repos, forge connection, tracker token, bindings all live
  in the team.
- **Team admins** self-serve: team secrets, bot bindings, repo
  provisioning via the connect wizard. Plain members only view.
- **Org admins** manage every team in the org, the org roster, and the
  governance controls below. SRE typically holds org admin (and
  platform super-admin).
- The transitional "SRE manages everything" mode needs no code: an org
  admin performs the team-scoped steps; promoting a team referent to
  team admin later flips the team to self-service.

### Org governance controls

- **Provisioning approval** (`Org.RequireProvisionApproval`, studio
  Org → Governance): when on, a *team admin's* repo-bot provisioning
  (new repo, or adding a bot to a connected repo) is parked in a
  pending queue — nothing is created on the forge — until an org admin
  approves or rejects it. Org admins provision directly. All three
  events (requested / approved / rejected) land in the audit log.
  Endpoints: `GET /api/orgs/{id}/provision-approvals` plus `POST
  …/{approval_id}/approve` and `…/reject`,
  `GET /api/teams/{id}/provision-approvals`,
  `GET/PATCH /api/orgs/{id}/settings`. From the terminal:
  `iterion remote orgs settings` and `iterion remote orgs approvals
  [approve|reject <id>]`.
  A parked request replays verbatim on approval, so one whose
  `launch_vars` would drop pins the repo gained since park time is
  REFUSED at replay (400, `ErrLaunchVarsDrop`) on every retry — the
  exits are **reject and resubmit** with the echo the refusal names,
  or with `launch_vars_replace` set deliberately.
- **What the approval is FOR** (`Org.ProvisionApprovalScope`): `all` (the
  default, and every pre-existing org) parks every request; a team spending
  its own credentials answers to nobody for what it runs, so
  **`shared_credentials`** parks only the teams that bring none — the ones
  whose runs would be funded by the org tier, the pool or the platform.
  `iterion remote orgs settings --approval-scope shared_credentials`.
  "Funded" counts TEAM-scoped credentials only: the owner of a webhook,
  board or schedule launch is a synthetic identity with no personal
  credential, so one member's personal key funds none of the automated runs
  the provisioning under review would create. A degraded credential read
  fails the request 503 rather than resolving into a policy decision nobody
  made — "I could not tell" must never read as "they pay their own way".
- **Per-team usage caps** (studio Org → Governance): org admins set
  `max_concurrent_runs`, `launch_rate_per_min` and the team's monthly
  ceilings `monthly_run_quota` / `monthly_cost_cap_usd` per team of their
  org (`PATCH /api/orgs/{id}/teams/{team_id}/caps`) — enforced at
  launch by the existing gate; a ceiling sits under the org's own limit
  (ADR-175 D2). The org-level monthly run/cost/memory budget remains
  super-admin (platform ⇄ org contract).
- **Shared org credentials** (`iterion remote orgs credential-audience`):
  which of the org's teams may spend the org's own LLM keys. Its zero value
  admits nobody. See
  [cloud-llm-credentials.md](cloud-llm-credentials.md#the-org-tier--one-key-several-product-teams).

### Team lifecycle

Teams used to be create-and-list only, which made a naming mistake permanent
and left `Team.Status` readable by the launch gate but writable by nothing:

| Action | Who | Command |
|---|---|---|
| Rename | team admin | `iterion remote teams update --name X --slug x` |
| Suspend / resume | **org** admin | `iterion remote teams status suspended --reason "…"` |
| Delete an EMPTY team | org admin | `iterion remote teams delete` |
| Place an EXISTING account in a team | team admin | `iterion remote teams add-member <user-id> --role admin`, or `teams members add <user-id> admin` |
| Place an EXISTING account in the org | **super-admin** | `iterion remote orgs add-member <user-id> --role member`, or `orgs members add <user-id> member` |
| Invite someone by email into a team | team admin | `iterion remote teams invitations create <email> --role admin --team <team-id>` — the instance emails the invitation (from the personal access token a login stores, the token reaches the mailbox alone and the response carries none). Accepting makes them a member of the team's org, never an org admin. Studio: Team → Members → Invite. |
| Add someone to the org as an org admin | org admin | `iterion remote orgs invitations create <email> --role member --org-role admin [--team <team-id>]`, emailed the same way; the org role is capped at your own. Studio: Org → Members → Invite, with its "org role" picker. |

The `<scope> members add` spelling is the same call under the noun it acts
on, so `members` alone lists and `add` / `set-role` / `remove` complete it.
`set-role` updates an EXISTING membership and fails when there is none;
`add` creates or updates.

Two guards worth knowing. **Delete refuses a team that still owns
anything** — repo integrations, forge connections, api keys, active runs —
and names what is left: it is a refusal list, not a cascade, because the
only correct cascade is the org purge sweeper, and the failure a hand-rolled
one would cause is silent (a surviving webhook firing into a tenant nothing
can reach). **`teams add-member` still requires the org
membership**: that is the identity boundary a team grant sits inside, so
creating one silently would let a team admin pull a stranger into the org —
which is why `orgs add-member` exists as its org-admin twin, and why the two
are a pair. Without it the round trip was merely moved one level up: a user
with no org at all stayed reachable only by email. For an account that does
not exist **yet**, the email invitation remains the path.

### An account signs in and sees nothing

The confusing failure of this model, because nothing about it is broken.

**First, is this path even open?** It exists only under
`ITERION_OIDC_GITHUB_UNGRANTED_POLICY=submitter` (YAML:
`auth.oidc.github_ungranted_policy`). The default is `refuse`, where such a
login is rejected with `ErrSSORestricted` and this account shape cannot be
created at all. Checking that one setting turns the four-fact inference below
into a one-line confirmation.

Under `submitter`, a GitHub login whose org/team grants match none of the
allow-list goes through `provisionSubmitter`
([pkg/auth/oidc_service.go](../pkg/auth/oidc_service.go)): the account is
created **active, with no org, no team and no password**. It signs in
successfully, lands in the `RestrictedShell` and sees an empty workspace. No
email is sent, and there is no password to send — the way in is "Continue
with GitHub", full stop. From the outside it is indistinguishable from a
broken access.

**The signature**, read as a whole rather than fact by fact: an ACTIVE
account · an SSO link · no password · an empty roster. Any one of those alone
looks like a misconfiguration; together they name this path. A second tell:
`name` equals the GitHub login verbatim, in the case GitHub spells it — the
fallback used when the GitHub profile carries no display name.

Read it in the studio at **Admin → Users → the account → Access & origin**,
which states all four in one panel, or from the CLI:

```
iterion remote admin users --q <email-prefix>     # or an exact user id
iterion remote admin users get <user-id>
```

`get` returns the account's file: status, last sign-in (empty when it has
never completed one), `has_password`, the SSO links with their subject, and
the orgs and teams it was actually **granted** — not what it could reach.
The distinction matters here: an org admin can reach every team of their org,
and a view that showed reachability would report grants that do not exist.

**The repair** is to place the account, org first — an org membership is the
identity boundary a team grant sits inside, so the reverse order is refused
(422):

```
iterion remote orgs members add <user-id> member --org <org-id>
iterion remote teams members add <user-id> member --team <team-id>
```

The first is **super-admin only** — placing by account id is not the org
admin's right; theirs is the invitation, which names an address its owner
answers at: Org → Members → Invite in the studio, or `orgs invitations
create <email>` from a CLI holding a session credential (the invitation is
a team token, and the personal access token a login stores mints none —
the CLI says so before sending anything). The second stays an org admin's,
its candidates being already in the org.

Or the same two gestures from the drawer. Both write an audit entry
(`org_member.added` / `member.added`) carrying the email and the role.

**Deciding where the account came from**, when the SSO links do not settle
it: password signup (`registerOpen`) **always** creates a personal org. No
personal org ⇒ it was not that path. The direct evidence (`password_hash`,
`oidc_links`) is in Mongo, which is not readable on prod.

One row worth reading closely if you ever see it: a team grant marked **"no
org membership — this grant should not exist"**. The invariant covers the four
ladder roles — viewer through owner each mirror up to an org membership (an
org member: a team rank never makes an org admin) — and
the drawer flags a break rather than smoothing it over. `config_editor` sits
outside it by design: it mirrors to nothing (ADR-078 — an org-member row would
hand it the org roster).

### Moving a repo to another team — what does NOT follow it

There is no transfer route: a repo changes team by `DELETE
/api/teams/<src>/forge/repo-bots/<iid>` then `POST` on the target, which
recreates the webhook and the managed forge secret. That much is automatic —
the `forge_github_*` / `forge_gitlab_*` secret and its `forge_token` binding
are rebuilt on the target team by the provisioner.

**Everything else keyed on `Team.ID` stays behind**, and the launch that needs
it fails with no diagnostic, because a missing binding is indistinguishable
from a feature that was never configured. Measured on a real migration: a repo
kept its `tracker_api_base` / `tracker_user` launch vars — replayed with care —
while the `tracker_token` binding they address stayed on the source team, so
ticket conformance went quiet.

Walk the class before calling a move done:

| Endpoint | Follows the repo? |
|---|---|
| `/forge/repo-bots` | yes — that is the move |
| `/secrets` (`forge_*` managed) | yes, rebuilt by the provisioner |
| `/bots/{bot}/bindings` (`forge_token`) | yes, rebuilt |
| `/secrets` (operator-owned) | **no** |
| `/bots/{bot}/bindings` (`tracker_token`, …) | **no** |
| `/config-shares` · `/schedules` | **no** |
| `/plugin-sources` · `/bot-sources` · `/api-keys` | **no** |
| `sync_issues_enabled` | **no** — not a provisioning field, re-`PATCH` it |

Recreating an operator secret on the target is only correct if it is the SAME
credential: compare the `fingerprint` (and `last4`) the API returns against the
source's before trusting the new binding — a lookalike token authenticates
until it silently does not.

And a source team emptied of repos is not necessarily inert: it may still own
the schedules, config-shares and connections of the bots that were never
repo-scoped. Check `/schedules` and `/config-shares` before treating it as a
shell.
