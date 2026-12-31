# Forge security-read — org-wide Dependabot alerts for bots

The security-read flow gives a bot read access to a GitHub org's
**Dependabot alerts** without any long-lived credential: the forge
GitHub App mints short-lived `vulnerability_alerts:read` installation
tokens and iterion maintains them in a well-known team secret the bot
reads. Built for [`bots/vuln-watch`](../bots/vuln-watch/) (Senti), which
since 0.2.0 holds no token and reads the alerts through the server instead
(`security_alerts_org`, kind `org_alerts`, through the same opted-in
connection); a tool-only bot can still declare the secret.

## The contract: the `dependabot_tokens` secret

One team generic secret named **`dependabot_tokens`**
(`forge.SecurityReadSecretName`), plaintext = a JSON map of lowercase
org login → token:

```json
{"socialgouv": "ghs_…", "dnum-socialgouv": "ghs_…"}
```

`"*"` is accepted as a fallback key for every org.

**In the cloud, only the map iterion maintains reaches a run.** The launch
vetter serves `dependabot_tokens` only when it is the team secret the
security-read flow created, resolved at team tier, and only to a workflow
with no model-driven node (vuln-watch has none). A hand-set map of PATs, or
a user-scoped secret of that name, refuses the launch
(`ErrRunForgeCredentialRefused`; [secrets.md](secrets.md)). A bot can read
an organization's alerts without holding any token at all: declare the
`security_alerts_org` scope and read them through the server
([forge-security-alerts.md](forge-security-alerts.md#an-organizations-dependabot-alerts-kind-org_alerts)).
A local or desktop run still fills the secret by hand.

Mind which store you write, they are different secrets:

```sh
# CLOUD (a team secret, what a cloud run resolves):
iterion remote api POST /api/teams/<team-id>/secrets \
  --data '{"name":"dependabot_tokens","value":"{\"my-org\":\"github_pat_…\"}"}'

# LOCAL / desktop runs only (~/.iterion/secrets.json). The value never
# rides argv — it comes from stdin, --from-env, or a masked prompt:
printf '{"my-org": "github_pat_…"}' | iterion secret set dependabot_tokens --kind json
```

`--kind json` names the shape so the ingestion gate checks the right
one: a JSON credential document legitimately carries the spaces and
newlines a bare token may not, and a truncated paste is refused here
rather than discovered as a 401 in the middle of a poll.

A consuming bot mounts it `as: file` and reads it only in a
deterministic step (a workflow with a model-driven node is refused it).

## The App-managed path (cloud)

Permission model — mirrors the delivery-permissions opt-in
([pkg/forge/github/app_client.go](../pkg/forge/github/app_client.go)):

- `SecurityReadInstallationPermissions()` =
  `{vulnerability_alerts: read, metadata: read}` — a separate profile,
  never folded into the runtime forge token (which stays repo-narrowed
  Contents/PR/etc.). Alert data names every vulnerable dependency of
  every repo, so only this dedicated token ever carries the grant.
- New Apps request it when created with
  `AppManifestOptions.AllowSecurityRead`.
- Existing Apps: add **"Dependabot alerts: Read-only"** in the App's
  settings on GitHub (Permissions & events), then **an org admin
  approves the pending permission request on every installation**
  (org Settings → GitHub Apps → the App → Review request).

Per-connection opt-in — nothing mints until a team admin enables it on
the github_app connection:

```sh
iterion remote api PATCH /api/teams/<team>/forge/connections/<conn_id> \
  --data '{"security_read_enabled": true}'
```

The enable endpoint mints **immediately**: a missing grant answers
`422` with the remediation named, and nothing is persisted — you learn
on the spot, not at the next hourly run. From then on the forge
[RefreshWorker](../pkg/forge/refresh.go) re-mints the org's token in
the same cycle that rotates the connection's forge token (both are
~1h installation tokens) and merges it into `dependabot_tokens` under
the installation's org login. Disabling removes the org's entry (and
deletes the secret when the map empties).

The mint writes only into the `dependabot_tokens` secret it created
itself. If the team holds another secret of that name — a hand-set map,
or any secret renamed to it — the enable endpoint and the worker refuse
to mint into it (`ErrSecurityReadForeign`), naming the secret: delete or
rename it to let iterion maintain the map, or keep the hand-set map and
leave security read disabled. One team fills the map by hand or by the
App flow, not both.

Multiple orgs = one connection per org (a GitHub App is installed per
org), each opted in; the worker merges them all into the one secret.

### The coverage trap, and the watch-only App

The org-wide alerts endpoint returns **only what the installation can
see**. An App installed on *selected* repositories therefore yields
alerts for those repositories alone — silently, with no error and no
partial-coverage warning. Org-wide coverage means installing on **All
repositories**.

That is a problem for the ordinary forge App, which holds
`contents:write` (and, when opted in, `administration:write`): widening
it to every repository of an org to gain read access to alerts grants
write on every repository as a side effect.

The **watch-only App** exists for exactly this. It is built from a
manifest that *replaces* the runtime baseline instead of adding to it —
`metadata:read` + `vulnerability_alerts:read`, nothing else — so it is
safe to install on All repositories:

- Studio: Integrations → connect → *Create your GitHub App* → check
  **"Watch-only App (Dependabot alerts, read)"**. The write-grant
  checkboxes disappear; the App is named `iterion-watch-<id>` so its
  shape is legible on the org's Apps list.
- API: `POST /api/teams/{id}/forge/oauth-apps/github-manifest` with
  `{"security_read_only": true}`.

Its connection is stamped `purpose: "security_read"`
([pkg/forge/types.go](../pkg/forge/types.go)), which is what keeps it
out of every runtime path. Three consequences worth knowing, because
each one would otherwise be a silent failure:

- **The refresh worker never mints a runtime token for it.** That mint
  would request permissions the App was deliberately never granted →
  `422` → the connection is marked degraded → its security-read entry is
  *withdrawn*. A watch-only connection would destroy the token it exists
  to supply, about an hour after being wired. Its whole refresh is the
  security mint, and it is re-armed from **that token's own expiry** —
  there is no runtime token to date the sweep from.
- **The publish resolver skips it.** `forgeConnectionForPR` otherwise
  falls back to "the first team connection on this forge host", and a
  review posted through a watch-only connection would `403`.
- **Its health view does not report the absent delivery grants.** They
  are the point, not a defect.

The role is inherited from the App record, never inferred from the
granted permissions: a runtime App an owner narrowed by mistake must
read as broken (degraded, with a reason), not quietly re-label itself
watch-only and stop doing its job.

The per-connection opt-in still applies — creating a watch-only App does
not by itself mint anything; PATCH `security_read_enabled` as above.

## Health and diagnostics

- `GET /api/teams/{id}/forge/connections/{conn_id}/health` reports
  `security_read_enabled` and `missing_security_permissions` (names
  `vulnerability_alerts` when the installation never approved it; the
  fix is the `manage_install_url` page).
- A failing hourly re-mint surfaces as one server warn per refresh
  cycle (`forge: security-read mint for connection …`) — it never
  blocks the connection's own forge-token refresh.
- Bot side: vuln-watch fails its run explicitly when a configured org
  has no usable token, and names the org + both remediation paths
  (App opt-in / hand-set PAT). A 401/403 from GitHub names the token
  rotation.

## Verification checklist (first wiring)

1. App settings carry "Dependabot alerts: Read-only"; each org
   approved the pending request (installation page shows it granted).
2. The App is installed on **All repositories** of the org — the
   org-level alerts endpoint reads across the installation's repo
   scope, and a partial install silently narrows what Senti sees.
3. `PATCH …/connections/{id}` with `{"security_read_enabled": true}`
   answers 200 (a 422 names the missing grant).
4. Probe the endpoint with the minted map (from a run, or a PAT):
   `GET /orgs/<org>/dependabot/alerts?per_page=1` → 200.
5. Launch vuln-watch with `--var dry_run=true` and read the prepared
   messages in the run artifacts.
