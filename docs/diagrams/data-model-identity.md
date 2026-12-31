# Data model — identity and tenancy

A team id is the tenant of almost every resource an iterion deployment stores, a team belongs to at most one org, and the credentials a person signs in with all hang off a single user row.

> Drawn from the code at commit `98787101a` (branch fix/org-tree-errors-1668, on v3.276.0); how this page is kept true: [README](README.md).

## Block 1 — Who is who

```mermaid
erDiagram
    orgs {
        string _id PK "the org id"
        bool personal
        string status "e.g. active, suspended, read_only or pending_deletion"
        string migrated_from_team_id FK, UK "teams._id"
        int monthly_run_quota
        object credential_audience "{teams[], all_teams}"
    }
    teams {
        string _id PK
        string org_id FK "orgs._id"
        bool personal
        string status
        string runner_pool UK "a platform_settings runner_pools name"
        string llm_fallback "empty or 'platform'; 'none'"
        string run_visibility "empty or 'org' (ADR-148)"
    }
    users {
        string _id PK
        string email UK
        string[] email_history UK "every address held, current included - one account each until its erasure"
        string password_hash "Argon2id, sealed once armed"
        string status "active, disabled or pending_password_change"
        bool is_super_admin
        string default_team_id FK "teams._id"
        string[] github_orgs
    }
    org_memberships {
        ObjectId _id PK "the identity is {user_id, org_id}"
        string user_id FK "users._id"
        string org_id FK "orgs._id - the tenant of this row is an ORG"
        string membership_id "drawn once, kept until the row is deleted"
        string role "e.g. member, admin or owner"
    }
    memberships {
        ObjectId _id PK "the identity is {user_id, team_id}"
        string user_id FK "users._id"
        string team_id FK "teams._id - the tenant of this row is a TEAM"
        string role "viewer, member, admin, owner, plus config_editor"
        string source "empty, github_sso, oidc_sso"
    }
    invitations {
        string _id PK
        string team_id FK "teams._id"
        string email
        string role
        string token_hash UK "SHA-256 of the bearer token"
        datetime expires_at
    }
    oidc_links {
        ObjectId _id PK "the identity is {provider, provider_user_id}"
        string provider "github, google, sso, or 'oidc-org-<provider id>'"
        string provider_user_id "the IdP subject"
        string user_id FK "users._id"
        string session_lineage "the session that linked it from the account settings - absent for a link an SSO sign-in wrote"
    }
    teams }o--o| orgs : "org_id - empty only on legacy pre-org rows"
    orgs |o--o| teams : "migrated_from_team_id"
    org_memberships }o--|| users : "user_id"
    org_memberships }o--|| orgs : "org_id"
    memberships }o--|| users : "user_id"
    memberships }o--|| teams : "team_id"
    memberships }o..o| org_memberships : "no field: e.g. the SSO and invitation-accept paths mirror it, skipping config_editor"
    invitations }o--|| teams : "team_id"
    invitations }o..o| memberships : "team_id and, once accepted, accepted_by - the membership's {team_id, user_id}; {team_id, email} is not unique, so several invitations may map to one membership"
    oidc_links }o--|| users : "user_id"
```

- `teams._id` is the tenant, not `orgs._id`. Plenty of rows key on the org instead.
- `memberships.role` is not a five-rung ladder. `config_editor` ranks 0, so `AtLeast` places it nowhere.

## Block 2 — How a credential is born and dies

```mermaid
erDiagram
    users {
        string _id PK
        string status "e.g. disabled, pending_password_change"
    }
    sessions {
        string _id PK "uuid"
        string user_id FK "users._id"
        string token_hash UK "SHA-256 of the refresh token"
        object assurance "verified proofs carried on rotation"
        object proof_stamp
        datetime expires_at
        datetime revoked_at
        datetime delivered_at "when the token was first handed out - a root at its login, a successor when a refresh claims it; absent on a successor handed to nobody"
        string rotated_from "sessions._id of the session a rotation replaced"
        string lineage "sessions._id of the lineage's root - the root's own id, copied by every successor - absent on a row written before lineages, its own root"
        int generation "the account's session generation the lineage's login was born under - absent means 0"
        string rotation_nonce "set with revoked_at by the rotation that retired it"
        string rotation_kid "the signing key id the successor was derived under"
        string successor_hash "SHA-256 of the successor token"
        string rotation_ua "the client the rotation was for - the successor records it"
        string rotation_ip "the client the rotation was for - the successor records it"
    }
    session_revocations {
        string _id PK "family: lineage:<root session id>|account:<users._id>"
        string user_id FK "users._id - both families"
        int generation "account: raised by every revoke-all"
        datetime revoked_at "lineage: the revocation - account: the latest revoke-all"
    }
    password_resets {
        string _id PK "uuid"
        string user_id FK "users._id"
        string token_hash UK "SHA-256 of the 'iar_' token"
        datetime expires_at
        datetime consumed_at
    }
    personal_access_tokens {
        string _id PK
        string user_id FK "users._id"
        string token_hash UK "SHA-256 of the 'iap_' bearer"
        string fingerprint
        object assurance
        object proof_stamp
        int token_floor
        int token_revocation_floor
        string team_id FK "teams._id"
        datetime expires_at
        datetime revoked_at
    }
    agora_devices {
        string _id PK "the device id, 32 hex digits"
        string user_id FK "users._id"
        string org_id FK "orgs._id"
        string label
        string token_hash UK "SHA-256 of the 'iag_' bearer"
        string membership "org_memberships.membership_id, at the approval"
        object assurance
        object proof_stamp
        int token_floor
        int token_revocation_floor
        datetime issued_at "of the current token"
        datetime revoked_at
    }
    agora_device_grants {
        string _id PK "SHA-256 of the 'iagc_' code"
        string device_id "the device to create or renew"
        string user_id FK "users._id"
        string org_id FK "orgs._id"
        string challenge "PKCE S256"
        datetime expires_at
    }
    agora_logs {
        string _id PK "32 hex digits, drawn by the relay"
        string org_id FK "orgs._id"
        string audience "members, organisation or directory"
        string request "digest of the device and its request"
        object places "an ARRAY of {account, membership, role}"
    }
    agora_entries {
        ObjectId _id PK "the identity is {log, number}"
        string org_id FK "orgs._id"
        string log FK "agora_logs._id"
        int number "from 1, without a hole"
        int change "the last group change at or before it"
        bool closing "the row after which nothing is appended"
        object body "ciphertext, device, kind and time - unset by the retention"
    }
    agora_key_packages {
        string _id PK "digest of the device and the package"
        string org_id FK "orgs._id"
        string account FK "users._id"
        string device FK "agora_devices._id"
        string membership "org_memberships.membership_id"
        string taken_by "the request an ordinary package was spent on"
        int expires "in seconds"
    }
    agora_key_handouts {
        string _id PK "digest of the asking device and its request"
        string org_id FK "orgs._id"
        string package FK "agora_key_packages._id"
        int expires "in seconds"
    }
    agora_volumes {
        string _id PK "the org, then the account or nothing"
        string org_id FK "orgs._id"
        string account FK "users._id - its share of the directory"
        int bytes
    }
    oidc_states {
        string _id PK "the opaque 'state' parameter"
        string pending.codeverifier
        string pending.agentbinding
        string pending.tenantid FK "teams._id - the org's primary team"
        string pending.orgproviderid FK "org_sso_providers._id"
        string pending.linkuserid FK "users._id"
        datetime expires_at
    }
    desktop_sso_tickets {
        string _id PK "SHA-256 of the random ticket - never the ticket"
        string pending.user_id FK "users._id"
        object pending.primary "proof re-evaluated at redemption"
        string pending.root.id "the lineage the session will be born under"
        int pending.root.generation "the account session generation the callback read"
        string pending.preferred_team FK "teams._id - the landing team the login resolved"
        datetime expires_at
    }
    ws_tickets {
        string _id PK "the random ticket"
        string identity.userid FK "users._id"
        string identity.teamid FK "teams._id"
        string identity.role
        string identity.kind "always empty here"
        datetime expires_at
    }
    sessions }o--|| users : "user_id"
    sessions |o--o| sessions : "sessions.rotated_from - the successor names the session its rotation retired"
    sessions }o--o| sessions : "sessions.lineage - every session of a lineage names its root, the root itself included"
    session_revocations }o--|| users : "user_id"
    session_revocations |o..o{ sessions : "_id lineage:<sessions.lineage> covers every session of the lineage - the account row covers every session of a lower generation"
    email_changes {
        string _id PK "users._id - one pending change per account"
        string user_id FK "users._id"
        string from_email "the address the change replaces - the commit's IfEmail"
        string to_email "the address the link was sent to"
        string token_hash UK "SHA-256 of the 'iae_' token"
        datetime expires_at
        datetime consumed_at
    }
    password_resets }o--|| users : "user_id"
    password_resets |o..o{ sessions : "no field: Consume then RevokeUserSessions by user_id"
    email_changes |o--|| users : "user_id"
    email_changes |o..o{ password_resets : "no field: a confirmed change deletes the account's resets"
    personal_access_tokens }o--|| users : "user_id"
    agora_devices }o--|| users : "user_id"
    agora_devices }o--|| orgs : "org_id"
    agora_device_grants }o--|| users : "user_id"
    agora_device_grants }o--|| orgs : "org_id"
    agora_device_grants |o..o| agora_devices : "device_id"
    agora_logs }o--|| orgs : "org_id"
    agora_logs }o..o{ users : "places.account"
    agora_entries }o--|| agora_logs : "log"
    agora_key_packages }o--|| agora_devices : "device"
    agora_key_packages }o--|| users : "account"
    agora_key_handouts }o--|| agora_key_packages : "package"
    agora_volumes }o--|| orgs : "org_id"
    agora_volumes }o--o| users : "account"
    oidc_states }o--o| users : "pending.linkuserid"
    oidc_states |o..o| desktop_sso_tickets : "no field: a desktop flow mints the ticket at callback"
    ws_tickets }o--|| users : "identity.userid"
```

- The access JWT is not a document and is absent here on purpose. `sessions` holds refresh-token hashes, lineage and proof metadata.
- Untagged Go structs are stored LOWERCASED with no underscores — so the embedded names above are the real query keys.
- Single use is a store primitive, not a flag. `oidc_states`, `desktop_sso_tickets` and `ws_tickets` redeem through `FindOneAndDelete`. `sessions` and `password_resets` instead compare-and-set `revoked_at` / `consumed_at`.
- A refresh retires its session in the compare-and-set that records the rotation — `rotation_nonce`, `rotation_kid`, `successor_hash`, `rotation_ua`, `rotation_ip` — with `revoked_at` stamped by the database's clock (`$$NOW`), and the successor names it in `rotated_from` and copies its `lineage` and `generation`. `revoked_at` is written once: a sign-out or a revoke-all never moves it — their pass writes only the live sessions it covers, and a retired session keeps its rotation record, whose successor the revocation's record refuses at its delivery — so a session revoked with no rotation record was signed out, or revoked with its lineage or its account, while it was live. A successor is handed out once the refresh that writes it has checked it and claimed it (`delivered_at`, stamped once and only on a session not revoked); no refresh deletes a session it wrote, and a successor never claimed was handed to nobody, so its predecessor's next presentation completes it. `sessions` stores no refresh token, only hashes: the successor is re-derived from the token a client presents. `desktop_sso_tickets` rests no credential either ([#2635](https://github.com/iterion-cloud/iterion/issues/2635)): the callback DEFERS the login — the ticket's payload is the account, the lineage the session will be born under and the landing team, keyed by the ticket's SHA-256 — and the session is minted at redemption, so no refresh token exists while a ticket waits and an unredeemed one leaves no session behind.
- A lineage is one login's sessions: the root `IssueSession` writes and every successor rotated from it, all naming the root's id in `lineage`. A sign-out and reuse detection revoke one lineage (`RecordLineageRevocation`, then `RevokeLineageSessions`), "sign out everywhere" every session of the account (`RecordAccountRevocation`, then `RevokeAccountSessions`). Each first records itself in `session_revocations` — the lineage row, or the account row's `generation` raised — which is its commit point; its pass then revokes the live sessions it covers, after the answer, reading them through the `user_live` and `user_lineage_live` indexes, never the retired history; and every successor is checked against those rows before it is delivered and again once it is claimed (`SessionRevoked`): a successor written after the pass ran is covered by the row written before it. No row of `session_revocations` is ever reaped — a lineage's row covers a session its pass did not reach for as long as that session lives, whatever refresh TTL it was written under — so a restore of `sessions` brings `session_revocations` with it. A row with no `lineage` was written before lineages were recorded: it is its own root, every write that touches it stamps one, and a retired one presented again names no family, so its reuse revokes the account.
- `agora_devices` has no TTL index: a revoked device keeps its row until its account is erased or its org purged. `agora_device_grants` lives minutes, and an exchange deletes the row it takes.
- The five collections of the Agora relay have no TTL index either: an hourly pass empties `agora_entries` (it unsets `body`; the row stays as long as its log, whose numbers it guards) and deletes the packages and handouts that expired. Their reads and writes ask for a majority, whatever the client's defaults.
- `personal_access_tokens` has no TTL index and no `tenant_id`: rows survive expiry and revocation for audit, and the hash IS the credential.
- An `oidc_links` row linked from the account settings records the lineage of the session that linked it (`session_lineage`); a row an SSO sign-in wrote itself — the account's sign-up through the IdP, its first SSO sign-in — and a row written before links recorded it carry none. "Sign out everywhere" and an admin disable delete every row that carries one (`DeleteSessionOIDCLinks`), a reuse detection the rows of the reused lineage; a sign-out deletes none, and the rows with no `session_lineage` stay.

## Block 3 — Org-level SSO config and the audit trail

```mermaid
erDiagram
    orgs {
        string _id PK "the org id"
        string status
    }
    teams {
        string _id PK
        string org_id FK "orgs._id"
        bool personal
    }
    org_sso_providers {
        string _id PK "uuid"
        string tenant_id FK "teams._id - the ORG'S PRIMARY TEAM id, never the org id"
        string kind "oidc or github"
        bool enabled
        string issuer_url
        bytes sealed_secret "client_secret, sealed with AAD 'org_sso_provider:<id>'"
        string default_role
        bool auto_link_on_email
        object grants "an ARRAY of grants - github_org, github_org_id, team_slug, team_id, role, verified"
        bool auto_provision
        string[] github_team_keys "'<org>/<team>' or '<org>/*'"
    }
    org_verified_domains {
        string _id PK
        string tenant_id FK "teams._id - the org's primary team id"
        string domain "lowercased, scheme and path stripped"
        string token
        datetime verified_at
    }
    audit_events {
        string _id PK "uuid"
        string scope "tenant or platform"
        string tenant_id "POLYMORPHIC: team id | org id or empty"
        string actor_id "POLYMORPHIC: e.g. a users._id, a subsystem name, or empty"
        string actor_kind "e.g. user, super_admin, webhook, system or anonymous"
        string action "a dotted token: e.g. org.status_changed, member.added, pat.revoked"
        string target
        string ip
        map meta
        datetime created_at
    }
    "external: GitHub teams" {
        string org_team_key "'<org>/<team-slug>'"
    }
    teams }o--o| orgs : "org_id - empty only on legacy pre-org rows"
    org_sso_providers }o--|| teams : "tenant_id"
    org_verified_domains }o--|| teams : "tenant_id"
    org_verified_domains }o..o{ org_sso_providers : "no field: both key on the same tenant_id"
    audit_events }o..o| teams : "tenant_id on an auditTenant or auditSystem row"
    audit_events }o..o| orgs : "tenant_id on an auditOrg row"
    org_sso_providers }o..o{ "external: GitHub teams" : "github_team_keys, matched by name against the login's teams"
```

- `tenant_id` on both org SSO collections is a TEAM id — the org's primary team — not an org id. Reading these rows by org id finds nothing.
- `audit_events.tenant_id` is polymorphic and nothing in the document says which kind it holds: `auditTenant` and `auditSystem` write a team id (none on an `auditTenant` row a team-less caller writes from a `/api/me/` route), `auditOrg` an org id, all with `scope: tenant`. The partition is only "which id was written", which is why two dotted edges leave the SAME field for different collections — the store never joins it. The sign-in rows (`auth.login.*`, ADR-157) key on the ORG: an accepted sign-in is a tenant row on the org the session is active in, a refused one a platform row with no tenant at all.
- An unverified GitHub grant is stored but inert: it shows in `grants` and never in `github_team_keys`.
- `verified_at` carries the whole value of `org_verified_domains`: an unproven row exists so the operator can read the TXT challenge. A verified domain is not enough to auto-link onto an existing account.

## Block 4 — Second factors and credential changes

```mermaid
erDiagram
    users {
        string _id PK
        object provenance "password binding, anchors, designation, protection loss state and bootstrap verifier history"
        int credential_version "admission version for credential changes"
        int standing_stamp
        int protection_version
        int token_floor
        int token_revocation_floor
    }
    mfa_factors {
        string _id PK
        string user_id FK
        string method "totp"
        int version
        string algorithm
        string class
        string transport
        array anchors
        string key_id
        binary sealed "authenticated, account-bound seed"
        object stamp
        int last_step "highest accepted time step"
    }
    mfa_recovery_batches {
        string _id PK "users._id"
        string batch_id UK
        string key_id "pepper derivation key"
        array digests "remaining HMAC-SHA-384 verifiers"
        object stamp
        array anchors
    }
    mfa_enrollments {
        string _id PK "ticket digest"
        string binding.user_id FK
        int binding.generation
        object pending "sealed pending factor"
        int attempts
        int max_attempts
        datetime expires_at
    }
    mfa_challenges {
        string _id PK "ticket digest"
        string binding.user_id FK
        int binding.generation
        object binding.primary
        string binding.root
        object binding.scope
        string binding.use
        array factors "eligible ids, methods and versions"
        int attempts
        int max_attempts
        datetime expires_at
    }
    mfa_devices {
        string _id PK "public device id"
        string user_id FK
        string key_id "digest derivation key"
        binary digest "keyed digest of the cookie token"
        datetime created_at
        datetime last_seen
        datetime expires_at
        string network
        string user_agent
        int credential_version
        int standing_stamp
    }
    mfa_risk_marks {
        string _id PK "users._id"
        datetime clone_warning_at
        datetime device_notice_at
    }
    credential_acts {
        string _id PK "128-bit act id"
        string user_id FK
        string actor "user id or system actor"
        string kind
        string kid
        binary binding "keyed digest of canonical public inputs"
        datetime expires_at
    }
    mfa_link_evidence {
        string _id PK "user id / link credential id"
        string user_id FK
        string trust_key FK "provider key"
        int version "link credential version"
        object evidence "verified claims and key metadata, binding, epoch, verified_at watermark"
        datetime first_seen "installation time of this content"
    }
    mfa_provider_trust {
        string _id PK "provider key: platform:<slug> or org:<org>/<slug>"
        bool enabled
        datetime created_at
        datetime last_enabled
        datetime last_disabled "a flag that stood went off"
        array required_amr "canonical amr alternatives"
        string family "entra, okta, generic or an unknown value kept"
        object binding "issuer, discovery, jwks, client_id, claims, jwks_observed"
        string binding_digest "sha384 of the length-prefixed binding"
        int epoch "moved only by a void, a rebind or a delete"
        int change_seq "sequence of the last trust change"
        int voids "voids of a flag that stood"
        datetime last_voided "display only"
        int void_seq "sequence of the last void's trust change"
        int link_seq "membership fence, never moves revision"
        int revision "compare and set of every trust write"
        object stamp "writer steps and time"
    }
    mfa_trust_changes {
        int _id PK "global sequence shared with policy revisions"
        string key "provider key"
        datetime at "store clock of the write"
        object before "standing, binding, epoch, family, required_amr"
        object after "standing, binding, epoch, family, required_amr"
        string cause "flag_on, flag_off, required_amr, family, repoint, rebind, void, delete or purge"
    }
    mfa_policies {
        string _id PK "platform, org level or team level"
        object scope "resolved ids"
        int revision "compare and swap at this level"
        int sequence "global revision number"
        datetime at
        datetime hold_until
        array fields
        object before
        object policy
        string actor
        string act
        bool relaxation
    }
    mfa_policy_revisions {
        int _id PK "global sequence"
        object change "complete revision with the old and new settings"
    }
    mfa_policy_timelines {
        string _id PK "user id"
        int version
        int through "processed revision sequence"
        array levels "grace, deadlines, loss and cure history per setter"
        array awards "holds by setter, landing and credential version"
        object exemption
        string exempted_by
        string exemption_act
        array warnings "delivery status and lease"
        datetime next_notice
    }
    mfa_policy_fences {
        string _id PK "scope, trust:<provider key> or shared coordination key"
        int touch "write conflict counter"
        int n "global sequence allocator, shared by revisions and trust changes"
    }
    mfa_policies }o..o| orgs : "scope.org_id"
    mfa_policies }o..o| teams : "scope.team_id"
    mfa_policy_revisions }o--|| mfa_policies : "change._id"
    mfa_policy_timelines |o--|| users : "_id"
    mfa_policy_timelines }o..o{ mfa_policies : "levels.key and awards.setter"
    mfa_policy_fences |o..o| mfa_policies : "scope key when a local policy exists"
    mfa_link_evidence }o--|| users : "user_id"
    mfa_link_evidence }o..|| mfa_provider_trust : "trust_key"
    mfa_trust_changes }o..|| mfa_provider_trust : "key"
    mfa_factors }o--|| users : "user_id"
    mfa_recovery_batches |o--|| users : "_id"
    mfa_enrollments }o--|| users : "binding.user_id"
    mfa_challenges }o--|| users : "binding.user_id"
    mfa_challenges }o..o{ mfa_factors : "factors[].id for TOTP"
    mfa_challenges }o..o| mfa_recovery_batches : "factors[].id for a recovery batch"
    credential_acts }o--|| users : "user_id"
    credential_acts }o..o| users : "actor for an authenticated account"
```

An issued challenge or pending enrolment carries no session. The service
reserves attempts and checks expiry on every answer, even before the TTL
monitor runs. Consumption, the TOTP counter or recovery-code change and the
resulting credential writes commit together. The last code removes the
batch. Until then its key must remain in the ring, even after the seed and
the bootstrap verifiers have been re-sealed.

The operation id identifies a retry across replicas. A majority read can
confirm a completed change without issuing another session, password or
batch. The record holds neither the request body nor the original response.
An operation whose binding key has left the ring returns
`idempotency_key_mismatch`. The provider history survives provider deletion
so earlier account links remain interpretable.

Policy edits replace one scope at its current revision. The same transaction
appends the previous and new settings to the global revision sequence.
Account timelines replay that history to preserve deadlines across absence.
They also record the eligible credential versions for temporary holds.
The fence documents serialize competing changes at shared scopes.

An organization purge removes its policies, revision history and scope
fences, including its teams. It removes only the corresponding deadlines,
holds and warnings from each account. The account, its exemption and the
global sequence survive. A failed cleanup leaves the team and organization
identifiers available for the next sweep.

## Collections

| collection | package | document struct | tenant field (values) | unique / TTL indexes | twin |
|---|---|---|---|---|---|
| `users` | `pkg/identity` | `identity.User` | none — platform-global | `email` unique; `email_history` unique multikey, partial on its presence ([ADR-185](../adr/185-an-account-email-changes-only-on-proof-of-the-new-mailbox.md)); `status` | none (cloud-only) |
| `orgs` | `pkg/identity` | `identity.Org` | `_id` IS the org tenant | `slug` unique; `migrated_from_team_id` unique partial on `$exists`; `created_at`, `status` | none (cloud-only) |
| `teams` | `pkg/identity` | `identity.Team` | `_id` IS the resource tenant | `slug` unique; `runner_pool` unique partial on non-empty; `org_id`, `created_at`, `status` | none (cloud-only) |
| `org_memberships` | `pkg/identity` | `identity.OrgMembership` | `org_id` — an org | `{user_id, org_id}` unique; `{org_id, role}` | none (cloud-only) |
| `memberships` | `pkg/identity` | `identity.Membership` | `team_id` — a team | `{user_id, team_id}` unique; `{team_id, role}` | none (cloud-only) |
| `invitations` | `pkg/identity` | `identity.Invitation` | `team_id` — a team; an org invitation names one, defaulting to the org's primary team | `token_hash` unique partial on `$exists`; TTL `expires_at` at 0s; `{team_id, email}` | none (cloud-only) |
| `oidc_links` | `pkg/identity` | `identity.OIDCLink` | none — platform-global | `{provider, provider_user_id}` unique; `user_id` | none (cloud-only) |
| `mfa_policies` | `pkg/auth/mfa` | `Revision` | `_id` is `platform`, `org:<id>` or `team:<id>` | `scope.org_id`, no TTL | memory |
| `mfa_policy_revisions` | `pkg/auth/mfa` | `historyEntry` | `change._id` identifies the setting scope | `{change._id, _id}`, no TTL | memory |
| `mfa_policy_timelines` | `pkg/auth/mfa` | `Timeline` | one per account via `_id` | sparse indexes on `next_notice`, `levels.key`, `awards.setter`, `awards.at`, `warnings.scope`, no TTL | memory |
| `mfa_policy_fences` | `pkg/auth/mfa` | write counter or sequence allocator | scope key, `trust:<provider key>`, or shared coordination row | `touch`, no TTL | memory |
| `mfa_factors` | `pkg/auth/mfa` | `Factor` | account via `user_id` | `user_id`, no TTL | memory |
| `mfa_recovery_batches` | `pkg/auth/mfa` | `RecoveryBatch` | one per account via `_id` | unique `batch_id`, no TTL | memory |
| `mfa_enrollments` | `pkg/auth/mfa` | `flow` with a pending factor | `binding.user_id` | `{binding.user_id, binding.generation}` and TTL on `expires_at` | memory |
| `mfa_challenges` | `pkg/auth/mfa` | `flow` with eligible choices | `binding.user_id` | `{binding.user_id, binding.generation}` and TTL on `expires_at` | memory |
| `mfa_devices` | `pkg/auth/mfa` | `RememberedDevice` | account via `user_id` | `user_id` and `{user_id, key_id, digest}`, no TTL (expiry is judged on read) | memory |
| `mfa_risk_marks` | `pkg/auth/mfa` | `riskMark` | one per account via `_id` | `_id` only, no TTL | memory |
| `credential_acts` | `pkg/auth` | `actRecord` | target account via `user_id` | `user_id`, `actor` and TTL on `expires_at` (24 hours by default) | memory |
| `mfa_link_evidence` | `pkg/auth/mfa` | `linkEvidenceRow`, one projection hint per link; a removed or superseded link cannot use its old row | `user_id`, erased with the account | `{user_id}`, `{trust_key, first_seen}`, no TTL | `MemoryStore` |
| `mfa_provider_trust` | `pkg/auth/mfa` | `ProviderTrust`, read and written through `TrustStore` | provider key | `_id` only | `MemoryTrustStore` |
| `mfa_trust_changes` | `pkg/auth/mfa` | `TrustChange`, appended in the trust write's transaction | provider key via `key`; no account data, so not erased with an account | `{key, _id}`, no TTL | memory |
| `sessions` | `pkg/auth` | `auth.Session` | none — the hash is the credential | `token_hash` unique; TTL `expires_at` at 0s; `{user_id, issued_at}`; `{user_id, lineage}` | none (cloud-only) |
| `session_revocations` | `pkg/auth` | `auth.sessionRevocation` | none — `user_id` names the account | `_id` only, no TTL: no row is reaped | none (cloud-only) |
| `password_resets` | `pkg/auth` | `auth.PasswordReset` | none — the hash is the credential | `token_hash` unique; TTL `expires_at` at 0s | none (cloud-only) |
| `email_changes` | `pkg/auth` | `auth.EmailChange` | none — `_id` is the account | `token_hash` unique; TTL `expires_at` at 0s | none (cloud-only) |
| `agora_devices` | `pkg/agora/devicetoken` | `devicetoken.Device` | none — `org_id` binds the device to an org | `token_hash` unique; `{user_id, created_at}`; `org_id`; no TTL | memory-only |
| `agora_device_grants` | `pkg/agora/devicetoken` | `devicetoken.Grant` | none — `org_id` | `user_id`; `org_id`; TTL on `expires_at` | memory-only |
| `agora_logs` | `pkg/agora` | `agora.Log` | none — `org_id` | `org_id` unique partial on `audience: directory`; `{org_id, request}` unique partial; `places.account`; no TTL | memory-only (a journal file through `OpenFile`) |
| `agora_entries` | `pkg/agora` | `agora.Entry` | none — `org_id` | `{log, number}` unique; `{log, request}` unique partial; `body.ages` partial; `{org_id, body.size}`; no TTL | memory-only (a journal file through `OpenFile`) |
| `agora_key_packages` | `pkg/agora` | `agora.Package` | none — `org_id` | `{device, last_resort, order}`; `taken_by` unique partial; `{device, current}` unique partial; `account`; `expires`; `{org_id, size}`; no TTL | memory-only (a journal file through `OpenFile`) |
| `agora_key_handouts` | `pkg/agora` | `agora.Handout` | none — `org_id` | `expires`; `org_id`; no TTL | memory-only (a journal file through `OpenFile`) |
| `agora_volumes` | `pkg/agora` | `agora.counted` | none — `org_id` | `org_id`; `account` partial; no TTL | memory-only (a journal file through `OpenFile`) |
| `personal_access_tokens` | `pkg/pat` | `pat.Token` | none — `team_id` is an optional pin to a team | `token_hash` unique; `{user_id, created_at}`; no TTL | none (cloud-only) |
| `oidc_states` | `pkg/auth/oidc` | `oidc.mongoStateDoc` wrapping `oidc.PendingAuth` | none; `pending.tenantid` is the org's primary team | TTL `expires_at` at 0s, 10 min as wired | memory-only |
| `desktop_sso_tickets` | `pkg/auth/desktopsso` | `{_id, pending, expires_at}` — `_id` is the ticket's SHA-256, the payload is `auth.DesktopLogin` (the deferred login: account, lineage, landing team — no token) | none; `pending.preferred_team` is a team | TTL `expires_at` at 0s, 2 min as wired | memory-only |
| `ws_tickets` | `pkg/auth/wsticket` | none — `{_id, identity, expires_at}` built by `storekit.TicketMongo.Mint`; the payload is `auth.Identity` | none; `identity.teamid` is the minter's team, re-scoped to the run's team on a run-addressed WS path | TTL `expires_at` at 0s, 1 min as wired | memory-only |
| `org_sso_providers` | `pkg/auth/orgsso` | `orgsso.OrgSSOProvider` | `tenant_id` — the org's primary TEAM id | `tenant_id` unique partial on `kind: github`; `{tenant_id, kind}`; `github_team_keys` partial on enabled github rows | none (cloud-only) |
| `org_verified_domains` | `pkg/auth/orgsso` | `orgsso.VerifiedDomain` | `tenant_id` — the org's primary TEAM id | `{tenant_id, domain}` unique | none (cloud-only) |
| `audit_events` | `pkg/audit` | `audit.Event` | `tenant_id` — a TEAM id on `auditTenant` and `auditSystem` rows (none on an `auditTenant` row a team-less caller writes from a `/api/me/` route), an ORG id on `auditOrg` and `auth.login.succeeded` rows, empty or either on `scope: platform` rows (always empty on `auth.login.failed`) | TTL `created_at` at 400 days; `{tenant_id, created_at}`, `{scope, created_at}`, `{action, created_at}` | none (cloud-only) |
| `"external: GitHub teams"` | not a collection — GitHub's own roster | — | — | — | n/a (external) |

## Related

- [ADR-191](../adr/191-a-session-carries-its-assurance-and-every-session-mint-passes-the-second-factor-gate.md) describes assurance and credential changes.

- [cloud-architecture.md](../cloud-architecture.md) — the four multitenancy boundaries and the auth metrics; [cloud-backup.md](../cloud-backup.md) — what a selective restore of these collections must include.
- [cloud-rest-api.md](../cloud-rest-api.md) — the credential kinds and the gate glossary these rows feed; [cloud-user.md](../cloud-user.md) — the end-user view of teams, invitations and PATs.
- [cloud-admin.md](../cloud-admin.md) and [cloud-admin-guide.md](../cloud-admin-guide.md) — bootstrap, signup modes, suspension, quotas, the audit log; [ticket-context.md](../ticket-context.md) — reading an account that signs in and sees nothing.
- [adr/048-org-team-hierarchy.md](../adr/048-org-team-hierarchy.md) — why the tenant key stays `team_id`, and the deliberate orgsso deviation; [adr/078-config-editor-role-sso-team-scoped-access.md](../adr/078-config-editor-role-sso-team-scoped-access.md) — the rank-0 capability and why it must not mirror up.
- [adr/035-per-org-sso-generic-oidc-plus-dedicated-connectors.md](../adr/035-per-org-sso-generic-oidc-plus-dedicated-connectors.md), [adr/037-sso-auto-link-requires-domain-dns-txt-not-idp-email-verified.md](../adr/037-sso-auto-link-requires-domain-dns-txt-not-idp-email-verified.md), [adr/038-github-team-gating-via-materialized-reverse-lookup-index.md](../adr/038-github-team-gating-via-materialized-reverse-lookup-index.md) — per-org SSO, the auto-link gate, the reverse-lookup index.
- [adr/103-run-addressed-by-id-across-teams.md](../adr/103-run-addressed-by-id-across-teams.md) — the run-by-id choke point a redeemed WS ticket also passes; [agents/engine/tenancy-credentials-spend.md](../agents/engine/tenancy-credentials-spend.md) — how the tenant stamped here reaches credential resolution.

