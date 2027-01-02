# Iterion Cloud admin runbook

**Audience.** The platform operator who runs `iterion server` for
multiple teams **and** the org admin who manages their team inside it.
Two halves: §1 covers the platform-wide knobs only super-admins reach;
§2 covers the org self-serve flows, on `/teams/<id>` for the team's own
settings and on `/integrations` for everything wired to the outside
world (webhooks, secrets, bot bindings, forge repos). Each step pairs
the UI path with the equivalent curl so this page works for both the
studio user and the CI script.

For deployment + chart values, start with
[cloud-deployment.md](cloud-deployment.md). For the bigger conceptual
picture, see the [Iterion Cloud overview](cloud-overview.md). For the
precise REST shapes, see [cloud-rest-api.md](cloud-rest-api.md).

Diagram: [diagrams/data-model-identity.md](diagrams/data-model-identity.md) — the identity data model (orgs, teams, users, memberships).

---

## Part 1 — Platform operator (super-admin)

### 1.1 Bootstrap the super-admin

There are two paths, and which one you get depends on whether
`ITERION_BOOTSTRAP_ADMIN_PASSWORD` is set.

**Declarative (recommended for GitOps).** Set
`ITERION_BOOTSTRAP_ADMIN_EMAIL` **and**
`ITERION_BOOTSTRAP_ADMIN_PASSWORD` (typically from a k8s Secret). The
account is created **active** with that password — on any deployment:
the declared address is reserved, no signup, invitation or SSO sign-in
creates an account under it — and reconciled to it on **every** boot: super-admin flag restored, status
forced back to active, password reset only on drift so idempotent restarts
are no-ops. A brute-force lockout is cleared only when a boot installs the
password: one that finds the declared password already in place leaves a
lock standing; a new declared password and a restart clear it. The
secret is authoritative — rotate by updating it and restarting, not through Studio. Studio shows rotation instructions instead of password
controls. Online changes, forced rotations and administrator resets return
`409 password_managed` after authorization. Forgot password gives the same
public response but sends no reset link; even a valid outstanding link
cannot change this password. An email-only bootstrap is not affected. A reconcile that installs the declared password (a rotation, a
drift), grants the super-admin flag or re-activates the account ends,
before its write and after it, every session, personal access token and
SSO link of the account: a rotation meant to shut someone out does. What
that someone did with the account's rights stays in the audit log
([cloud-admin.md §3](cloud-admin.md#3-bootstrap-the-first-super-admin)).
The password is never logged on this path.

**Bootstrap without a declared password.** Set only
`ITERION_BOOTSTRAP_ADMIN_EMAIL` on an empty deployment. The first boot
creates a pending administrator. Logs contain the issuance event and
account id only. Obtain a temporary password once on a protected
interactive terminal with `iterion admin mfa reset --email <address>`
after the pods finish starting. Change it on first sign-in.

Before the records step, a restart may replace that temporary password
while the administrator remains pending. Repeat the offline reset if this
happens. A concurrent change to an active account wins. Once the ledger
records the apply of `mfa-records-armed`, boot no longer re-issues a
password. The offline reset requires the ring even before password
sealing, to bind the request id. Run it from a binary that knows every
step the ledger records an apply of, with the database, the `secrets`
key ring and the queue configuration it reads the fleet registry
through. Under that record, too, a declared secret signs in only beside
a second factor the account has enrolled: recover a lost factor by
rotating the secret to a value never declared before (a previously
declared one is refused at boot, logged at error), which removes the
factors and revokes every token of the account at the next boot, or
with the same offline reset. From that step's read, a bootstrap
administrator that holds no factor is marked: its sessions and tokens
from before the upgrade are restricted and refused until it signs in
again on its password and enrols a factor; it then re-enables each
token it keeps.

With ADR-191 slice 1 deployed, a credential change — a password change or its forced
rotation, a password reset by email, a first enrolment, the removal of a
factor, an SSO unlink, an administrator's or the offline reset, an
administrator's status, address or role change, a bootstrap reconcile,
and a sign out everywhere or an administrator's disable — commits as one
database transaction: one interrupted before its commit (a pod killed
mid-request) changed nothing and is simply made again; one interrupted
after it, or answered `credential_not_durable` (HTTP 503) while a
replica set member is down, may stand: make it again with the
`Idempotency-Key` its client sent, or the `act_id` its answer named (the
CLI and the desktop send a key from slice 1, the Studio from slice 2; a
client that sends none and lost the answer makes a new act), which
answers done only once a majority of the set holds the change and
`credential_not_durable` while the primary alone does — reading the
account shows what the primary holds, durable or not, so it decides
nothing. A temporary password, recovery codes, a token, or a webhook's
or a config share's token its answer would have shown once are lost with
it: reset again, regenerate the codes, mint another token and revoke the
one whose plaintext you never saw, rotate the webhook, or replace the
share. A sign out everywhere, a session signed out, a reuse of a retired
refresh token, a disable, a token's revocation or disabling, a member's
removal or demotion and an invitation's withdrawal take effect on the
primary at once, but while a member is down, or lags past the act's
bound, each answers applied and not yet durable, and a failover to a
member that has not replicated the change rolls it back: the server logs
each one no majority acknowledged, at error, with its account, kind,
target and time, and counts it by kind in a metric
(`iterion_access_removals_not_durable_total`). Keep the server's logs
outside its pods: after a failover they are the only record of these
removals, whose audit rows the failover rolled back with them. Once the
set is whole again, replay every logged one by its kind: for a sign out
everywhere, a session signed out or a reused refresh token, end the
account's sessions (`POST /api/admin/users/{id}/sessions/revoke-all`, a
platform step-up). Run
`iterion admin mfa replay-removal <server> sessions <account-id> --email <admin-address>`
from a terminal as a different platform administrator. Enter the password
and complete verification at the prompts. The command accepts a single
account ID and reports a confirmed receipt by its act ID. If only the
primary acknowledged the change, retain the removal for another replay.
This ends every session, including those opened in the window. For a
disable, disable the account. Revoke or disable
the token; remove or demote the member; withdraw the invitation. Then
review in the audit log what happened between the failover and the
replay: what the account's sessions and tokens did, what a removed or
demoted member did in its team or org, and whether an invitation the log
names as withdrawn was accepted — a withdrawal replayed after its
acceptance withdraws nothing, so remove the member it seated. Until the
replay, a session, a token, a seat or an invitation the removal had
ended acts again, and what it does there stands. Run production on three
data-bearing members, none of them a delayed voting member, which
acknowledge every such removal while one secondary keeps up: the server
warns at boot when its replica set counts an arbiter, and cannot see a
delayed member. On an arbiter set (primary, secondary, arbiter) whose
secondary is down, every other such change answers 503 until the member
is back, and so does, from slice 1, every state change a super-admin
makes on a platform-admin route (an org's deletion, a deployment-level
provider's flag, a marketplace moderation, the global memory space's
import) and a signed-in account's acceptance of an invitation, and, from
the slice that brings it under that record's standing helper (a policy
from slice 3, the others from slice 4), every change a signed-in
administrator makes to a secret, a webhook, a config share, an
invitation, a member's role, an org setting or a policy
([ADR-191](adr/191-a-session-carries-its-assurance-and-every-session-mint-passes-the-second-factor-gate.md)
§8). An account whose sign out everywhere (or another end of all its
sessions) is applied on the primary and not yet held by a majority, and
any account while a majority read does not answer within five seconds or
the member has no majority snapshot to read from yet,
cannot sign in or ask for an address change: a password sign-in and an
address change answer 503 `credential_not_durable`, and an SSO or
desktop sign-in returns with `sso_error=login_failed`. A session opened
then would be named with a generation the failover's rollback of that
change could reuse, and would outlive the next sign out everywhere. Both
succeed once a majority holds the change; the user retries then. Leave
`timeoutMS` out of the Mongo URI: it makes the driver retry a majority read
the member cannot answer yet until that timeout, and a timeout or a
`serverSelectionTimeoutMS` shorter than five seconds answers these sign-ins
with an error instead of the 503.
A password reset by email proves no enrolment where an
administrator's reset or the bootstrap marked the account, or a flagged
SSO link protects it: such an account enrols only after an
administrator's reset, or, for the bootstrap administrator with no
password declared, after the offline reset above.

After login, post to `/api/auth/password/change` to rotate, then unset
`ITERION_BOOTSTRAP_ADMIN_EMAIL` on the next deploy (the guard is
`users.count()==0` so leaving it set is safe, but removing it is
cleaner). On the declarative path you **keep both** variables set —
reconciliation on every boot is the point, and rotating means changing
the secret rather than calling the password-change endpoint.

#### Delivery and activation of second factors

Roll out compatible servers, runners and clients before enabling enrollment.
Studio, the CLI and the desktop client can answer a challenge. Check that
every serving replica has the matching Studio build. The account profile
reports the records state observed by the responding server. A later
request can reach another server. Listing factors does not prove that the
server can enroll one or generate codes.
The account and platform write checks, bounded request reads, credential
receipts and access removals take effect when the new server starts.

The Mongo-only step `mfa-records-armed` requires explicit operator selection.
Check the fleet registry for `mfa-records-v1` on all serving processes. A
missing server, incompatible member or clock discrepancy during the watch
blocks the claim. Check the operator's key ring and recovery access before
scheduling activation. Keep password hash sealing as a separate operation.

The first apply claim records the store clock and the platform role snapshot.
An interrupted apply must resume with the same claim and snapshot. A server
that reads that record can already enforce restrictions and migrate an
account on demand. An old binary cannot understand the new evidence.
Do not roll back to it or clear the ledger after the first claim. Restore
the account data, ledger and corresponding key versions together. Keep
the previous key available until the retirement check succeeds. A missing
key can make a pending enrollment, factor or receipt unverifiable. Restore
the key before retrying. If a factor cannot be recovered, use the
[offline recovery procedure](cloud-cli.md#recover-an-account-as-an-operator)
after verifying the account owner.

The transaction budget defaults to 10 seconds
(`ITERION_CREDENTIAL_ACT_TIMEOUT`). Keep a request id for retries within
the receipt window, 24 hours by default (`ITERION_CREDENTIAL_ACT_ID_TTL`).
`ITERION_REQUEST_BODY_TIMEOUT` defaults to 30 seconds. When a removal is
reported as applied locally, check
`iterion_access_removals_not_durable_total`, preserve the operation id and
repeat that removal after restoring the majority. Verify memberships and
accepted invitations created in the interval before the replay. A later
removal cannot undo work already accepted by a different primary.

An account holds at most 14 second factors and SSO links together
(`ITERION_AUTH_MAX_ACCOUNT_CREDENTIALS`, 0 keeps the default; a negative value
is refused at boot, and above 14 the server warns at boot). Past the cap, a
TOTP enrollment and an SSO connection are refused with 409
`credential_limit_reached`, the SSO link callback returns to the account
settings with `sso_link_error=credential_limit`, and an SSO sign-in that would
connect a new identity returns to the sign-in page with
`sso_error=credential_limit`. Two additions pass the cap, each by a bounded
amount: a restricted session's relink of an identity a removal took, which
restores it, passes while the account holds at most the cap; and the TOTP
enrollment of a restricted session that may only enroll (it can neither remove
a factor nor disconnect a link, so the cap would leave it no way out) passes
while the account holds at most one past the cap, or, whatever it holds,
while it has no second factor or recovery codes yet. Together they take an
account at most two past the cap; an account that held more before the cap
applied passes what it held by one at most; it re-enrolls that way after
removing all its factors. Every request of a session that owes a step-up runs
an offer search whose cost grows with the cube of the account's distinct
credentials, which is what the cap bounds; copies of a credential that differ
in nothing the policy reads add work in proportion to their number only. The
search offers an answer only when at most three answers beyond those already
verified complete the ceremony; a requirement that only a longer chain meets
is refused `403 step_up_required` with no challenge, and a sign-in left with
no answer to offer is refused `403 mfa_policy_not_met` with no challenge (an
SSO sign-in returns to the sign-in page with `sso_error=policy_not_met`). An
account already above the cap, through credentials it held before the cap
applied or a raised `ITERION_AUTH_MAX_ACCOUNT_CREDENTIALS`, keeps every
credential it holds and pays a dearer search: with 28 TOTPs, twice the default
cap, a requirement step-up's offer search runs 4,001 evaluations, against 565
with 14; a sign-in for an account holding 96 copies of an SSO link and 96
TOTPs, eight copies each of twelve, runs 140 evaluations, as many as with one
copy of that link.

#### Plan and verify MFA policy

Use Studio's platform settings for the defaults, the organization's
governance settings for its rules and each team's settings for local
requirements. A standalone team inherits directly from the platform.
Compare the stored fields, their sources and the effective result before
saving. An omitted or null list inherits. An empty list permits no entries.
An administrator can tighten a parent rule within its limits. A relaxation
or declaring a class broken requires fresh proof. Review the change again
after signing in or resolving a revision conflict. Keep the same request
id only for a retry of the same operation.

The platform requires `aal2` for super-admins by default. Other roles are
optional until a policy requires them. Challenge enrolled accounts on
every sign-in. An account with a method that works already owes its
proofs. Otherwise the first evaluation after enforcement normally starts
seven days of grace. A change of role or a departure and return preserves
the deadline at the level that set the rule. During grace a stronger
requirement still preserves the lower level already met. A short-lived
recovery can bring the earlier deadline back. The account page shows
upcoming dates and the available enrollment choices.

Check that each administrator retains an independent primary and a usable
second factor before changing allowed methods. A normal withdrawal blocks
new enrollments immediately. An eligible existing credential can continue
to count until the hold ends. A broken class stops counting immediately,
even while role enforcement is dormant. A transport requirement applies
separately to the seed and to delivery of the recovery batch. Verify the
server sees the negotiated transport on the actual connection. If no
acceptable proof remains, verify the owner and follow the
[account recovery procedure](cloud-cli.md#recover-an-account-as-an-operator).
If the platform policy itself prevents recovery, use
[offline policy recovery](cloud-cli.md#recover-platform-mfa-policy).

A platform administrator can grant another user a temporary exemption
with a reason and a future expiry. Review it in the user drawer and
revoke it when recovery is complete. It preserves the original dates,
the super-admin requirement, enrollment protection and mandatory proof
for sensitive acts.

Personal access tokens keep their issuance proofs, including after
re-enabling. Replace affected tokens from an eligible session. When a
future deadline puts a usable token at risk, the server schedules a
warning to its owner. Check mail delivery and the account page. The
worker rechecks eligibility and retries failed sends. A relay that
accepted a message but lost its acknowledgement can deliver a duplicate.
Enforcement is independent of delivery.

Ship compatible clients and follow the [activation procedure](#activate-mfa-policy-enforcement)
for `mfa-enforcement-armed` after `mfa-records-armed`. This step governs
role requirements. [Category step-ups](#activate-action-step-ups) follow separately.
An authenticated request that reports `503 mfa_state_unknown` needs a
fresh committed ledger observation. Check the registry and database
majority, then retry with the same operation id when appropriate. Keep
the previous ledger and its original claims intact.

##### Emailed codes (email OTP)

An emailed code is a one-time code sent to the account's address
([ADR-191](adr/191-a-session-carries-its-assurance-and-every-session-mint-passes-the-second-factor-gate.md) §1).
It is level `aal1`, needs no enrollment and is never a held factor. It
counts only where an organization or a team requires `aal1`, never for a
platform requirement or a step-up category, and never beside another proof
that carries mail (a password set through a mailed reset, for instance).
Only the platform can allow it, by adding `email_otp` to the platform's
second methods; an organization or a team can only refuse it again.

A member who signs in with an emailed code works in the teams that accept it.
Their own account stays closed where a requirement binds it: Studio keeps their
workspace, says so, and asks for an authenticator before they change a
password, a token, a connection or a linked identity.

A platform policy that starts allowing `email_otp` answers
`403 email_otp_not_armed` until the migration step `mfa-idp-trust-armed` is
applied and read by the server
([how to apply it](#trust-an-identity-providers-second-factor)): its fleet
check guarantees that no server of an earlier release, which does not know
the method, still serves. Until then no challenge offers the mailbox.

Once allowed, Studio's sign-in form offers "Emailed code" with a
"Send code" button (`POST /api/auth/mfa/email-otp`, the requirement
step-up uses `POST /api/me/mfa/step-up/email-otp`). The limits are fixed:

- a code has 8 digits and is valid 10 minutes, never past its challenge;
- every challenge allows 5 wrong answers in total, shared by every method
  and never refunded;
- a challenge emails at most 3 codes, at least 60 seconds apart, and each
  new code replaces the previous one; once the last is sent the route
  answers `429 email_otp_sends_exhausted` without `Retry-After`, and that
  code still answers until it expires;
- an account receives at most 10 codes per rolling hour, whatever the
  challenge; an early request answers `429 email_otp_throttled` with
  `Retry-After`.

A send counts before the mail leaves: a mailer failure answers
`503 email_otp_unavailable` and refunds nothing. Check
[SMTP](#19-smtp-configuration) before allowing the method; the code is
never written by the log mailer.

Codes in flight end when the address changes, by the user or by an
administrator, and when an administrator reset or an erasure removes the
account's credentials. An administrator's address change is audited
(`user.email_changed`). It ends the mailed codes, but it ends neither a
time-limited hold on the mailbox nor an emailed-code proof a session
already carries: the mailbox counts whichever address the account holds.
Change an address under a hold only after verifying the owner.

The account's last recovery code is refused by name when the challenge
would still ask for another answer after it (`409
mfa_last_code_cannot_continue`): it is not spent, and the user answers
with another method.

The code and the address are stored only as HMAC-SHA-384 digests keyed
with a pepper derived from the server key ring (`ITERION_SECRETS_KEY`, or
the current key of `ITERION_SECRETS_KEYS`) under the label
`iterion/email-otp/v1`. Nothing new is provisioned: the pepper follows the
ring's [rotation rules](cloud-deployment.md#auth-bundle-and-access-tokens).
Keep a retired key in the ring for at least the 10-minute lifetime of a
code: a code whose key left the ring no longer verifies.

##### Adaptive sign-in signals

The platform policy may set `mode: on_risk`: the held-factor challenge is
then asked only on a risk signal — a new device, a changed network or
user agent, recent failed sign-ins, a refresh-reuse clone warning, a
stale strong proof or a classical TLS transport — and never for a
primary that does not count at the account level or an unproven link.
`risk_rules` selects the signals (all by default); lower levels can only
add a rule, and only the platform removes one or switches `mode`, both
relaxations that ask fresh proof. A session that skipped the held factor
owes it before landing where a role requires enrolment. `remember_seconds`
bounds the hashed, revocable remember-device cookie issued after a full
sign-in that proved a held factor: it clears signals, never a proof, and
password changes, resets, sign-out everywhere and a rotation of the active
sealing key retire it. Shortening or disabling the duration stops
remembering a device at the next sign-in while the browser stays recognised
for the new-device notice; a later authorised raise lets a still-live row
follow the new duration. Sign-ins from
unrecognised devices send at most one notice per account per day when mail
is enabled, whatever the remember duration or outcome. Accounts can review
remembered devices in Studio; revoking one or all requires a fresh
account-security proof. The list shows the client and a coarsened network.
The `classical_transport` rule also fires when the transport class cannot
be observed (plain HTTP or a TLS-terminating trusted proxy), so such a
deployment removes that rule or terminates TLS at the server. Personal
access tokens never carry a device cookie.

#### Activate MFA policy enforcement

Only an operator arms MFA after a complete rollout. Run the
[migration command](agents/ops/migration-runner.md#running-it) in the
target server pod with `ITERION_MODE=cloud`. Name the step explicitly
on each census, apply, resume and verification. An unnamed invocation
omits every MFA step. First verify `mfa-records-armed`, which establishes
provenance and voluntary enrolment. Once every server and runner supports
enforcement, run the census below. Check that the report names the
intended database and the `mongo` backend before proceeding to apply.

```
iterion migrate epoch --census --step mfa-enforcement-armed
iterion migrate epoch --apply --step mfa-enforcement-armed
iterion migrate epoch --verify --step mfa-enforcement-armed
```

Require `verified` for the named step on `mongo`. A local filesystem
store can return success with `not-applicable` and leave MFA dormant.
The runner checks for a majority-visible records apply at enforcement
census and again before the enforcement claim. Each step needs at least
one live server and its own capability on every live server and runner
(`mfa-records-v1` for records, `mfa-v1` for enforcement,
`mfa-step-up-v1` for action step-ups and `mfa-idp-trust-v1` for identity
provider trust).

A failed fleet watch before the claim leaves the ledger unchanged.
The watch lasts twice the clock-skew bound. The first claim raises the
boot floor and can remain on the primary even if acknowledgement fails.
After an interruption, wait for the previous process to stop before using
`--resume --step mfa-enforcement-armed`. An acknowledged claim requires
one blocking fleet check before the write. Otherwise the watch repeats.
Read any `fleet after claim` notes. They report the subsequent observation
and cannot undo the claim. No MFA step supports abort.

The first claim on the store clock dates writer compatibility. A separate
activation time governs withdrawal holds. The first acknowledgement or an
earlier majority-confirmed observation fixes that time once, even on a
resume. A bare claim on a primary alone cannot start enforcement.
The shared ledger observer runs at boot and every arm-poll period.
Authenticated cloud requests are unavailable until a committed read,
while a required records marking is pending, after three missed polls or
when the last committed read is older than three periods. This applies
before the enforcement step and with the floor override. A primary-only
fallback can latch an acknowledged arm and cannot renew freshness. A
committed read restores availability once prerequisites are ready.

#### Activate action step-ups

First verify `mfa-enforcement-armed`. Roll out compatible servers, runners
and clients, including independently managed runner pools. Check the
`migrate_epoch` capabilities reported by `iterion contracts`. Review
automation that uses personal access tokens. A token cannot answer a
challenge. Even a new token cannot perform an action with a maximum proof
age. Lifting that age still leaves the proof kind, minimum level, scope,
grant and permanent token restrictions in force. Arrange an interactive
session for operations that require one. Finish pending external connections
before activation or restart them with the updated client. A callback
without a verifiable starter can no longer complete after activation.

In the same cloud environment, run the census and confirm the intended
Mongo database. This step changes no account data. Its census and its
pre-claim check both require a committed enforcement claim. The fleet
watch needs ten uninterrupted minutes of compatibility before the claim.

```
iterion migrate epoch --census --step mfa-step-up-armed
iterion migrate epoch --apply --step mfa-step-up-armed
iterion migrate epoch --verify --step mfa-step-up-armed
```

Require `verified` on `mongo`. Review `fleet after claim` and server
reports for late arrivals. Update or drain any incompatible members.
The first apply claim raises the boot floor immediately. Rollback to an
incompatible binary is unsupported. If acknowledgement was lost, restore
the database majority, confirm the prior process has stopped and run
`iterion migrate epoch --resume --step mfa-step-up-armed`, then verify
again. A claim without acknowledgement repeats the full watch. Preserve
the original ledger. Repeated census or resume keeps the first claim
time, and step-up leaves the enforcement grace clock unchanged.

Servers follow this step on the same poller as enforcement. Each needs
its own recent majority observation, even when dormant. A local fallback
can latch a previously acknowledged claim but cannot restore authenticated
service. On `503 mfa_state_unknown`, check majority reads for both steps.
The floor override cannot restore freshness. Use the existing
[offline recovery procedure](cloud-cli.md#recover-platform-mfa-policy)
only for the account or policy recovery it authorizes.

#### Trust an identity provider's second factor

By default a sign-in through an OpenID Connect provider is one factor. Mark a
provider as trusted (`idp_satisfies_mfa`) and its sign-in stands for the second
factor too, when the ID token says that one of the method sets you require was
used ([ADR-191](adr/191-a-session-carries-its-assurance-and-every-session-mint-passes-the-second-factor-gate.md)
§6). The flag does a second thing: it protects every account linked to the
provider, so an account it alone protects needs a fresh sign-in there before its
password can enroll a first factor or change a link.

An organization's administrator sets it on the organization's own provider,
under **Organization → SSO → Second factor**. A super-admin sets it on the providers this
deployment is configured with, under **Admin → Identity providers**. Google,
GitHub and GitHub team gates are refused: their users add an authenticator here.

An administrator whose own access to the organization came through an identity
provider cannot turn the flag on, nor accept more methods
(`required_actor: super_admin`, `reason: tainted_grant`): a super-admin whose
access does not does it. Adding `?as_platform=1` changes nothing there.

**Before you turn it on**

1. Apply `mfa-step-up-armed`, finish the rollout of this release on every server
   and runner, then apply `mfa-idp-trust-armed` the same way as
   [the action step-ups](#activate-action-step-ups). Until then the change is
   refused with `403 idp_trust_not_armed`. The same step opens the platform's
   [emailed codes](#emailed-codes-email-otp).
2. Finish any rollout that changes an `ITERION_OIDC_*` setting. Two servers that
   read different settings each void the trust the other one set.
3. Set the provider up so that its ID token names the methods (`amr`) and the
   time (`auth_time`) of the sign-in, as below. Without `amr`, no sign-in stands
   for the second factor. Without `auth_time`, none answers a request for a
   fresh proof.
4. Sign in through the provider once the flag is on, and read the trust panel
   again. `no_sign_in_seen` means nobody has yet. `no_usable_amr_seen` means the
   last token named no method, or was signed with a key too weak to count.

**What to require**

`required_amr` is a list of alternatives. Each is one possession method, with a
password, a PIN or a biometric beside it:

| Provider (`issuer_family`) | Methods that count | Alone | Provider set-up |
| --- | --- | --- | --- |
| Microsoft Entra ID (`entra`, recognized by its issuer) | `fido`, `hwk`, `totp`, `hotp` | `fido`, `hwk` | App registration → Token configuration → add the optional claims `amr` and `auth_time` to the ID token. |
| Okta (`okta`, always declared) | `phr`, `pop` | none; `pwd` is needed beside them | Nothing to add: every ID token carries both claims. |
| Any other (`generic`) | `hwk`, `sc`, `pop` | none | The provider must emit both claims. Keycloak: give each execution of the browser flow a reference value (`pwd` on the password form, `hwk` on WebAuthn) and a maximum age above zero, then add the *Authentication Method Reference (AMR)* mapper to the client. |

A set that can never count is accepted and flagged `required_amr_set_inert`. An
emailed or texted code, a push and the bare `mfa` value never count, whatever the
provider: it asserts them after weak methods too.

The ID token's signing key decides whether its `amr` may be read. RSA keys of
3072 bits or more, P-384, P-521 and ML-DSA count. Many providers still sign with
RSA 2048 (`legacy`), P-256 (`classical_256`) or Ed25519 (`eddsa`): change the key
at the provider, or have a super-admin reopen that class for this provider in the
platform's MFA policy (`provider_classes`). Re-pointing the provider closes it
again.

**Transport**

iterion requires https on every URL it fetches itself (discovery, JWKS, token,
userinfo) and refuses any redirect from https to http on them. It also requires
the discovery document to advertise an https authorization endpoint
(`flag_needs_https`). It cannot see what happens after it sends the user's
browser there: the provider's redirects, its login and MFA pages, any upstream
identity provider. Keep that journey on TLS. Serve every provider host the
browser visits over https only, with HSTS (`includeSubDomains`, preload where
possible), set the provider's public (frontend) URL to https, and broker only to
https upstreams. A plaintext hop there exposes your users' provider sign-in,
second factor included, and iterion shows no warning.

One exception: `ITERION_OIDC_GENERIC_TRUST_ALLOW_HTTP` (chart:
`config.auth.oidc.generic.trustAllowHttp`) vouches for a deployment provider
reached over plain http inside the cluster. It covers the plaintext URLs the
connector fetches, never a redirect from https to http. The authorization
endpoint is your users' browsers' path to the provider, which a service mesh
does not protect, so keep that one on https. Withdraw the setting and the flag
stops counting at once on every server without it (`plaintext_flag_inert`),
while the accounts stay protected.

**What ends the trust**

| Change | Effect |
| --- | --- |
| Turning the flag off, changing the issuer or the client id, deleting the provider | A judged act. It needs a held factor, or a proof of several factors, when members rest on the provider, and a super-admin when one of them rests on nothing else (`required_actor: super_admin`, `reason: leaves_unprotected`). The super-admin adds `?as_platform=1`: those members are then left with their password. Ask them to enroll an authenticator first. A super-admin whose own role in the organization came through a provider ends nobody's protection there, and whoever administers it through this very provider is refused, with or without `as_platform` (`administered_through_provider`): another administrator acts. |
| The provider moves by itself (another JWKS location) or its settings change outside iterion | The trust is void: no sign-in counts until an administrator turns it on again. The accounts stay protected. Audited as `org_sso.trust_voided` or `sso.trust_voided`. |
| Disabling the provider | Nobody signs in through it, but the trust stands and the accounts it protects stay protected. A member who rests on it alone and holds no factor cannot enroll one until the provider is back or an administrator resets the account. To take the trust away, turn the flag off. |

An act that ends the trust reads and rewrites every account linked to the
provider in one transaction. Its deadline grows with them, by 25 ms each. A
sign-up through the provider in the meantime refuses it with
`409 provider_changed`: submit it again.

MongoDB ends any transaction after 60 seconds by default. At that pace it is
about 2,400 linked accounts. For a larger provider, raise the server parameter
`transactionLifetimeLimitSeconds` on every member of the replica set before the
act, and put it back after.

#### When an operator command loses its response

Keep the original request id. Look up the platform audit events by that id
and inspect the destination before starting a new operation. A manual
OAuth refresh claims one existing connection. An exchange may have
invalidated its old credential even when the response is missing.
On `refresh_claimed` or `refresh_claim_lost`, check the connection and
reconnect if necessary. A replacement connection supersedes the claim.

The following receipts cover only DLQ replay and discard, operator retry
of a failed webhook delivery, and manual sync of an authorized platform
exec price feed. They distinguish permission to send from an effect
that may already have reached its destination.

| Receipt | What to check |
| --- | --- |
| `authorized` | Admission committed. Check for an active request or a subsequent audit event. |
| `cancelled` | The dispatch was refused. Recheck permissions and target state. |
| `attempted`, `uncertain` | Treat the effect as possibly delivered. Inspect the run and original sequence, the delivery attempt and run id, or the feed source and state. Do not retry the effect automatically. |
| `published_cleanup_pending` | Publication succeeded. Confirm the original pool, sequence and parking time. Discard only that parked copy. |
| `complete` | The dispatch finished. Read the resulting state using a current authorized session. |

A retry with the same id returns a receipt without repeating the effect.
A pending target fence survives process restarts and the operator account's
erasure. An attempted dispatch with no confirmed outcome needs manual
reconciliation even after the personal receipt expires. Keep the fence in
place while the outcome is unresolved.

### 1.2 Create an org and a first owner

```bash
# Create the org. owner_email defaults to the calling super-admin.
curl -X POST https://iterion.example.com/api/admin/orgs \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"Acme Corp","slug":"acme","owner_email":"alice@acme.example"}'
```

UI path: super-admin chip → Admin → Organisations → New.

The owner_email must already exist as a user. To pre-provision them,
either let them register through `/api/auth/register` (if
`config.auth.signupMode: open`) or send them an invitation token
through the org they end up owning.

### 1.3 Set quotas + caps

```bash
curl -X PATCH https://iterion.example.com/api/admin/orgs/$ORG_ID \
  -H "Authorization: Bearer $TOKEN" \
  -d '{
    "monthly_run_quota":     1000,
    "monthly_cost_cap_usd":   80.0,
    "memory_quota_bytes":     1073741824
  }'
```

UI path: Admin → Organisations → Acme → Limits → Save.

Every field is optional; `0` means "inherit the platform default". For
the launch-gate limits that default comes from the
`ITERION_ORG_DEFAULT_*` env vars — see
[quotas-and-limits.md](quotas-and-limits.md). `memory_quota_bytes` is
the exception: it falls back to the compiled
`knowledge.DefaultOrgAggregateQuota`, not to any `ITERION_ORG_DEFAULT_*`
var, and the memory ceilings are tuned with
`ITERION_MEMORY_QUOTA_ORG_TOTAL` / `ITERION_MEMORY_QUOTA_<VISIBILITY>`
on the filesystem adapter. Negative values are 400s.
The handler also propagates a `memory_quota_bytes` change into the
enforced memory counter via `SetTenantQuota`
([pkg/server/admin_orgs_routes.go](../pkg/server/admin_orgs_routes.go)) —
without that step the change wouldn't take effect, only the displayed
ceiling would.

`max_concurrent_runs` and `launch_rate_per_min` are **team** fields:
set them with `PATCH /api/orgs/$ORG_ID/teams/$TEAM_ID/caps`, which 422s
a value above the matching `ITERION_ORG_DEFAULT_*` ceiling. The org
handler drops a field it does not declare, so sending them here
answers 200 and changes nothing.

See [quotas-and-limits.md](quotas-and-limits.md) for what each limit
actually does at run launch and how to debug a denial.

### 1.4 Suspend or set an org to read-only

Diagram: [Flow — org and team lifecycle: suspend, soft-delete, purge](diagrams/flow-org-team-lifecycle.md)

```bash
curl -X POST https://iterion.example.com/api/admin/orgs/$ORG_ID/status \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"status":"suspended","reason":"non-payment 2026-06"}'
```

`status` is one of `active` / `suspended` / `read_only`
([pkg/identity/types.go:TeamStatus](../pkg/identity/types.go)).
Suspended and read-only orgs deny every run launch with reason
`org_suspended` and HTTP 403; reads (the studio, the API, the run
console) still work so the org's members can see what they previously
ran. The reason is recorded on the audit row.

The handler also accepts `pending_deletion`, the soft-delete state that
`DELETE /api/admin/orgs/{id}` writes together with a purge deadline:
posted here it blocks the org without that deadline, and the purge
sweeper only lists orgs whose `purge_after` has passed.

What the nightly purge (02:00 UTC, on the one replica holding the
`org-purge-sweeper` lease, plus a catch-up at each lease term's start)
removes once that deadline has passed
([pkg/cloud/orgsweep/sweep.go](../pkg/cloud/orgsweep/sweep.go)): every
run of every team the org still lists — a team deleted through the team
door took no runs with it, and the purge no longer sees them
([flow-org-team-lifecycle.md](diagrams/flow-org-team-lifecycle.md)) — one
by one through the run store, with the objects it owns in the bucket (`artifacts/`, `attachments/`, `tools/`,
the IR objects `ir/<run>-bundle-ir-<digest>-<nonce>.json` (compiled IRs),
`ir/<run>-bundle-<digest>.json` (bundle snapshots) and the legacy `ir/<run>.json`,
`sessions/`, `runfiles/` under the run id); then every team-scoped
and org-scoped Mongo collection, the audit rows keyed by the org AND by
each of its teams, the org's sealed credentials and routing policies; then
the identity rows (teams, memberships, invitations, the org). What it
leaves, on purpose: the `users` rows and their SSO links — a user outlives
their orgs and may be re-invited; erasing an account is a separate,
explicit gesture — a user's own sessions and personal forfait. The order
is the safety: no Mongo row is swept while a run's objects are still in
the bucket, so a failed or interrupted purge leaves the org pending and
the next sweep, on any replica, resumes it. A run that is not terminal
(running, queued, paused) is not deleted — the engine
may still write its objects — and withholds the sweep the same way until
it ends: cancel it to let the purge finish.

`ITERION_ORG_PURGE_RUN_BATCH` bounds the run deletes one pass attempts
per org (a run delete is paginated S3 work; failed attempts count): once
reached, the pass stops before any collection sweep, logs `resumes at the
next sweep`, and the org is purged over several nights. Unset or `0` is no
bound — the org goes in one pass; a value that is not a non-negative
integer refuses to start the server rather than read as `0`.

**Restoring during a purge.** `POST /api/admin/orgs/{id}/restore` is
accepted as long as the org is `pending_deletion`, including after its
`purge_after` has passed. The purge re-reads the org before every run
delete and before its first collection sweep, so a restore stops it at the
next step — but the runs a pass already deleted (with their objects) are
gone for good: a restore after the deadline, or between two nights of a
batched purge, returns the org without them. The sweep logs it as a
warning: `left purge eligibility mid-purge … N run(s) already deleted`.

**A purge that never finishes.** A run whose delete keeps failing (a
bucket permission, an object under legal hold), a run that never ends, or a
run row the purge cannot take — an `_id` that is not a string, or a deletion
whose cleanup state is not a boolean (an array included), both named in the
warning (past 20 such `_id`s, the rest are counted) — keeps the org
`pending_deletion` with a warning each night —
`orgsweep: purge org <id> … could not be deleted, the Mongo sweep is
withheld`. Fix the cause (cancel the run, repair the bucket access) and the
next sweep finishes. No retry clears a row the purge cannot take: repair
the row, or name the org in `ITERION_ORG_PURGE_FORCE_SWEEP`. When the
objects cannot be deleted at all, set
`ITERION_ORG_PURGE_FORCE_SWEEP=<org id>` on the server and restart it: the
purge of that org goes past the runs it cannot delete, names each in a
warning, and leaves their objects in the bucket — unattributed, so record
the run ids from that warning before removing the variable.

UI path: Admin → Organisations → Acme → toggle status.

### 1.5 Audit log

Every control-plane mutation is recorded, and every sign-in — accepted or
refused, every provider ([pkg/audit/audit.go](../pkg/audit/audit.go),
[ADR-157](adr/157-authentication-events-join-the-audit-log.md)):

```bash
# All platform-level actions (super-admin and org status changes).
curl "https://iterion.example.com/api/admin/audit?limit=100"

# Filter by action token or actor.
curl "https://iterion.example.com/api/admin/audit?action=org.status_changed"
curl "https://iterion.example.com/api/admin/audit?actor=$USER_ID&from=2026-06-01T00:00:00Z"
```

The stable action tokens (grep `auditTenant`/`auditOrg`/`auditPlatform`
call sites for the full list):

> `org.created` · `org.updated` · `org.status_changed`
> · `org.settings_updated` · `org.deletion_scheduled` · `org.deletion_canceled`
> · `org_member.added` · `org_member.role_changed` · `org_member.removed`
> · `org_invitation.created` · `org_invitation.deleted`
> · `team.created` · `team.updated` · `team.status_changed`
> · `team.caps_updated` · `team.deleted` · `member.added`
> · `user.password_changed`
> · `user.password_reset` · `user.sessions_revoked` · `user.erased` · `member.removed`
> · `member.role_changed` · `invitation.created` · `invitation.accepted`
> · `invitation.deleted` · `byok.created` · `byok.updated` · `byok.deleted`
> · `secret.created` · `secret.updated` · `secret.deleted`
> · `binding.created` · `binding.updated` · `binding.deleted`
> · `webhook.created` · `webhook.updated` · `webhook.rotated` · `webhook.deleted`
> · `trigger.subscription.created` · `trigger.subscription.updated` · `trigger.subscription.deleted`
> · `plugin_source.created` · `plugin_source.updated` · `plugin_source.deleted`
> · `config_share.created` · `config_share.rotated` · `config_share.deleted`
> · `pat.created` · `pat.revoked` · `pat.disabled` · `pat.enabled` · `pat.purged`
> · `dlq.replayed` · `dlq.discarded` · `ir_copies.adopted` · `ir_copies.adopt_failed`
> · `auth.login.succeeded` · `auth.login.failed`
> · `run.launched` · `run.forked` · `run.deleted` · `run.retry.*`

`run.launched` is one tenant row per launched run, whatever launched it,
keyed by the run id (`target_id`). A launch that returns an error but may
still have left a run behind — its run persisted before the failure, or a
queue publish that reports failure after the message may have landed —
writes its row too, with `meta.outcome: may_have_started`; a launch
refused before anything could execute writes none. The actor is the principal the launch
ran under: the signed-in user for a Studio, CLI or API launch — the
operator's "launch now" on a pipeline card included (`actor_kind:
user`), the webhook principal `webhook:<config-id>` for an inbound
delivery (`actor_kind: webhook`), and a daemon of this process for the
rest (`actor_kind: system` — `scheduler:<bot>`, `board-dispatcher`,
`trigger-spine`; the local pipeline-admission loop is wired too but
runs only outside cloud mode, where no audit store exists, so its actor
never appears in a cloud log). `meta` names the bot, the workflow file,
the repository, the `trigger` — the run's own provenance when it has one
(`dispatcher` | `schedule` | `studio_chat` | `webhook`), else the client
that asked (`studio` for a browser, `api` for the CLI or any other API
client), absent for a daemon — and the `delivery_id` or `schedule_id`
that caused it; never the launch vars. IP and user-agent are recorded
when an HTTP request served the launch (a webhook row carries the
delivery's source address), empty for a daemon. Every launch surface
crosses one choke point
([pkg/server/runs_launch_audit.go](../pkg/server/runs_launch_audit.go)),
and a test keeps it the only one. A fork is a new run that crosses no
launch: `POST /api/runs/{id}/fork` writes `run.forked` instead — the
operator as actor, the child run as `target_id`, `meta.parent_run_id`
naming the run it was forked from. A resume continues an existing run
and writes no row.

Every row that holds a **credential pin** — which stored key or secret a
lane spends, and where that credential is sent — records the pins in its
`meta`, so repointing one is never a banal edit in the trail. The pins
are ids, URLs and host names, never a value, a fingerprint or a last4:

| action | pin fields in `meta` |
|---|---|
| `webhook.created` · `webhook.updated` | `forge_base_url` (`""` when none), `key_overrides` (provider → api key id), `secret_overrides` (workflow name → secret id) |
| `trigger.subscription.created` · `.updated` · `.deleted` | `bot_id`, `repo`, `connection_id`, `invocation`, `enabled`, `origin`, `key_overrides`, `secret_overrides` |
| `binding.created` · `binding.updated` | `secret_id`, `allowed_hosts` (the list), `context_secret_id` |
| `schedule.created` · `schedule.updated` | `key_overrides` |
| `plugin_source.created` · `plugin_source.updated` | `git_url` (userinfo dropped), `secret_id` |
| `forge.connection.created` | `forge_base_url` |
| `forge.connection.webhook_base_url` | `webhook_base_url` |
| `config_share.created` | `repo` (userinfo dropped), `repo_origin` (`scheme://host[:port]`, lower-cased, default port dropped) |

An edit (`*.updated`, `forge.connection.webhook_base_url`) records each
pin field's new value under its name and, when the edit changed it, the
prior value under `<field>_before` (`forge_base_url_before`,
`secret_overrides_before`, …): an edit that repoints a pin and a later
one that restores it are two rows that each show the swap. An empty map
or list is the recorded "no pin". Grep `credentialPinAudit`
([pkg/server/audit_credential_pins.go](../pkg/server/audit_credential_pins.go))
for the writers.

Two scopes: tenant rows and platform rows (super-admin only at
`/api/admin/audit`). A tenant row is keyed on a team or on an org, and each
route lists its own key: `GET /api/teams/{id}/audit` (team admins) the
team-keyed rows, `GET /api/orgs/{id}/audit` (org admins) the org-keyed
ones — the org mutations and every accepted sign-in. Each row carries the
actor's IP + user-agent + a small `meta` blob (never secret material).
Mongo TTL: **400 days**
([pkg/audit/audit.go:RetentionDays](../pkg/audit/audit.go)).

Sign-ins follow their own rules. An accepted one (`auth.login.succeeded`)
is a tenant row on the **org** the session is active in — read it at
`GET /api/orgs/{id}/audit`, not on the team route — actor = the account,
`meta.method` one of `password` `github` `google` `oidc` `org_sso`
`desktop` (`oidc` is every deployment-wide connector but the two built-in
ones, the one the deployment names `sso` included; `org_sso` is an org's
own IdP), `meta.flow` when the session is the side effect of a
registration, a password change or a reset, `meta.provider` the connector
slug, `meta.team_id` the active team. A refused one (`auth.login.failed`)
is a **platform** row with no tenant — a refusal names no org, and an org
admin must not read attempts on addresses that are not their members —
with `meta.reason` typed (`unknown_account`, `bad_password`, `locked`,
`disabled`, `password_change_required`, `link_required`, `sso_restricted`,
`ticket_invalid`, `reset_token_invalid`, `agent_binding`,
`password_changed_sign_in`, `error`, …) and, where the attempt named an
address, `meta.subject_hash`: a 16-hex **peppered** HMAC of the address
under a key derived from the signing key, never the address itself and
never a bare hash of it (reversible by dictionary). The digest lets you
follow one campaign on one address:

```bash
curl "https://iterion.example.com/api/admin/audit?action=auth.login.failed&from=2026-11-01T00:00:00Z"
```

A refusal's `target_id` is the account only where the server resolved it
(the self-service password change, a desktop ticket's account, a password
change committed without a session — `password_changed_sign_in`, beside
its `user.password_reset` / `user.password_changed` row); an attempt by
address names the address only through the digest. A session refresh
writes no row (the session lineage records it). An OIDC callback refused
before an identity resolves — an expired or replayed state, a failed code
exchange, an error the IdP returned — writes no row: it names no subject,
and the server's `Warn` log is its trace; the login-CSRF guard
(`agent_binding`) is the exception and is recorded.

**What the recorded IP is, and what bounds a flood.** The recorded IP is
the client the server can name, never with its port: a forwarded header is
read only from a peer inside `ITERION_AUTH_TRUSTED_PROXY_CIDRS` (chart
`config.auth.trustedProxyCidrs`, the private ranges by default), otherwise
the socket's address ([trusted proxies](environment-variables.md#trusted-proxies-server)).
The per-IP rate-limit bucket keys on that same address, widened to its /64
for IPv6. With no trusted range behind an ingress, that address is the
ingress pod's, and the whole instance shares one bucket. What bounds the
rows, per route: `POST /api/auth/login` and
`POST /api/auth/password/change` also limit per attempted address (burst
5, 5/min), so one address cannot be hammered faster than that, but
attempts spread over many client addresses are not bounded;
`POST /api/auth/password/reset/confirm` and
`POST /api/auth/desktop/exchange` have the per-IP bucket only;
`POST /api/auth/register` its own (burst 3); the OIDC callback has no
limiter, and each of its rows costs a full IdP round trip. A request the
limiter throttles (429) reaches no sign-in and writes no row.

### 1.6 User admin — force a password rotation

```bash
# List users (paginated with ?offset=&limit=; ?q= narrows the page to the
# accounts whose email starts with it, plus the one whose id equals it).
curl "https://iterion.example.com/api/admin/users?limit=200"

# Find one account without paging — a prefix match (case-insensitive), not a
# substring, so it rides the unique index on `email`. Knowing only the middle
# of an address still means paging.
curl "https://iterion.example.com/api/admin/users?q=alice@"

# Force a password change on next login.
curl -X PATCH https://iterion.example.com/api/admin/users/$USER_ID \
  -d '{"status":"pending_password_change"}'
```

Setting the status to `pending_password_change` sends a password sign-in
to the rotation via `POST /api/auth/password/change` (the standard
auth-rotation endpoint also covers the bootstrap and post-reset flows) and
refuses an SSO sign-in (the login page shows `sso_error=password_change_required`);
meanwhile it refuses every refresh and every credential a session would
mint — a team switch, a personal access token, a WebSocket ticket, an SSO
link — and
refuses the account's personal access tokens: the user's open sessions end
at their next renewal, within the access-token lifetime, 15 minutes by
default, and the rotation itself revokes every session born before it. An
account that signs in through SSO only has no password to rotate: its way
out is the emailed reset ("Forgot your password?"), which sets a password
and the account active — or an administrator setting the status back to
`active`. Disabling the user (`status:"disabled"`) refuses every login
attempt while keeping their data, and ends every session, revokes every
personal access token and removes every SSO identity a signed-in session
connected once the status has landed; a revocation that fails answers `500`
with the account disabled — repeat the request. The super-admin declared
with `ITERION_BOOTSTRAP_ADMIN_PASSWORD` is the exception: the next
restart's reconciliation (§1.1) sets it active and super-admin again — the
sessions, tokens and identities the disable ended stay ended — so remove
the `ITERION_BOOTSTRAP_ADMIN_*` declaration before disabling that account
for good. Disabling keeps the person's data; erasing them is §1.11.
Until ADR-191's slice 1 is deployed, the reset of a disabled account is
refused (`422`, "re-enable the account before resetting its password"):
reset an account a thief holds while it is enabled, which revokes its
sessions and replaces its password. From slice 1 on, an account a thief
holds — its password and a factor it planted — is taken back in that
order: disable it, which nothing the thief does on the account delays —
a token of a session the disable ended, presented again at the sign-out
route, writes nothing —, reset it while it is disabled, then set it
`pending_password_change`; re-enabling it before the reset lets the
thief sign in again and keep the reset conflicting
([ADR-191](adr/191-a-session-carries-its-assurance-and-every-session-mint-passes-the-second-factor-gate.md)
§8).

**Change an account's email** — the support case of an owner who lost the
mailbox, or a deployment without SMTP (where the owner cannot confirm a new
address themselves):

```bash
curl -X PATCH https://iterion.example.com/api/admin/users/$USER_ID \
  -d '{"email":"new.address@example.org"}'
```

The address moves at once — no confirmation link, you vouch for it — in
the same write as any other field of the request. Both addresses get a
notice, the audit log gets `user.email_changed` naming both, and the
account's pending self-service change and password-reset links end. The
address left stays the account's own until it is erased: no other account
can take it ([ADR-185](adr/185-an-account-email-changes-only-on-proof-of-the-new-mailbox.md)).
`409 email_taken` when another account holds or held it;
`409 email_declared_by_operator` for the `ITERION_BOOTSTRAP_ADMIN_EMAIL`
account (change the declaration instead). The studio's Users drawer has the
same action.

#### Recovering an account in Studio

Open **Admin → Users** and inspect the account drawer. **Recovery pending**
means the account still needs independent proof. Confirm ownership using
your support procedure before resetting a password. A reset invalidates
sessions. Once the records step is active it can also remove authenticators
and recovery codes and disable personal access tokens. A disabled account
stays disabled. The owner must change the temporary password.

Deliver the temporary password through your approved private channel.
Studio shows it once. If a retry returns only a receipt, check the account
before authorizing another reset. If Studio warns that a removal only
reached the primary, follow the [recovery procedure](#11-bootstrap-the-super-admin)
and confirm the result after failover. A pending manual provider rotation
or dispatch needs a status check before anyone repeats it.

### 1.7 DLQ triage

When a run exhausts its NATS redelivery budget (default 8) the runner
**parks** a copy on the DLQ stream and flips the run to
`failed_resumable` ([pkg/runner/loop.go](../pkg/runner/loop.go), look
for `parking on DLQ`). The same park happens when a run's queue message
is rejected for a **schema version mismatch** through the whole
redelivery budget during a rolling upgrade — its reason header reads
`queue: schema version: …` and the recovery procedure is
[docs/cloud-queue-schema-rollout.md](cloud-queue-schema-rollout.md). Triage:

```bash
# List parked messages. cursor advances; next_cursor=0 means exhausted.
curl "https://iterion.example.com/api/admin/dlq?limit=20"

# Peek (full RunMessage payload).
curl "https://iterion.example.com/api/admin/dlq/$SEQ"

# Replay (re-publish onto iterion.queue.runs, then delete from DLQ).
curl -X POST "https://iterion.example.com/api/admin/dlq/$SEQ/replay"

# Discard permanently.
curl -X DELETE "https://iterion.example.com/api/admin/dlq/$SEQ"
```

A replay is only a delivery, so it is refused (409, the copy kept) when a
runner would drop the message on admission: the run cancelled, finished,
failed, waiting for an answer, rewound for an explicit resume, queued again
since the message was published, or parked on a code no redelivery changes —
`DLQ_PARKED` included, the code every park writes. A message that carries its
admission's capacity places (`capacity.holds`) is also refused on an
operator-paused run (the pause released them) and on a run whose retry is armed
(the retry sweeper resumes it). A parked run is recovered
by **resuming** it (`POST /api/runs/{id}/resume`, `iterion remote runs
resume`), which re-queues it as a new attempt at the current schema version;
discard the parked copy afterwards. The refusal names the way out.

A message whose compiled IR was offloaded (its payload carries an `ir_ref`)
names an IR copy in the bucket. The replay re-references that copy, so it
outlives the message's new life; once the reaper has reclaimed it — past
`ITERION_IR_COPY_RETENTION`, 9 days after the last message that named it by
default — the replay is refused (409) with the same way out: resume the run,
which publishes a fresh copy, then discard the message (ADR-186).

**IR copies written before the ledger.** The reaper reclaims the copies the
ledger records, and a server records each copy before writing it. The copies
written by an earlier release are recorded once, after the deployment that
ships the ledger:

```bash
iterion remote api POST /api/admin/ir-copies/adopt
# {"seen": <copies in this page>, "adopted": <newly recorded>, "next": "<key>"}
iterion remote api POST '/api/admin/ir-copies/adopt?after=<next>'   # until next is ""
```

Each call lists one page of `ir/` (5,000 objects), so it answers well inside
the client's timeout; call again with `after=<next>` until `next` comes back
empty. The calls are idempotent — a page adopted twice adopts nothing — and
audited, a failed page included (`ir_copies.adopted`,
`ir_copies.adopt_failed`, whose `next` names where to resume). A replay of a
message whose copy was never adopted adopts it on the way, when its object
still exists.

Behind the scenes
([pkg/queue/nats/dlq.go](../pkg/queue/nats/dlq.go)): each DLQ message
carries `Iterion-DLQ-Reason`, `Iterion-Run-Id`, `Iterion-Tenant-Id`,
`Iterion-Num-Delivered` headers so the list view explains *why* it
parked without re-decoding the body. Replay salts the `Nats-Msg-Id`
with the DLQ sequence so JetStream's dedup window can't silently swallow
the second attempt; the new in-flight run is admitted through the
launch gate like any other publish.

### 1.8 Orphan sweeper

A runner pod that dies between claiming a run and writing its terminal
status strands the run row in `running` (or `queued`) forever — UI
shows an eternal spinner, `iterion resume` rejects ("not a resumable
status"). The orphan sweeper closes that gap
([pkg/server/queue_sweeper.go](../pkg/server/queue_sweeper.go)):

- Scans every 60s for `queued` past the redelivery window + margin
  (~2 h 40 with the defaults: a resume that meets a held run lease may
  wait out the runner's lease ceiling) or `running > 10 min` AND no current
  NATS-KV lease.
- CAS-flips matched rows to `failed_resumable` so `iterion resume` (or
  the studio Retry button) lights up.
- Bumps `iterion_runs_orphan_recovered_total`. Set the
  `IterionOrphanRunsRecovered` alert (default in the starter pack) to
  catch pod churn early.

The PrometheusRule pack ships the alert at
`increase(iterion_runs_orphan_recovered_total[30m]) > 0`.

### 1.9 SMTP configuration

Transactional email (invitations + self-service password reset) is opt
in. Without SMTP, iterion falls back to a `LogMailer` that prints
would-be messages at WARN level — fine for dev, useless for production
([pkg/mail/log.go](../pkg/mail/log.go)). Configure via env on the
server pod:

| Env var | Required | Effect |
|---|---|---|
| `ITERION_SMTP_HOST` | yes (enables real mailer) | Relay hostname |
| `ITERION_SMTP_PORT` | usually 587 | TCP port |
| `ITERION_SMTP_USERNAME` | yes (typically) | SMTP AUTH user |
| `ITERION_SMTP_PASSWORD` | yes (typically) | SMTP AUTH password |
| `ITERION_SMTP_FROM` | yes | Envelope + From header, e.g. `iterion <no-reply@example.org>` |
| `ITERION_SMTP_STARTTLS` | default `true` | Upgrade before AUTH (only disable against `localhost`) |

The chart's `config.smtp.*` block fills the first four; the
chart's `secrets.smtp.{username,password}` (or
`secrets.smtp.existingSecret`) carries the credentials
([charts/iterion/templates/secret-smtp.yaml](../charts/iterion/templates/secret-smtp.yaml)).
When `ITERION_SMTP_HOST` is set, the boot log shows
`server: SMTP mailer enabled (host=…)`. `/api/server/info` exposes
`email_enabled` so the SPA hides the forgot-password link when it's
off.

### 1.10 Legal pages

The legal notice, privacy policy, terms of use and accessibility statement
are deployment configuration ([ADR-160](adr/160-legal-content-is-deployment-configuration.md));
the chart's `config.legal.*` block fills every variable below
([cloud-admin.md](cloud-admin.md#legal-pages-configlegal)).

| Env var | Required | Effect |
|---|---|---|
| `ITERION_LEGAL_DOCUMENTS_DIR` | no | Directory of `<slug>.md` markdown files (`mentions-legales`, `confidentialite`, `cgu`, `accessibilite`), read once at startup; a stray or empty file refuses the start |
| `ITERION_LEGAL_CONTACT_EMAIL` | no | The `mailto:` contact every legal page offers |
| `ITERION_LEGAL_ACCESSIBILITY_STATUS` | no | `non_compliant` \| `partially_compliant` \| `compliant`; empty = not published |
| `ITERION_LEGAL_ACCESSIBILITY_DATE` | no | Date the statement was established, `YYYY-MM-DD` |
| `ITERION_LEGAL_ACCESSIBILITY_RATE` | no | Conformance rate in percent from a full audit; refused without a status |

`/api/server/info` carries a `legal` block (configured documents, contact,
status) the SPA reads to decide which links to show.

### 1.11 PrometheusRule + PodMonitor

The chart's `metrics.podMonitor.enabled=true` deploys a PodMonitor that
scrapes both server and runner `/metrics`; `metrics.prometheusRule.enabled=true`
ships the starter alert pack
([charts/iterion/templates/prometheus-rule.yaml](../charts/iterion/templates/prometheus-rule.yaml)).
Both depend on the prometheus-operator CRDs being installed in the
cluster — without them, helm will skip the resource.

`/metrics` is **ClusterIP-only** by design; never expose it through an
Ingress. See [quotas-and-limits.md](quotas-and-limits.md) for the
exhaustive metric list and
[charts/iterion/README.md](../charts/iterion/README.md) for the chart
values.

### 1.11 Erase an account (right to erasure, GDPR art. 17)

An erasure request reaches the DPO or you; verify the requester's identity
out of band, then erase the account — from the studio (Admin → Users →
the account's file → "Effacer le compte (anonymisation)"), the CLI
(`iterion remote admin users erase <user-id> --yes`) or the API:

```bash
curl -X POST https://iterion.example.com/api/admin/users/$USER_ID/erase
```

The account is **anonymized, not deleted**
([ADR-159](adr/159-identity-data-lifecycle-erasure-by-anonymization.md)):
its row keeps its id as a pseudonym — every run, audit row, note and secret
that named the account still does — under the marker
`erased-<id>@erased.invalid` and the terminal status `erased`. Everything
that names or lets in the person goes: name, password, GitHub orgs, SSO
identities, org and team memberships, pending invitations addressed to it,
push subscriptions, its own LLM subscription credentials (forfaits) and
credential-pool pledges, its personal API keys and secrets; its sessions
are **deleted** (they carry the IP and user agent of each sign-in), its
personal access tokens revoked; the run notes it wrote name its id instead
of its address; the config-share edits it made lose their IP and user
agent; the audit rows it acted in lose their `ip`, `user_agent`,
`meta.email` and `meta.subject_hash`, and the rows naming it otherwise —
an administrator's act on it, an invitation addressed to it — lose the
`meta` keys and keep their actor's IP. Its personal organization is
scheduled for the nightly purge, after the 24-hour grace of any
organization deletion. The act is one platform audit line, `user.erased`,
under your identity, carrying the counts of what was removed — keep the
request's reference in the ticket that tracked it. The account carries
the `erased` status from the request's first write, so nothing signs it in
while the erasure runs, nor after a failure that interrupts it; an access
token already minted is refused at its next request, as after a disable.

Refusals: your own account (`422 self_erasure` — another super-admin
erases it); the last owner of a shared organization (`409
last_org_owner`, naming it — transfer the ownership or delete the
organization first). An erased account admits no further console write
(`409 user_erased`) and owns no new organization (`422`). The route is
idempotent: a second call answers `200` with `already_erased: true`, and a
`500` is answered by repeating the request — its `user.erased` line, written
anyway, carries `incomplete: true`.

Backups taken before an erasure hold what it erased until they age out
([cloud-backup.md](cloud-backup.md)); a dump is never edited. A
restoration brings the audit log back to the restored point too, so the
erasures to replay are read on the LIVE deployment — the `user.erased`
lines since the dump, beside the DPO's request register — and replayed
one request per account before any route reaches the restored server
([restore drill](cloud-backup.md#restore-drill), step 6).

---

## Part 2 — Org admin (team owner / admin)

You're a member of one or more orgs and your role in at least one is
`admin` or `owner`. Everything here is self-serve from the studio:
`https://iterion.example.com/teams/<id>` for the team's own settings,
`https://iterion.example.com/integrations` for the integrations the team
consumes.

### 2.1 Create an inbound webhook from the studio

UI: **Integrations → Webhooks** (`/integrations?tab=webhooks`) →
"Create webhook".

1. Pick a **provider**: GitLab, GitHub, Forgejo/Gitea, or Generic.
2. Pick the **bot scope**: one bot, several bots, or "wildcard" (any
   bot the catalog ships — needs an explicit checkbox; flagged in
   audit).
3. (Optional) project allowlist (e.g. `acme/repo`, `acme/*`, or `*`).
4. (Optional) event allowlist (defaults are sensible per provider).
5. (Optional) `key_overrides` mapping a provider → BYOK key id so this
   webhook bills against a specific key (see
   [webhooks.md](webhooks.md#key_overrides--pin-a-byok-key-per-webhook)).
6. (Optional) `launch_vars` — operator-pinned vars stamped on every run.

Iterion mints an `iwh_…` token shown **exactly once**. Copy it and the
URL `/api/webhooks/<provider>/<id>` and paste them into the forge:

- **GitLab** — Settings → Webhooks → URL + Secret Token. Tick "Merge
  request events" and "Comments" (for `/revi`).
- **GitHub** — Settings → Webhooks → Payload URL + Secret. Content-type
  `application/json`. Subscribe to "Pull requests" only.
- **Forgejo/Gitea** — Settings → Webhooks → Target URL + Secret. Pick
  "Pull Request" events.
- **Generic** — your own client. Send `X-Iterion-Webhook-Token: iwh_…`
  in the request header.

CLI equivalent:

```bash
curl -X POST https://iterion.example.com/api/teams/$TEAM_ID/webhooks \
  -H "Authorization: Bearer $TOKEN" \
  -d '{
    "name":     "GitLab MR review",
    "provider": "gitlab",
    "bot_ids":  ["review-pr"],
    "project_allowlist": ["acme/*"]
  }'
# Response: { "config": { ... }, "token": "iwh_…" }
```

Rotate later via `POST /api/teams/{id}/webhooks/{webhook_id}/rotate` —
a fresh `iwh_` is returned and the HMAC seal is refreshed in lockstep.

The full reference (auth modes, per-provider filters, idempotency, the
`/revi` command) lives in [webhooks.md](webhooks.md).

### 2.2 Add generic secrets and bind them to a bot

A **generic secret** is a string value the org wants its bots to use —
a forge personal-access-token, a deploy key, etc. A **bot-secret
binding** ties a stored secret to one bot under the name the workflow
declares in its `secrets:` block, optionally narrowing the egress
allowlist further than the workflow does (ADR
[docs/adr/018](adr/018-bot-secret-binding-egress-enforcement.md)).

```bash
# 1. Store the secret (team-scoped). Returns metadata only; the
#    plaintext is sealed at rest.
curl -X POST https://iterion.example.com/api/teams/$TEAM_ID/secrets \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"name":"gitlab_pat","value":"glpat-xxx","allowed_hosts":["gitlab.example.com"]}'
# Response: { "id": "sec_…", "name": "gitlab_pat", "last4": "…", … }

# 2. Bind it to the review-pr bot under the workflow name "forge_token"
#    with hosts intersected to gitlab.example.com only.
curl -X POST https://iterion.example.com/api/teams/$TEAM_ID/bots/review-pr/bindings \
  -d '{
    "secret_id": "sec_…",
    "secret_name_for_workflow": "forge_token",
    "allowed_hosts": ["gitlab.example.com"]
  }'
```

UI path: **Integrations → Secrets** (`/integrations?tab=secrets`) → "Add
team secret"; then **Integrations → Bot secrets** → pick review-pr →
"Add binding" → kind `secret` → pick the stored secret. The same dialog's
`context` kind binds a pinned document instead (source repository, ref,
path, optional read credential), and the bindings table shows each row's
kind plus the engine's `degraded` flag when a launch could not
materialise it.

The full binding resolution chain (user > binding > team) and what
`allowed_hosts` enforces is in
[secrets-reference.md](secrets-reference.md).

#### Binding a context document to a bot

A binding of **kind `context`** ties REFERENCE MATERIAL — not a
credential — to one bot: a file inside a git repository the operator
controls, materialised as a run attachment of **every** run of that bot
(schedules and webhook launches included), under a name the workflow
declares in its `attachments:` block (ADR
[147](adr/147-operator-bound-bot-context-is-a-pinned-source.md)).

```bash
curl -X POST https://iterion.example.com/api/teams/$TEAM_ID/bots/doki/bindings \
  -d '{
    "kind": "context",
    "secret_name_for_workflow": "handbook",
    "context": {
      "git_url": "https://gitlab.example.com/org/doki-context.git",
      "ref": "v1.4.2",
      "path": "handbook/pricing.pdf",
      "secret_id": "sec_…"
    }
  }'
```

- `secret_name_for_workflow` is the name the workflow declares in
  `attachments:` — here `handbook`. A name the workflow does not declare
  delivers a file no node can reach, so the binding is skipped (and
  flagged) rather than stored unread.
- **Pin a tag or sha in `ref`.** A moving branch makes the document
  change under the operator's feet — the silent-drift failure the whole
  pinned-source design exists to prevent
  (`pkg/pluginsource`'s doctrine, reused).
- `context.secret_id` is the READ credential (a stored team-scoped PAT
  or deploy key), referenced by id, never inlined; omit it for a public
  repository. A context binding exposes no secret to the workflow —
  `secret_id` at the top level stays empty for this kind.
- Precedence when several sources claim the same attachment name:
  **author < operator < launch** — a bundle's `attachments/` default is
  the author's suggestion, a context binding overrides it, and a
  per-launch upload overrides both.
- A binding that cannot be materialised (remote refuses the pin, path
  missing from the checkout, document past the size bound) does NOT fail
  the launch: the run proceeds without it, and the binding is flagged
  `degraded_reason` on the list endpoint until a launch resolves it
  again. The flag is the readout — a silently missing context is the
  defect this feature exists to fix. Note the bound applies to the
  delivered document (default 50 MiB), not to the fetch: the clone of
  the source repository is depth-1 but otherwise unbounded, so point
  bindings at small dedicated context repositories.

On the wire the document travels as a run attachment (blob-store
reference in cloud), so the runner pod reads it through the ordinary
attachment contract — no queue-message change.

### 2.3 Watch usage

UI path: `/orgs/<id>` → Usage. The run/cost counters are **org-scoped**
(they sum every team in the org), so the view and the API are both keyed
on the org:

```bash
curl https://iterion.example.com/api/orgs/$ORG_ID/usage
```

The view fields are documented in
[quotas-and-limits.md](quotas-and-limits.md#reading-usage). Members can
read it; only admins can change the underlying limits (that's the
super-admin's
`/api/admin/orgs/{id}` endpoint above).

### 2.4 Read the team audit log

```bash
curl "https://iterion.example.com/api/teams/$TEAM_ID/audit?limit=100"
# Filter:
curl "https://iterion.example.com/api/teams/$TEAM_ID/audit?action=byok.created"
curl "https://iterion.example.com/api/teams/$TEAM_ID/audit?actor=$USER_ID"
```

UI path: `/teams/<id>` → Audit log.

**Requires team admin** (not just membership) because rows expose
member emails and IPs. Tokens are stable and listed in §1.5.

### 2.5 Invite members

```bash
# Mint an invitation token. The token is returned exactly once.
curl -X POST https://iterion.example.com/api/teams/$TEAM_ID/invitations \
  -d '{"email":"bob@acme.example","role":"member"}'
# Response: { "invitation": { … }, "token": "…" }
```

UI path: `/teams/<id>` → Team access → "Invite a member".

When SMTP is configured, the new member receives an email with a link
to `${PUBLIC_URL}/invitations/accept?token=…` (the SPA accept page,
which resolves the token via `GET /api/auth/invitations/lookup`) and
creates an account from there: the sign-up form shows the team, org,
roles and inviter and locks the email to the invited address. In
invite-only sign-up mode the registration accepts the invitation and
lands the new account on the team it joined; in open sign-up mode the
registration does not consume it, and the account lands on the accept
page, where one click joins the team. Without SMTP, the in-band response token
must be sent to them out-of-band (email / chat / SMS).

Invitations expire in 7 days; revoke with
`DELETE /api/teams/{id}/invitations/{invite_id}`.

### 2.6 Personal access tokens for CI

PATs (`iap_…`) are long-lived bearer credentials for programmatic API
access where the 15-minute JWT + refresh dance is impractical
([pkg/pat/pat.go](../pkg/pat/pat.go)). They authenticate **as the
issuing user** with that user's role (including super-admin if
applicable); v1 has no scope axis.

```bash
# Mint a PAT pinned to one team, expiring in 90 days.
curl -X POST https://iterion.example.com/api/me/tokens \
  -d '{"name":"github-actions","team_id":"team_…","expires_in_days":90}'
# Response: { "pat": { … }, "token": "iap_…" }

# Use it on any /api/* request as the bearer:
curl https://iterion.example.com/api/runs \
  -H "Authorization: Bearer iap_…"

# List + revoke.
curl https://iterion.example.com/api/me/tokens
curl -X DELETE https://iterion.example.com/api/me/tokens/<token_id>
```

UI path: `/account` → Personal access tokens.

Every PAT's lifetime is capped by `ITERION_PAT_MAX_TTL` (a Go
duration; **`2160h` = 90 days when unset**). `none` sets no ceiling, and
says so in the startup log; any other value that does not parse as a
duration, or is not positive, refuses to start the server. The ceiling
binds twice:

- **at mint** — a missing or longer expiry is clamped to now + the
  ceiling ([pkg/server/pat_routes.go:clampPATExpiry](../pkg/server/pat_routes.go));
- **at every use** — a token stops authenticating at its *effective*
  expiry, the earlier of its own `expires_at` and `created_at` + the
  ceiling ([pkg/pat/pat.go:Token.Usable](../pkg/pat/pat.go)). This binds
  tokens minted before the ceiling was set or lowered: lowering it
  retires every token older than the new value at once. A row with no
  `created_at`, or one more than a minute in the future (the clock skew
  tolerated between replicas, `pat.MaxClockSkew`), is refused while a
  ceiling is in force. The bearer resolution, the derivation chokepoint, the WS
  tickets a token mints and the `GET /api/me/tokens` view (whose
  `expires_at` is the effective expiry) all read this one predicate.

Mitigations against the unscoped-bearer risk: the optional team pin
(scoped membership re-checked on every use), the optional expiry, the
platform `ITERION_PAT_MAX_TTL` ceiling (90 days by default, read at every
use), instant revocation, and audit rows on
create / revoke. Member removal kills the PAT immediately — the
membership re-check at every use returns "token team unavailable".

### 2.7 Agora devices

Agora ([ADR-194](adr/194-the-agora-relay-numbers-ciphertext-and-judges-nothing.md))
is off by default, at two levels:

1. the server: `ITERION_AGORA_ENABLED=true` (chart: `config.agora.enabled`).
   Off, its routes and its pages do not exist;
2. each organization: Governance → **Enable Agora for this organisation**, or
   `PATCH /api/orgs/{id}/settings {"agora_enabled": true}` by an org admin.
   Off, no device is approved and the tokens already given answer
   `403 not_enabled` until it is on again.

A person approves each of their devices from the client, on `/agora-auth`:
they pick one organization, and the client receives a token (`iag_…`) that
opens `/api/agora/` and nothing else. The browser sees a one-time code, never
the token. A code shown on screen is for the client that asked for it: tell
your members to give it to nobody.

A token lives `ITERION_AGORA_TOKEN_MAX_TTL` from its issuance (chart:
`config.agora.tokenMaxTtl`; `2160h` = 90 days unset, `none` for no limit, an
invalid value refuses startup). It is read at every use, so lowering it ends
the older tokens at once. Renewing takes a new approval, and keeps the device.

A device ends for good when its owner revokes it (Account → Access tokens),
on **Sign out everywhere**, when an admin disables or erases the account or
ends its sessions, and when the account leaves the organization. It also
stops, and takes a new approval, when the account enrols its first second
factor or an admin resets its password. The org's audit log holds
`agora.device_granted`, `agora.device_renewed` and `agora.device_revoked`.
The other ends are counted on the row of the act that caused them.

### 2.8 What the Agora relay keeps

The relay is part of the server: numbered logs of encrypted entries, their
access lists, and the key packages by which a device can be added while it is
offline. It holds no key and reads no message. Whoever operates it does see
which device writes to which log, when, and how much.

| Setting (chart: `config.agora.limits`) | Default | What it bounds |
|---|---|---|
| `ITERION_AGORA_ENTRY_BYTES` (`entryBytes`) | 1048576 | One entry, before base64. At most 8388608 |
| `ITERION_AGORA_WAIT_SECONDS` (`waitSeconds`) | 30 | How long a wait is held, an hour at most. A proxy in front of the server must allow more |
| `ITERION_AGORA_RETENTION_DAYS` (`retentionDays`) | 45 | How long an entry keeps its content. At most 36500 |
| `ITERION_AGORA_REQUESTS_PER_MINUTE` (`requestsPerMinute`) | 600 | The requests of one device |
| `ITERION_AGORA_TAKES_PER_MINUTE` (`takesPerMinute`) | 60 | The key packages a device takes, and those taken of a device |
| `ITERION_AGORA_WAITS_PER_DEVICE` (`waitsPerDevice`) | 8 | The waits a device has open on one replica. Each reads the database every second |
| `ITERION_AGORA_ORGANISATION_BYTES` (`organisationBytes`) | 5368709120 | All that is kept for an organization |
| `ITERION_AGORA_DIRECTORY_BYTES` (`directoryBytes`) | 16777216 | What one account adds to its organization's directory, for the whole life of it. Administrators of the organization have no such limit |

Each takes a whole number from 1 to the maximum above, or else to a million
for a rate or a count, and to 2^50 for a volume. Any other value refuses
startup. A refusal by one of them names it in `setting`, without the prefix and in lower
case. Rates are counted in Valkey when it is configured
([quotas and limits](quotas-and-limits.md#prometheus-metrics)), and per replica
otherwise; volumes are counted in Mongo.

Once an hour, one replica empties the entries past their retention, forgets
the key packages that expired, and counts each organization's volume again. It
does so with Agora off too. An emptied entry keeps its number for as long as
its log, and weighs 512 bytes. The directory is never emptied.

An administrator of the organization lists every log and closes any of them,
and changes who is on its access list, from an Agora client. They still read
only the logs whose list they are on. Closing is for good. The relay writes no
audit row for these acts.

What an account has on the relay goes with its access: its key packages when
its devices are revoked, and its places on the access lists when it leaves the
organization or is erased. Its entries stay until the retention empties them:
they name a device, not a person. Purging an organization removes everything.
A restored backup keeps nothing of the relay:
[cloud-backup.md](cloud-backup.md#restore-drill), step 5.

---

## Where things live

| Topic | File |
|---|---|
| Full chart values + secret table | [charts/iterion/README.md](../charts/iterion/README.md) |
| Inbound webhook reference (auth modes, per-provider behaviour) | [webhooks.md](webhooks.md) |
| Quota / metering / denial reasons / metrics | [quotas-and-limits.md](quotas-and-limits.md) |
| Every kind of secret + where it's resolved | [secrets-reference.md](secrets-reference.md) |
| Every REST endpoint + auth class | [cloud-rest-api.md](cloud-rest-api.md) |
| Control plane vs data plane + queue internals | [cloud-architecture.md](cloud-architecture.md) |
| The operator runbook (chart install, secrets, NetworkPolicy) | [cloud-deployment.md](cloud-deployment.md) |
| The end-user-side flows (login, BYOK, OAuth-forfait) | [cloud-user.md](cloud-user.md) |
