# Secrets reference

**Audience.** Org admins choosing where to store a credential (their
own account, the team, a bot binding) and operators reviewing the
sealing model before opening the platform to multiple tenants.

This page is the **single map** of every secret kind iterion knows. The
engine-side protection layers (placeholders, sink redaction,
TLS-MITM egress) live in [secrets.md](secrets.md); this page is about
**which record stores which value and which run picks it up**.

Diagram: [diagrams/data-model-credentials.md](diagrams/data-model-credentials.md) — the credentials data model (secrets at rest, the sealed bundle, the meters).

## The six kinds at a glance

| Kind | What it carries | Scope | Resolved at | Source of truth |
|---|---|---|---|---|
| **BYOK API key** | LLM provider key (Anthropic, OpenAI, …) | team or user | run launch | [pkg/secrets/byok.go](../pkg/secrets/byok.go) |
| **Generic secret** | arbitrary string (forge PAT, deploy key) | team or user | run launch | [pkg/secrets/generic.go](../pkg/secrets/generic.go) |
| **Bot-secret binding** | policy that names a generic secret for a bot | team only | run launch | [pkg/secrets/bindings.go](../pkg/secrets/bindings.go) + ADR [018](adr/018-bot-secret-binding-egress-enforcement.md) |
| **File secret** (`as: file`) | secret materialised on disk in the sandbox, or in the runner pod when the run is unsandboxed | engine | run launch | [pkg/secrets/files.go](../pkg/secrets/files.go) ([engine layers](secrets.md)) |
| **OAuth-forfait** | Claude Pro / ChatGPT subscription blob | user, team, org tier or platform | run launch | [pkg/secrets/oauth.go](../pkg/secrets/oauth.go) |
| **Tokens** | bearer credentials (`iwh_` / `iap_` / `iag_` / `iar_`) | varies | every request | [pkg/webhooks/token.go](../pkg/webhooks/token.go) · [pkg/pat/pat.go](../pkg/pat/pat.go) · [pkg/auth/password_reset.go](../pkg/auth/password_reset.go) |

## BYOK LLM keys

`ApiKey` records carry a sealed provider key plus the resolution
metadata. Supported providers
([pkg/secrets/byok.go:Provider](../pkg/secrets/byok.go)):
`anthropic` · `openai` · `bedrock` · `vertex` · `azure` · `openrouter` ·
`xai` · `zai` · `moonshot` · `openai_compatible` (a tenant-owned gateway:
the record carries `base_url`, see [ADR-131](adr/131-tenant-gateway-credential.md);
the credential walk seals it with its URL and funds the run's gateway routes with it,
§5).

Scope semantics:

- `ScopeUserID == ""` → **team-scoped**: every team member picks it up.
- `ScopeUserID != ""` → **user-only**: the API list endpoint hides it
  from other team members even though it lives under the same tenant.

Within a `(team, user, provider)` tuple at most one record may carry
`is_default = true`; resolution prefers it. Mark a key default at
create or update; `ClearDefault` is called transparently so the rule
holds.

### Resolution precedence (`pkg/secrets/byok.go:Resolve`)

For each LLM provider the run needs, iterion picks the first match:

1. `key_overrides[provider]` — caller-pinned (the launch payload, the
   webhook's `KeyOverrides`, a trigger subscription's, or a cloud
   schedule's — its own over its integration's).
2. `(team, userID, provider, is_default=true)` — the user's flagged
   default.
3. `(team, userID, provider)` — first match (creation order).
4. `(team, "", provider, is_default=true)` — the team's flagged default.
5. `(team, "", provider)` — first team-scoped match.
6. (no hit) — the publisher's walk goes on to its later tiers
   ([data-model-credentials.md](diagrams/data-model-credentials.md) draws all
   seven) and its fallback door (`acquireDoorGrant`); past them, the runner pod's ambient env: the run is
   queued, not refused. A publish-time refusal is opt-in —
   `ITERION_CLOUD_REQUIRE_LLM_CREDENTIAL`, or a tenant running under
   `llm_fallback: none` — and refuses the launch with `NO_LLM_CREDENTIAL`
   ([cloud-llm-credentials.md](cloud-llm-credentials.md)).

Webhook `key_overrides` is validated up front so a misconfiguration
fails at create time, not at the first inbound delivery (see
[webhooks.md](webhooks.md#key_overrides--pin-a-byok-key-per-webhook)).
The trigger subscription routes validate theirs the same way, against
the `trigger-spine` actor the lanes fire under, and the schedule routes
against `scheduler:<bot_id>`, the identity a schedule's tick fires under.

REST surface: `/api/teams/{id}/api-keys` for team keys,
`/api/me/api-keys` for user keys
([pkg/server/byok_routes.go](../pkg/server/byok_routes.go)). Plaintext
is **write-only** — the listing returns metadata only (`name`,
`provider`, `last4`, `fingerprint`, `is_default`).

## Generic secrets

Same scope semantics as BYOK keys (team or user), no concept of
`is_default` or per-provider uniqueness — operators name them and the
workflow refers to them by name. Stored at `/api/teams/{id}/secrets`
(team) and `/api/me/secrets` (user)
([pkg/server/generic_secrets_routes.go](../pkg/server/generic_secrets_routes.go)).

A workflow declares the names it expects in its `secrets:` block; the
runtime injects placeholders at parse time
([engine layers in secrets.md](secrets.md)), and the publisher
materialises the real value just before the workflow runs. Plaintext is
never persisted on the run; only the sealed bundle is.

## Bot-secret bindings (the policy layer)

A **binding** is metadata, not a secret value: it ties a stored generic
secret to one bot under a name — one the bot's workflow declares in
`secrets:`, or `forge_token` / `gitlab_token` / `github_token`, which the
server resolves itself as a repo-targeted run's clone credential ([ADR 018](adr/018-bot-secret-binding-egress-enforcement.md),
[pkg/secrets/bindings.go:BotSecretBinding](../pkg/secrets/bindings.go)).

Why exist: a synthetic webhook actor has **no user identity** of its
own, so it can't carry user-scoped secrets. A binding gives the
unattended run a deterministic mapping from "the bot needs a
`forge_token`" to "use the team-scoped secret `sec_…`". Personal
(`scope_user_id` set) secrets are deliberately excluded from binding
dereference — a binding is shared org automation policy
([pkg/secrets/bindings.go:bindableGenericSecretForBotBinding](../pkg/secrets/bindings.go)).

### Resolution precedence with bindings (`ResolveGenericWithBindings`)

When the runtime asks for secret `<name>`, iterion picks:

1. **per-run override** — the launch's `SecretOverrides` (a webhook's
   `secret_overrides`, for instance) pinning `<name>` to a stored secret
   id; its `SourceScope` reads `webhook-override`;
2. **user-scoped secret** of that name (if the launching user has one
   — interactive personal opt-in still wins);
3. **bot binding** mapping `<name>` to a stored team-scoped secret
   (the canonical route for unattended / webhook runs);
4. **team-scoped secret** of that name (existing fallback).

Source scope appears on `GenericResolution.SourceScope` so the audit
trail says exactly which tier won.

**A tier that cannot be read ends the name there.** The list is a
fall-through for a candidate that is definitely absent (a binding or an
override whose secret was deleted) or not bindable. A candidate that
exists and cannot be read — a store read that fails, a sealed value that
does not unseal (a corrupt record, a replica on an older key ring) —
resolves the name to nothing: no lower tier stands in for it, least of
all the team's secret of the same name. The launch is then refused, a
required name and an optional one alike, naming the record and the read
error, and an automatic resume is retried: the read may succeed again. A
name whose only candidate stays unreadable, sealed under a retired key,
refuses every launch that declares it: re-seal the record under a live
key, or delete the binding or the pin so the fall-through applies.

### `allowed_hosts` — egress enforcement

A binding's `allowed_hosts` **narrows** the workflow's declared
`secrets.<name>.hosts` (it never broadens it). The publisher carries it
on `RunBundle.GenericSecretHosts`; the runner intersects with the
workflow's hosts in `model.effectiveSecretHosts`; the egress proxy
applies the intersection as the live allowlist.

The effective allowlist
([pkg/backend/model:effectiveSecretHosts](../pkg/backend/model/secretguard.go),
over [`IntersectHosts`](../pkg/secrets/bindings.go)):

- both empty → empty (unrestricted)
- one set, one empty → the set (restriction wins)
- both set, overlapping → their intersection
- both set, disjoint → `[""]`, deny-all (an empty intersection would
  otherwise read as allow-any)

Each entry follows the [host rule](secrets.md#the-host-rule): it names
one host exactly, or a domain's subdomains through an explicit `*.` /
`**.` wildcard, and a binding write with an entry that is no host pattern
is refused (400), naming it. The intersection is literal — byte-identical
strings, case included: a binding host the workflow does not list verbatim
— a subdomain of one included, a wildcard where the workflow names a host
(or the reverse) — drops out of the intersection, and a binding left with
none is deny-all. A `gitlab_pat`
declared with `hosts: ["gitlab.example.com"]` therefore binds usefully
with `allowed_hosts: ["gitlab.example.com"]` and not with
`["*.gitlab.example.com"]`.

REST surface:
`/api/teams/{id}/bots/{bot_id}/bindings`
([pkg/server/bot_bindings_routes.go](../pkg/server/bot_bindings_routes.go)).

## File secrets (`as: file`)

For credentials whose natural form is a file on disk (`kubeconfig`,
cloud SDK config, a deploy certificate), declare the secret with
`as: file` in the workflow. The engine writes the plaintext into a
read-only file inside the sandbox, exposes the path via
`{{secrets.<name>.path}}` (and optionally an env var), and the agent
passes the *path* to its commands — never the bytes.

The mechanism, materialisation paths, `optional: true` semantics, and
driver behaviour (Docker bind-mount vs Kubernetes per-run Secret) live
in [secrets.md → File secrets](secrets.md#file-secrets). This page is
the cloud-side cross-reference: file secrets are sourced through the
**generic secret → binding → workflow secrets:** chain above, so any
file secret declared `optional: true` will pick up a team-scoped
binding seamlessly.

## OAuth-forfait

Per-owner, per-kind (`claude_code` / `codex`), ranked when an owner holds
several — a `credentials.json` / `auth.json` payload
([pkg/secrets/oauth.go](../pkg/secrets/oauth.go)). The publisher
materialises it just-in-time in a per-run `tmpfs` mount on the runner;
the user-facing flow is documented in
[cloud-user.md → OAuth subscriptions](cloud-user.md#4-oauth-subscriptions-claude-promax--chatgpt).

The owner is a user id or one of three reserved keys in the same
namespace: `org:<team id>` — a team-shared forfait, mutated through
`/api/teams/{id}/oauth/…` by a team admin
([pkg/server/oauth_team_routes.go](../pkg/server/oauth_team_routes.go)) —
`orgtier:<org id>` for the org tier (`/api/orgs/{id}/oauth/…`) and
`platform:` for the deployment's own (super-admin,
`/api/admin/llm/oauth/…`). Each is an ordinary record reusing the whole
store / seal / refresh machinery, and the publisher falls back through
them in that order after the run owner's personal one, the mutualised pool
among them
([pkg/server/cloudpublisher/credential_plan.go](../pkg/server/cloudpublisher/credential_plan.go)). A team mapped to a
runner pool, or holding `llm_fallback: none`, walks neither the org tier,
the pool nor the platform.

ToS guard: iterion's in-process `claw` backend refuses to consume the
Claude Code OAuth-forfait blob ([cloud-admin.md
§7](cloud-admin.md)) — the forfait is scoped to the official CLI
only. The `codex` OAuth flow has no equivalent restriction.

## Tokens — what each prefix means

| Prefix | What | Where it lives | Visibility |
|---|---|---|---|
| `iwh_…` | Inbound webhook bearer | `webhook_configs.token_hash` | shown once at create / rotate |
| `iap_…` | Personal access token | `pat.token_hash` | shown once at mint |
| `iag_…` | Agora device token ([ADR-194](adr/194-the-agora-relay-numbers-ciphertext-and-judges-nothing.md)): one device of one account, in one organization; opens `/api/agora/` and nothing else | `agora_devices.token_hash` | answered once to the client, never to the browser |
| `iagc_…` | Approval code the client trades for an `iag_` token, bound to its PKCE challenge | `agora_device_grants._id` (hashed) | shown once; 5 minutes, one use |
| `iar_…` | Password-reset link | `password_resets.token_hash` | sent by email; 60-minute TTL |
| (no prefix) | Refresh token (opaque, 48 bytes: random at login, HMAC-derived at each rotation) | `sessions` (hashed) | the `__Host-iterion_refresh` cookie |
| (no prefix) | Access JWT (HS256) | not stored — signed at issue | the `__Host-iterion_auth` cookie / `Authorization: Bearer` |

The `i…_` tokens above, the `iws_` config-share token
([config-share.md](config-share.md)) and the refresh token use the same
primitive ([pkg/auth/password.go:GenerateRandomToken](../pkg/auth/password.go)
+ `HashRefreshToken`): random bytes URL-safe-encoded — 32 for the prefixed
tokens and codes, 48 for the refresh token, whose rotation successors are HMAC-derived
from the presented token rather than drawn
([ADR-156](adr/156-bearer-token-hashing-doctrine.md), clause 3) — and the
prefix is recognisability for humans. The hash on disk is the hex SHA-256 of
the plaintext, **unsalted**: the token carries at least 256 bits an attacker
cannot predict, so a salt (a defence for low-entropy inputs such as
passwords, which use argon2id) adds nothing, and a dump of the hashes yields
no token. PAT, Agora device, webhook and config-share
verification compares the hashes in constant time; refresh, reset and
invitation resolve the row by its unique `token_hash` index. The doctrine
and its scope are [ADR-156](adr/156-bearer-token-hashing-doctrine.md).

The reset and PAT TTLs are platform-level: reset is hard-pinned at
60 minutes
([pkg/auth/password_reset.go:ResetTokenTTL](../pkg/auth/password_reset.go));
PATs cap at `ITERION_PAT_MAX_TTL` (unset = `2160h`, 90 days; `none` = no
ceiling; an invalid or non-positive value refuses to start the server): every
mint is clamped to the ceiling
([pkg/server/pat_routes.go:clampPATExpiry](../pkg/server/pat_routes.go)), and
every use refuses a token older than the ceiling from its `created_at`, those
minted before the ceiling was set included
([pkg/pat/pat.go:Token.Usable](../pkg/pat/pat.go)). Agora device tokens live
`ITERION_AGORA_TOKEN_MAX_TTL` from the approval that gave them, read the same
way: `2160h` unset, `none` for no limit, checked at every use.

## The sealing model

Everything that lives at rest as "sealed" goes through
`secrets.Sealer` — an AES-256-GCM AEAD wired from `ITERION_SECRETS_KEY`
at boot ([pkg/secrets/sealer.go](../pkg/secrets/sealer.go)).

Wire format (single-byte versioned for forward compatibility):

```
v1: 0x01 | nonce(12) | ciphertext+tag
```

The AAD ("authenticated additional data") binds each sealed blob to its
intended record so a sealed bundle cannot be silently transplanted:

| Record | AAD |
|---|---|
| `api_keys.sealed_secret` | `api_key:<id>` |
| `generic_secrets.sealed_secret` | `generic_secret:<id>` |
| `oauth_credentials.sealed_payload` | `oauth:<user_id>:<kind>` |
| `webhook_configs.hmac_secret_sealed` | `webhook_hmac_secret:<webhook_id>` |
| `run_secrets.sealed_bundle` | `run_secrets:<tenant_id>/<runner_pool>/<run_id>` (records with a `key_id`; the pool segment is empty for shared-fleet runs) — legacy id-less records keep `run_secrets:<run_id>` |
| `users.password_hash` | `iterion/password-hash/v1:<user_id>` — the Argon2id PHC string, stored as `$iterion-sealed$v=1$<key id>$<sealed>` once sealing is armed (a bare PHC string before); the key id names the ring key that sealed it |

`ITERION_SECRETS_KEY` — or the `ITERION_SECRETS_KEYS` ring — is required
at boot by the cloud SERVER, which refuses to start without key material
(`openssl rand -base64 32` → exactly 32 raw bytes). It seals and opens the at-rest records; a runner pod needs none
to open a current (`dek`) bundle but still wants it for the pre-DEK cohorts
and for its mid-run re-reads (see [Run bundles: no key to
rotate](#run-bundles-no-key-to-rotate)), and where a deployment mounts it,
both pods must agree on it.

Deploy ordering: roll the RUNNERS before or atomically with the servers.
The wire schema pins it — a consumer refuses a `RunMessage` outside
`queue.MinSchemaVersion`–`queue.SchemaVersion` at the schema check, so a
server-first deploy that raises `queue.SchemaVersion` makes every new
publish bounce.

### Rotating `ITERION_SECRETS_KEY` — current state

Rotate through the ring
([below](#rotating-the-at-rest-key--the-ring), [cloud-admin.md §8](cloud-admin.md)):
a single `ITERION_SECRETS_KEY` is the ring entry `default`, so the first
ring is `ITERION_SECRETS_KEYS="default=<old b64>,<new_id>=<new b64>"`.
Records sealed under `default` keep opening while it stays in the ring;
`iterion migrate password-hashes [--apply]` reports and re-seals the
password hashes, and there is no re-seal tool yet for the other at-rest
records (they re-seal when rewritten).

Replacing the key outright — the old one gone from the ring — is the
destructive path: every sealed blob becomes unreadable the moment the new
key takes over, and every sealed account password with it (recovery: the
declared bootstrap admin password — `ITERION_BOOTSTRAP_ADMIN_PASSWORD` with
`ITERION_BOOTSTRAP_ADMIN_EMAIL`, both set — then password resets by email —
[cloud-admin.md §2](cloud-admin.md#2-required-secrets-at-boot)). A key
believed lost is first read back from any server pod (or main-deployment
runner pod; pool runner pods hold no key ring) still running, before
anything restarts
(`iterion migrate password-hashes --export-key <id>` run in the pod, redirected to a private file — the command is in [cloud-admin.md §2](cloud-admin.md#2-required-secrets-at-boot)),
checked against its pin with the report, and put back into the Secret. The
new key takes a **new id** through the ring — `ITERION_SECRETS_KEYS="<new id>=<key>"`
with `ITERION_SECRETS_KEY_ID=<new id>` — never a new bare
`ITERION_SECRETS_KEY`: that is the id `default`, pinned to the old key
([the key id pins](#the-key-id-pins)), and every server would refuse to
boot, its error naming the ring form. `ITERION_SECRETS_KEY_ID` does not
apply to a bare `ITERION_SECRETS_KEY` (it is ignored without
`ITERION_SECRETS_KEYS`): renaming the bare key would move the records
sealed under `default`. The old key's pin stays: found again, the key goes
back into the ring under its own id, alongside the new one, and opens what
it sealed. For the blobs:

1. Have all users re-paste their API keys + OAuth blobs through the UI.
2. Drop the `api_keys`, `generic_secrets`, `oauth_credentials`,
   `bot_secret_bindings`, `run_secrets`, `webhook_configs.hmac_secret_sealed`
   (or wait for users / admins to overwrite their entries).

Phase G in the public roadmap will add envelope encryption (master key
in KMS, per-tenant DEKs) so rotation becomes a single update.

### Run bundles: no key to rotate

Since ADR-123 a run bundle seals under a fresh 32-byte per-run DEK
that travels in the queue message (`BundleDEK`) — on its pool's stream,
or on the shared `iterion.queue.runs` for a run with no pool. A parked
message keeps it on the dead-letter stream (seven days by default), and the
super-admin dead-letter peek returns that payload with only its vars
redacted. No platform key material is needed to open a bundle. There is nothing to
rotate: every bundle already has its own key, and the ring is out of
the run path. Runner pods need no auth secret to open a current bundle;
a deployment may keep one during the transition window (it opens bundles
published before the DEK rollout, until the 24 h TTL clears them) — and
the runner's mid-run re-reads of at-rest records still want one: with no
sealer the 5-minute file-secret refresh fails every tick and the
git-credential rotation never starts, so a long run pushes with the
token it was launched with.

### Rotating the at-rest key — the ring

The ring (`ITERION_SECRETS_KEYS` + `ITERION_SECRETS_KEY_ID`) covers
`api_keys`, `oauth_credentials` and `generic_secrets` — the records
that carry no key id and seal under the ring's current key — and the
account password hashes, which name theirs. A single `ITERION_SECRETS_KEY`
is the ring entry `default`. Rotate in two restarts:

1. **Add** the new key to every server's ring, the old one still current:
   `ITERION_SECRETS_KEYS="default=<old b64>,<new_id>=<b64>"` (or
   `<old_id>=…` for a ring already named) and `ITERION_SECRETS_KEY_ID` the
   old id. Restart every server and runner pod — the runner holds the
   same ring to open the at-rest records it reads during a run: the
   credential pool's API keys and OAuth records, the generic secrets, and
   any run bundle sealed before per-run keys (ADR-123; a bundle sealed
   since opens under its own per-run key) — each now opens what the new
   key will seal.
2. **Switch** `ITERION_SECRETS_KEY_ID="<new_id>"`, restart. Opens fall
   back across the whole ring, so records sealed under the old key keep
   working while it stays; they re-seal under `<new_id>` only when
   rewritten (a re-paste, a refresh-worker rewrite, a publisher grant).
3. **Retire** the old key from the ring once every at-rest record has been
   rewritten or re-pasted, once `iterion migrate password-hashes` exits 0
   and counts no password hash under it (`--apply` re-seals them), and
   once every live server records the new id as current (the same report
   lists them). A record whose key is gone refuses with authentication
   failure. Keep the retired key offline while any archive sealed under it
   is retained (13 months in the cold tier,
   [cloud-backup.md](cloud-backup.md)): its restore puts the key back in
   the ring **alongside** the key that replaced it — never instead of it,
   the current key unchanged — then runs `iterion migrate password-hashes
   --apply`.

Password hashes are sealed once the `password-hash-sealing` migration has
an apply recorded and each server pod has armed sealing (deploy everywhere,
apply the step, each pod arms within one `ITERION_PASSWORD_HASH_ARM_POLL`;
before that they stay unsealed so a rollback stays possible —
[cloud-admin.md §2](cloud-admin.md#2-required-secrets-at-boot)). A hash
sealed under the old key opens while it stays in the ring (under its own
id, or under any other id holding the same key) and is re-sealed under
`<new_id>` at the account's next sign-in or by `iterion migrate
password-hashes --apply`, which counts each hash under the ring key that
actually opens it, whatever key it names. A hash no ring key opens refuses
the sign-in until the account resets its password. The re-seal and the
sealing step compare every key of their ring with every live server's, as
recorded in `secrets_key_checks` (a check value — HMAC-SHA-384 of a fixed
label under the key — per key id, refreshed every minute, stamped by the
database's clock): they refuse when a live server does not hold their
current key the same and current, holds another key under an id they
hold, or holds a key id they lack
([cloud-admin.md §2](cloud-admin.md#2-required-secrets-at-boot)). The
report alone (no `--apply`) is never refused by that comparison. A run
refused before it read the hashes prints no count, and its `--json` carries
the refusal as `error`. A server arms sealing once every live server holds
its current key the same; a divergence on another key id is logged at
error, once each time what differs changes, and does not hold back the
arming.

### The key id pins

A key id names one key forever (the pins below need MongoDB as a replica
set, as every cloud deployment does: a boot whose ring is pinned already —
every restart of an unchanged fleet — only reads them, from the primary at
a majority read concern — falling back to a local read when the majority
read does not answer within 2 s (a primary elected while the set cannot
commit at majority), the one case where a pin a later failover rolls back
can be read; a
boot that pins a new id writes it in a transaction a majority of the set
must acknowledge within 30 s, else the boot fails naming the missing
majority — a primary-secondary-arbiter set with its secondary down boots
its unchanged fleet, and refuses a new key id until the secondary is back;
`ITERION_SECRETS_KEY_PIN_WRITE_TIMEOUT` raises that bound and
`ITERION_SECRETS_KEY_AGREEMENT_TIMEOUT` the 30 s of every other operation
of the agreement, [cloud-admin.md §2](cloud-admin.md#2-required-secrets-at-boot)).
`secrets_key_pins` holds, per key id, the
check value of the first key seen under it (`_id` the key id, `check`,
`pinned_at`): written insert-only, in a transaction, at boot by a server
whose ring matches every pin, for its ids not pinned yet — a refused ring
pins nothing — never updated, never aged out, and restored with the backups
([cloud-backup.md](cloud-backup.md) — unlike `secrets_key_checks`, which a
restore drops). Every process that seals compares every id of its ring with
the pins: a server whose ring holds another key under a pinned id **refuses
to boot** naming the id (a Secret mistyped under an id already pinned
crash-loops rather than sealing hashes no other server opens). A new id is
pinned to the first key a server boots with under it, whatever that key
is: the pins tell keys apart, never which one the operator meant. A running
server whose ring stops matching (pins restored from elsewhere)
closes its seal gate — new passwords are refused
(`ErrPasswordSealRefused`), nothing is sealed at sign-in — and does not arm,
and the sealing step and `iterion migrate password-hashes` refuse. The
liveness agreement above still decides the arming and the retirement
("every live server holds my current key"); it no longer has to catch a
mistype. A rotation's new key, and a lost key's replacement, take a **new
id** through the ring, never a reused one nor a new bare
`ITERION_SECRETS_KEY` (the id `default`); a refused boot is fixed by
putting the pinned key back under its id. **A pin is never deleted**: a
mistyped key that got pinned stays in the ring under its id (it opens what
it sealed), the intended key takes a new id, and the mistyped id is retired
once the report counts nothing under it — its pin stays
([cloud-admin.md §2](cloud-admin.md#2-required-secrets-at-boot), which also
shows how to check a key against its pin with the report, without booting
a server).

A key leaves a server's ring only through the documented retirement
(cloud-admin.md §8, step 3): once armed, a new password is sealed under the
server's current key as soon as its ring matches the pins, without waiting
for the live servers' agreement, so a server whose ring dropped a key the
others still seal under would seal hashes they cannot open.

The per-run AAD (`tenant/pool/run`) also makes a bundle
undecryptable outside its own identity context — a record ref served
across tenants yields authentication failure, not credentials.
