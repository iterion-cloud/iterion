---
name: senti-config
description: vuln-watch (Senti) workspace configuration — the config file format (sources, alert policy, sinks, labels), the technology inventory format, the two secrets, the state layout, and the schedule recipe for the hourly watch.
---

# vuln-watch workspace configuration

vuln-watch is fully driven by two JSON files in the TARGET workspace
(never by anything baked into the bot): the config (default
`vuln-watch.json`, `--var config_path=` overrides) and the technology
inventory (default `inventory.json`, or the config's `inventory_path`).

## Config format (`vuln-watch.json`)

```json
{
  "github_orgs": ["my-org", "my-other-org"],
  "advisory_feeds": [
    {"url": "https://www.cert.ssi.gouv.fr/alerte/feed/", "kind": "alert"},
    {"url": "https://www.cert.ssi.gouv.fr/avis/feed/", "kind": "advisory"}
  ],
  "epss_threshold": 0.5,
  "dependabot_alert_floor": "exploited",
  "certfr_avis": "observe",
  "inventory_path": "inventory.json",
  "sinks": [
    {"webhook": "mattermost_prod", "channel": "#security-alerts",
     "username": "Senti", "icon_emoji": ":shield:"}
  ],
  "labels": {"projects": "Projets concernés", "fix": "Correctif"}
}
```

- `github_orgs` — org logins whose **Dependabot alerts** are polled
  (lane A), through the iterion server: each org needs a GitHub App
  connection of the team installed on it with security read enabled
  (see "The secret and the grant").
- `advisory_feeds` — RSS/Atom advisory feeds (lane B). `kind: "alert"`
  marks a feed whose publications are BY THEMSELVES an exploitation
  signal (CERT-FR *alerte*); `kind: "advisory"` (or a bare URL string)
  is observe-by-default. When a feed item's `<link>/json/` answers with
  a CERT-FR-shaped document (`cves[]`, `affected_systems[]`), matching
  uses that structured data; otherwise title+summary text.
- `kev_url` / `epss_url` — default to the public CISA KEV catalog and
  FIRST EPSS API (lane C). Set `""` to disable a lane, or point them at
  a mirror.
- `epss_threshold` — EPSS probability at/above which a matched CVE is
  considered exploited (default 0.5). `null` with `epss_url: ""`
  disables the signal.
- `dependabot_alert_floor` — when a NEW Dependabot advisory may alert
  without an exploitation signal: `exploited` (default — never),
  `critical`, or `high`.
- `certfr_avis` — `observe` (default) parks matched non-alert
  advisories in the observation window; `alert` posts them.
- `sinks` — same contract as feed-watch: `webhook` is a NAME looked up
  in the `webhooks` secret (URLs never enter the repo);
  `channel`/`username`/`icon_emoji` are the Mattermost/Slack overrides.
- `labels` — message-wording overrides (any language). Keys and their
  English defaults live in the bot's `plan` node; override any subset.
  Placeholders in braces (`{n}`, `{date}`, `{signal}`, `{source}`,
  `{hours}`, `{last}`, `{pct}`, `{sev}`) are substituted verbatim.
- `github_api_base` — override for GitHub Enterprise (default
  `https://api.github.com`).
- `--var kev_max_age_days=` (default 90) — age belt on the KEV lane: an
  entry catalogued longer ago than this is never treated as fresh,
  whatever the state says. It bounds a lost/corrupted cursor, which
  would otherwise replay the whole catalog in one tick (measured: 83
  alerts from 1675 entries), while leaving a long outage room to catch
  up.

## The alert policy (why your critical did not post)

A matched vulnerability posts immediately ONLY on an exploitation
signal:

- its CVE is in the **CISA KEV** catalog (or a NEW KEV entry matches an
  inventory technology directly),
- it arrived through an **alert-class feed** (`kind: "alert"`),
- its **EPSS** score ≥ `epss_threshold`.

Everything else — ordinary new criticals included — is recorded in a
60-day observation window (`--var observe_window_days=`) and re-scored
every run: the day its signal lights up, it fires ONCE, with a note
saying when it was first observed. That re-fire is the core scenario:
a CVE lands quietly, mass exploitation starts two weeks later, the
alert goes out that hour — not the day the CVE was assigned.

Dedup is by CVE alias set (GHSA↔CVE from the GitHub advisory,
`cves[]` from CERT-FR JSON): the same vulnerability arriving through
two lanes posts once. New repos joining an already-alerted advisory
stay silent (counted in the state).

**Suppression is SCOPED, not global.** A CERT-FR advisory can list
hundreds of CVE ids; marking them all "alerted" outright would silence
every one of them for every *other* project of the inventory. So the
state records which scopes (projects, repos) each CVE has been alerted
FOR, and the same CVE still fires when it later concerns a project that
was never told — including the routine case where a techno-level KEV
alert is followed by the Dependabot unit that names the actual repos
and the fixed version.

**Delivery is all-or-nothing per tick.** The state advances only when
every prepared message reached at least one sink; a rate-limited sink
that drops the third alert of a burst makes the whole tick replay
(at-least-once: a delivered alert may repeat once, which is strictly
better than losing the others).

## The secret and the grant

- `webhooks` — JSON map name → incoming-webhook URL, identical to
  feed-watch's. Read only by the deterministic notify step.
- **The org alerts carry no token in the run.** The manifest declares
  `security_alerts_org: read`, so a **repo-bound schedule** of the bot is
  minted a grant whose bearer (`forge_publish_token`) and endpoint
  (`forge_security_alerts_url`) reach the run as server-minted vars. The
  poll and the version confirmation ask the server for each org's
  Dependabot alerts (kind `org_alerts`); the server reads them through the
  team's GitHub App connection installed on that org with security read
  enabled (`PATCH /api/teams/{id}/forge/connections/{conn_id}` with
  `{"security_read_enabled": true}`), with a token it mints for the call
  and keeps. See docs/forge-security-alerts.md and
  docs/forge-security-read.md. A run without the grant (a local run, a
  launch not bound to a repository) cannot read lane A: a configured org
  then FAILS the run explicitly — never a silent zero-alert. Leave
  `github_orgs` empty for a feed/KEV-only deployment.
- The public advisory database (`/advisories`, version confirmation) is
  read anonymously: no credential is sent to it.

## Inventory format (`inventory.json`)

```json
{
  "generated": {"carto": "2026-06-11", "github": "2026-08-24"},
  "technologies": {
    "metabase": {
      "label": "Metabase",
      "category": "analytics",
      "match": ["metabase"],
      "watch": true,
      "projects": ["domifa"]
    },
    "jwt": {"label": "JWT", "match": [], "watch": false, "projects": []}
  },
  "projects": {
    "domifa": {"name": "DOMIFA", "repos": ["my-org/domifa"], "channel": null}
  }
}
```

- `technologies.<key>.match` — lowercase keywords matched
  **word-boundary** against advisory titles/product lists and KEV
  vendor/product fields. Multi-word phrases allowed ("spring boot").
  Empty list or `watch: false` = inventoried but never matched (keep
  concept-level entries like SQL/JWT from producing noise).
- `technologies.<key>.projects` — project keys this techno serves;
  they MUST exist under `projects` (plan validates).
- `projects.<key>.repos` — `org/repo` full names; lane A joins
  Dependabot repos back to projects through them.
- `projects.<key>.channel` — reserved for future per-project routing
  (null today).

Generate and refresh it with whatever analysis fits the org (the
SocialGouv deployment generates it from the carto reports + a GitHub
org sweep — scripts live in the veille workspace repo, not in the
bot). The file is committed to the workspace repo, so project names
live in that repo's privacy scope and NEVER pass through an LLM (the
workflow has no LLM node — that is a tested invariant).

## State layout (per workspace)

```
<state_dir>/            default .vuln-watch/  (--var state_dir=)
  .lock                 flock serializing state writes
  state.json            seen CVEs/units + per-source cursors + health
  alertlog.jsonl        append-only history of every alert posted
```

Same two options as feed-watch, pick ONE: gitignore the state dir, or
`--var state_commit=true` (required on ephemeral cloud runners — git
is the state store).

**With `state_commit=true` the state lives on the branch
`iterion/state/vuln-watch`**, never on the branch the workspace has
checked out: `plan` copies the branch's files into the state dir, and
`commit_state` commits the state dir on top of what was loaded, in a
private repository under the temp dir, and pushes that one ref (on a
cloud run through the run's git gateway, which allows exactly
`refs/heads/iterion/state/vuln-watch` — manifest `forge.push:
state_ref`). The workspace's index, HEAD and branches are never touched,
so the operator's own checkout is safe. `.state-base` (beside `.lock`)
records the branch commit the state dir holds; neither is ever pushed.
A state committed on the run branch by an earlier version is in the
checkout and seeds the branch on the first run.

Delivery-before-persist: the state only advances after the webhooks
accepted the messages (or nothing needed posting). A failed delivery
replays the same alerts next run (at-least-once, never lost).
`dry_run=true` posts nothing and consumes nothing.

**Bootstrap**: the first run (no state.json) arms every cursor and
alerts NOTHING — the pre-existing backlog is not news. The KEV lane
arms an id SET (not a date): `dateAdded` has day granularity while the
bot ticks hourly, and a date cursor would swallow the rest of the day's
batch. It only ever arms from a catalog that actually loaded, so a KEV
outage during the arming tick cannot blank the catalog.
Verify the wiring with a dry-run after seeding state, not on the
bootstrap tick.

## Scheduling recipe

Hourly watch (the "within the hour" promise), host cron:

```sh
W=/path/to/veille-workspace B=bots/vuln-watch/main.bot
iterion schedule add vuln-watch --cron "17 * * * *" --bot $B --workdir $W \
  --var mode=watch --var state_commit=true
iterion schedule install --tz Europe/Paris
```

Cloud (repo-bound schedule on an ephemeral runner):

```sh
iterion remote schedules create --data '{"bot_id":"vuln-watch",
  "cron":"17 * * * *","repo_url":"https://github.com/my-org/veille.git",
  "repo_ref":"main","vars":{"mode":"watch","state_commit":"true"}}'
```

**A scheduled launch resolves NO connection for its `repo_url`** —
unlike a studio/API launch (which pins a `connection_id` and mints a
fresh managed token), the tick's clone credential comes from the bot's
`forge_token` secret resolution (the runner clones with it; nothing in
the bot reads it): per-bot binding first, else any team
secret *named* `forge_token`. Bind the bot to the forge connection's
MANAGED secret (auto-refreshed hourly; a hand-set `forge_token` team
secret rots and every tick then dies on the clone):

```sh
# secret_id = the connection's forge_github_<conn-prefix> managed secret
# (`iterion remote secrets list` to find its id)
iterion remote bindings vuln-watch create \
  --data '{"secret_id":"<managed-secret-id>",
           "secret_name_for_workflow":"forge_token",
           "allowed_hosts":["github.com"]}'
```

## Troubleshooting

- **Every scheduled tick fails the CLONE: "Invalid username or token.
  Password authentication is not supported for Git operations"** — the
  bot has no `forge_token` binding, so the tick fell back to a stale
  team secret named `forge_token` (manual launches still work: they
  mint through their pinned connection, which masks the gap). Create
  the binding to the connection's managed secret (see the cloud
  scheduling recipe above), then resume one parked run to prove it.
- **Run failed: "no security-alerts endpoint was bound to this run"** —
  `github_orgs` is set and the run holds no grant: launch it from a
  repo-bound schedule (the grant is minted only there), or empty
  `github_orgs`.
- **Run failed: "the server refused to read org X's Dependabot alerts"**
  — the code says why: `security_alerts_org_not_enabled` (no App
  connection of the team installed on that org with security read
  enabled), `security_alerts_org_ambiguous` (two of them),
  `security_alerts_permission_missing` (the installation lacks
  Dependabot alerts read; check the connection's health,
  `missing_security_permissions`).
- **`:warning: source silent` message** — a source has had no
  successful poll for `source_stale_hours` (default 24h). The run log
  (`match_policy` summary) carries the per-source errors.
- **The run FAILS with "NO sinks are configured"** — there were alerts to
  deliver and nowhere to send them. Add a `sinks` entry (or use
  `--var dry_run=true` to preview). Nothing was consumed: the alerts come
  back on the next run. This is deliberately a hard failure — an hourly
  schedule reporting success while delivering nothing is the exact
  silent-green outcome this bot exists to end.
- **Nothing posts, ever** — check the run summary: `alerts: 0 to post,
  N observed` is the policy working (nothing exploited); `BOOTSTRAP`
  means the first tick just armed the cursors; `suppressed` counts
  dedup hits.
- **A newly added org stays quiet on its first tick** — deliberate, and
  only for HISTORY: an org with no cursor hands back its whole OPEN
  backlog, so units that qualify merely through a severity floor are
  observed rather than posted. Backlog units that already carry an
  exploitation signal (KEV / EPSS) DO fire immediately — silencing those
  would be permanent, since the org cursor advances on that same tick. Same rule for any observed unit: the
  re-fire needs a signal that CHANGED since the bot chose silence, not
  one that was already there.
- **Same alert twice** — expected when a delivery partially failed
  (the tick did not consume, so everything replays) or when the tier
  escalated (one re-fire per unit, by design).
- **State pushes conflict forever** — the state dir ships a
  `.gitattributes` marking `alertlog.jsonl` as `merge=union` (two
  runners appending to one branch always conflict otherwise). If a
  rebase still fails, the run fails and its private repository is
  discarded: nothing is stacked, and the next tick reloads the branch.
- **Run failed: "the push of the state to refs/heads/iterion/state/vuln-watch
  was refused"** — git's words follow: on a cloud run the gateway names
  its reason (an untrusted run pushes nothing; the bot's allowance is its
  own state ref only).
