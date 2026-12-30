# ADR-191 — A session carries its assurance, and every session mint passes the second-factor gate

- **Status**: Accepted
- **Date**: 2026-12-15
- **Deciders**: jo (the direction and nine arbitrations, numbered as the record cites them: 1. the monotone cascade; 2. per-provider trust in an identity provider, Google and GitHub always getting the local factor; 3. the super-admin posture; 4. the set of factors; 5. the WebAuthn classes after the advisory; 6. TOTP under SHA-512 with SHA-1 accepted; 7. personal access tokens minted without proof refused after the grace; 8. enrolment on an identity-provider proof kept; 11. an access removal no majority acknowledged left a documented residual rather than held outside the database, on 2026-12-17), Claude (the design, and, decided by the session on delegated design authority (the operator asked for the loop to continue with design changes allowed), 9. the first enrolment of an account flagged links protect owes each link's fresh proof, or the administrator's reset, and 10. every credential act is one multi-document transaction), Codex gpt-6-astra (the adversarial review of the plan: 29 findings, 27 adopted, 2 adjusted)
- **Amends**: [ADR-156](156-bearer-token-hashing-doctrine.md) — from slice 1, a pepper — for a code below 128 bits, and for the keyed digest that binds a credential act's id to its inputs, every password and secret value left out of it — derives from the `secrets` key ring by HKDF-SHA-384, its key id stored with each batch or record, not from the JWT signer's `derivedKey`
- **Amends**: [ADR-181](181-exact-runs-are-born-behind-a-compiled-capability-and-the-v8-cut-is-the-drain.md) — its migration runner gains explicit-only steps: a `migrate epoch` run that names no step neither censuses, applies nor verifies one (`Registry.Select`), and the steps this record registers are such steps: `mfa-records-armed` for slice 1, the two that arm second-factor enforcement, for slices 3 and 4, and one per later slice that adds a protection source, a factor kind or a primary kind, for slices 6, 7 and 8; and a server reads the ledger again after joining the registry, amending ADR-181's boot floor; `--abort` refuses those steps, which never go back to absent; and the swap that records a step's first `apply-start` stamps its `At` with the store's clock (a Mongo pipeline update with `$$NOW`; the FS twin's host clock), and the runner keeps the stored entry
- **Amends**: [ADR-190](190-a-password-hash-is-sealed-under-the-secrets-key-ring-and-rehashed-at-login.md) — from slice 1 on, its re-seal tool's records, report and refusals, and its bootstrap rule's mechanism: the account's credential-change claim and the passes that end what the account minted before and after the write (`claimCredentialChange`, `GrantUnderRevocation`, `endMinted`, the grant-revocation-pending marker) give way to one transaction on the account's credential version (§8), its decision 3's bootstrap paragraph then describing slice P's mechanism only, the claim taken beside the version until `mfa-records-armed`'s apply record is read, so slice P's writers that take it serialise with slice 1's acts during the rollout
- **Relates to**: [ADR-157](157-authentication-events-join-the-audit-log.md) (every session mint is audited) · [ADR-159](159-identity-data-lifecycle-erasure-by-anonymization.md) (erasure reaches every personal record) · [ADR-190](190-a-password-hash-is-sealed-under-the-secrets-key-ring-and-rehashed-at-login.md) (the runner's pre-claim hook and the arming poller this record shares, and the bootstrap rule it adopts)
- **Formerly**: ADR-189 in #4334 and #4335, before it landed; 189 is the hosted-runners record
- **Serves**: [#4334](https://github.com/iterion-cloud/iterion/issues/4334) · epic [#1407](https://github.com/iterion-cloud/iterion/issues/1407)

## Context

An iterion cloud account has no second factor: a password is the whole credential
([cloud-admin](../cloud-admin.md) §5). The account it opens holds org secrets (BYOK keys, OAuth
subscriptions, forge credentials), mints personal access tokens, administers members, and
launches runs that spend. A stolen password takes all of it.

Three facts of the code shape the answer.

1. **A gate placed in `Login` would be bypassed.** At least six other paths open a session
   without passing through it:
   - the OIDC callback and the org SSO callback ([oidc_service.go](../../pkg/auth/oidc_service.go));
   - the desktop SSO ticket redeemed on another replica (`RedeemDesktopLogin`);
   - registration, open or by invitation;
   - the password-reset confirmation, which opens a session on the proof of a mailbox alone;
   - the forced password rotation;
   - the in-session password change, which revokes every session of the account and opens a new
     lineage.

   Refresh and the team and org switches then re-sign access tokens from the lineage without
   opening a new one.
2. **The server already reads the session on every request.** `CheckStanding`
   ([derive.go](../../pkg/auth/derive.go)) re-reads the account and the session lineage behind
   every access token. What a session proved can therefore live server-side, on the lineage,
   instead of in a claim the server would have to trust.
3. **The NSA advisory of 2026-12-01**, in
   [Valsorda's reading](https://words.filippo.io/nsa-advisory/), treats 256-bit elliptic curves
   (P-256, Curve25519) as probably broken or much weaker, by a classical attack. Nearly every
   passkey in use today signs with ES256 (P-256).

## Decision

### 1. Several factors behind one seam

`pkg/auth/mfa` defines a `Method`:
- its kind;
- its NIST level (`aal1` below AAL2, `aal2`, `phishing_resistant`);
- its cryptographic class;
- enrolment, challenge and verification.

The gate knows methods only through this interface: adding a factor is one more implementation,
never a branch in the gate. Recovery codes implement it too, as a method of their own kind.

A **primary credential** signs in on its own: a password, a link to an identity provider, a
passwordless passkey. A **second factor** completes a sign-in: TOTP, a WebAuthn second factor.
Recovery codes and the email OTP stand beside the second factors without being one (§2, Rule 8).

The methods:
- **TOTP** (RFC 6238, implemented over the standard library), level `aal2`:
  - HMAC-SHA-512 with a 64-byte seed is preferred.
  - At enrolment, the confirmation code is checked under SHA-512 and under SHA-1 of the same
    seed. An authenticator app that ignores the algorithm parameter is detected there and
    switched explicitly to **SHA-1, accepted by default in the `symmetric_legacy` class**:
    audited, and removable by the platform policy. HMAC-SHA1 has no known attack; P-256 does,
    per the advisory.
  - The seed is sealed at rest under the `secrets` key ring, with the id of the key that sealed it,
    and the re-seal tool carries it to the current key (§8).
  - Replay is refused by a strictly monotone compare-and-set on the last accepted time step.
- **WebAuthn** as a second factor, through `github.com/go-webauthn/webauthn`, level
  `phishing_resistant`:
  - The whole credential record, attestation included, is sealed at rest under the ring, with its
    key id, and the re-seal tool carries it (§8). This protects the server's storage only: the
    browser saw the public key at registration.
- **Recovery codes**, level `aal2`, beside the factors rather than one of them (§4):
  - Ten codes of 80 bits each, single use; a regeneration replaces the whole batch.
  - Below 128 bits, ADR-156 forbids a bare SHA-256, so they are stored as HMAC-SHA-384 under a
    pepper. The pepper is derived by HKDF-SHA-384 from the `secrets` key ring
    (`KeyRingSealer.DeriveKey(kid, label)`, which slice 1 adds to the ring), never from the JWT
    secret: the deployment signs with a single key `k0`, and rotating it would silently void every
    code. The key id is stored with each batch, whose pepper cannot be re-derived without its
    codes: an unconsumed batch keeps its key in the ring until it is consumed or regenerated (§8).
- **Email OTP**, level `aal1`, off by default:
  - Only the platform policy allows it; an org or a team may refuse it again. Its proof counts at
    an org or a team only (§2, Rule 6).
  - Never the second factor beside a proof that carries `mail`, such as a password an email
    reset set.
- **Passwordless passkeys**: discoverable credentials with user verification required, level
  `phishing_resistant`. Such a proof is multi-factor by itself (§2, Rule 8). Their records are
  sealed as a WebAuthn second factor's are.

A remembered device feeds the risk evaluation, never a proof.

### 2. A session carries its assurance, immutably

- **Where it lives.** A session lineage carries the proofs that opened it: a list of `{factor_id,
  factor_version, method, class, level, at, anchors}`. `at` is when the gate verified the proof,
  or, for an identity provider's proof, the authentication time its ID token asserts or, when it
  asserts none, the callback's time (§6). An identity provider's proof also keeps what its ID token
  asserted and the key that signed it (§6); whether it counts as several factors is decided from
  them at each read, under the trust its provider holds then. The list is written when the lineage
  is created and copied as is by every refresh rotation (`writeSuccessor`), so every row of a
  lineage carries the same proofs. A read during the rotation window (the old row retired, the
  successor not yet written) finds them on the retired row.
- **How it is read.** `CheckStanding` reads it from the stored session and sets it on the
  request's `auth.Identity`. The access token carries `amr` and `auth_time` for display only; no
  decision reads them.
- **A step-up opens a new lineage**, carrying the proofs of the one it replaces and its own, and
  revokes the old one. The SSO links the old lineage wrote move to the new one in the same write
  (`OIDCLink.SessionLineage`), so the old lineage's token, presented later, is refused and removes
  nothing. The assurance is therefore never raised in place: no race with a refresh rotation, and
  a stolen copy of the old bearer does not inherit the step-up.
- **How the level is computed.** The achieved level comes from the proofs still admissible. A
  recent weak proof does not refresh an old strong one.
- **What a missing assurance means.** A session or a personal access token without one was opened
  or minted before slice 1: it holds the stand-in proof slice 1's migration gives it, read at its
  first read by slice-1 code when the migration has not reached it yet (Rule 4). It is never
  inferred from the factors the account has enrolled.

**Provenance: what a proof depends on.** One model decides where a proof counts, in place of a
rule per recovery path: a new credential type or identity provider joins it by naming its
anchors, its writers and its removers.

- **Rule 1 — anchors.** An anchor names a party outside the platform's control whose control
  alone was enough to create a credential or a role grant. There are two kinds:
  - `org:<id>/<provider>`: one identity provider of an org, each its own anchor (an org may
    configure several). The org's GitHub-team gate counts as one of them, `org:<id>/github`, for
    the role grants it writes (§3);
  - `mail`: the account's mailbox, whichever address the account holds.

  Nothing else is an anchor: the account's own secrets (trusted on first use, the assumption
  every second factor rests on), a deployment-level identity provider (the operator chose it)
  and the platform administration (an administrator's reset, the bootstrap reconcile, the
  offline CLI). A credential without anchors is **untainted**. A proof carries the anchors its
  credential holds once the challenge that verified it has re-anchored (Rule 5).
- **Rule 2 — signing in is not counting.** Every primary credential linked to an account signs
  in: anchors never refuse a sign-in. They decide where a proof counts toward a second-factor
  requirement (Rules 6 to 8), and through that what the session may do (Rules 9 to 11).
- **Rule 3 — enrolled, protected, `recovery_pending`.**
  - An account is **enrolled** while it has a second factor, held or not (Rule 11), or an
    unconsumed recovery code on record.
  - It is **protected** while it is enrolled, has a passwordless passkey, has a link that carries
    no `mail` to a provider flagged `idp_satisfies_mfa`, a flag on Google's or GitHub's connector
    or issuer being void (§6), from the moment `mfa-records-armed` is read (§9), or has had its
    factors reset by an administrator, or is an administrator the bootstrap leaves holding none
    (§8), once `mfa-records-armed` is read, and has not enrolled since. Each of these is a source
    of its protection.
  - **Protection is sticky.** An act that takes a source away — removing a factor, a passkey or the
    last recovery code, unlinking a flagged provider, turning its flag off, re-pointing or deleting
    the provider, purging its org (§6) — leaves the account protected, even while another source
    remains, unless the act is untainted: every proof that authorized it is untainted — for an act
    a personal access token makes, every one of its frozen proofs — and, for an act on an org's
    configuration, the actor's grant in that org carries no anchor (§3). An act no proof authorized
    never ends a protection: a reuse revocation's removal, the link flow's own undo, an
    administrator's disable, the bootstrap reconcile's removal of the account's links (§8), the
    purge of a deleted org, a boot or a discovery that voids a flag (§6), and any act that met no
    step-up — one made before its category is armed, or through a personal access token where no
    category asks (§3). An untainted act ends only the source it takes, never a protection kept so:
    that ends only with the account's own `account_security` step-up proven by untainted proofs
    only, or with an administrator's reset. Where a protection so kept is a flagged link's, and the
    account was neither enrolled nor holding a passwordless passkey when the act took it, its first
    enrolment takes the administrator's reset path (§4), even once that step-up has ended the
    protection.
  - A protected account one of whose primary credentials carries `mail` is
    **`recovery_pending`**. The state ends when no primary credential carries `mail` any more —
    re-anchored (Rule 5), replaced (Rule 4) or removed — or when the account's protection ends.
    Nothing else follows from it: such a credential counts nowhere (Rule 6), meets no step-up
    (§3) and signs in only beside a cleaner proof (Rule 11). The Studio and the admin console
    show the state, and an audit row records its start and its end.
- **Rule 4 — a credential records what authorized its write.** A credential records, when it is
  written, the union of the anchors of the proofs its write was authorized on, and never sheds
  them on its own: Rule 5 is the one way down. An org or a team role grant records its anchors
  the same way (§3).
  - Written in a session, those proofs are the proofs of the most recent challenge of the
    lineage (its sign-in or a step-up) whose proof met the write's step-up category (§3), and the
    re-proof the request itself carries (the current password of a password change). An act that
    met no step-up (§3) records the lineage's most recent challenge, and a write a personal
    access token makes records every one of the token's frozen proofs (§7).
  - A link to an org's provider also carries that provider's anchor, always.
  - A primary credential written in a session — a link, a password, a passwordless passkey —
    also records what the account level trusted at that moment, its own provider's anchor added
    for a link: it never counts there for more (Rule 6).
  - Slice 1's migration records what slice 1 would have recorded on everything written before it.
    It runs eagerly over every account as the apply of slice 1's own explicit-only step,
    `mfa-records-armed` (§9), and slice-1 code does the same lazily before then: the records of an
    account that carry no anchor field — its sessions, tokens, links, grants, the grants it
    granted, the invitations it minted — are computed for every record of the account at once, at
    the first slice-1 read of any of them, the granters' grants included to their fixpoint, before
    any of them is stored, and stored by a compare-and-set on the field's absence; slice-1 code
    that removes a primary, a grant, a provider or an account computes them first. Slice-1 code
    always writes the anchor field, the empty set included; what a field that does not match its
    record means follows from the next bullet. As far as the store tells it:
    - a session or a personal access token holds a stand-in proof: a primary credential's, at
      `aal1`, that asserts no authentication time. It carries the anchors of every primary
      credential its account holds, as the migration records them, read once, so that a primary
      removed later changes nothing, and those of the org providers the account's audited sign-ins
      name (ADR-157). What the session or token authorizes carries it, and so do the tokens the
      session mints, the lineages its step-ups open, and a pending invitation it minted, which
      takes the stand-in as its `members` step-up;
    - a link to an org's provider records that provider's anchor; a link a session wrote (its
      lineage recorded) also those of every primary credential of its account no session wrote,
      and of the org providers the account's audited sign-ins name. It counts at the account level
      for no more than what the primaries no session wrote count for there together, its own
      provider's anchor added: the anchors the migration adds narrow where its proofs count, never
      widen the account level;
    - a link that records no session lineage and was written after its account (`CreatedAt`) is
      taken for an auto-link and records `mail`, an account's settings link written before session
      lineages were recorded (#2715) included;
    - a team grant whose `Membership.Source` names an SSO sign-in (`oidc_sso`) records the
      anchors of its team's providers, those whose `OrgSSOProvider.TenantID` is that team, and one
      the GitHub-team gate wrote (`github_sso`) `org:<id>/github`; whatever its source, a team
      grant records
      each provider of its team that the account links and whose `DefaultRole` is at or above
      the grant's role, since `grantMembership` keeps the source of a grant it upgrades
      (`oidc_service.go:888`);
    - an org grant records its own `OrgMembership.Source` where present (`MigrateTeamsToOrgs`
      writes it, `migrate_orgs.go:115`, and `backfillOrgRole` maps a team admin or owner to an org
      admin, `:263`), what the account's team grants in that org record, and the anchors of the
      org's providers the account links; where the org runs or ran the GitHub-team gate, as its row
      or its `org_sso.*` audit rows say, and the account links GitHub, also `org:<id>/github`;
    - a grant whose `Membership.InvitedBy` names an account (`service.go:2367`, `:2567`), and a
      role an org's audit row says another account set (`member.role_changed`, `auth_teams.go:402`;
      `org_member.role_changed`, `orgs_routes.go:343`; `org_member.added`,
      `team_lifecycle_routes.go:60` to `:111`), also records what that account's grants in the org
      record, as migrated, to a fixpoint, and the org providers its audited sign-ins name;
    - a link to a provider no row holds any more, or a login row naming one, records an anchor
      naming it (its slug, `oidc-org-<uuid>`, `orgsso/types.go:45` to `:62`), which no level
      trusts;
    - a password records none.

    What the migration cannot tell is listed in the Consequences.
  - **An annotation is bound to what it annotates.** Every provenance annotation names, by a
    digest, the fields of the base record it annotates: a password's anchors, its hash; a grant's
    anchors, its role; an org provider's trust settings — its flag, `required_amr`, family and
    reopened classes —, the five-tuple they stand under (§6), in a record of their own that no
    binary before slice 6 writes; a session's or a token's proofs, its lineage. A mismatch means
    that a binary which does not know the annotation wrote the base record: during slice 1's
    rollout, after a rollback before a claim, through the hatch or the boot race (§9), or a later
    slice's annotation against an earlier binary. Code that knows the annotation then takes the
    conservative reading of that kind of record:
    - a password reads as `mail`, standing at the account level for what its field recorded
      (Rule 6), as a mailed reset of that password would;
    - a grant carries `mail`, joined to what the migration reads for a grant with no field — its
      `InvitedBy`, the actors its org's audit rows name, to their fixpoint, and their audited
      sign-ins, with every primary of those actors as read — and to what its field holds;
    - a provider's trust settings are void, an act no proof authorized (Rule 3; §6);
    - a session or a token without assurance written after `mfa-records-armed`'s claim is
      restricted, or refused for a token; one written before the claim takes the stand-in: the read
      stored at the account's first slice-1 read joined to what the record's own first read finds,
      and a successor row of a lineage whose other rows carry proofs takes those proofs;
    - a factor, a passwordless passkey or a recovery-code batch is never held (Rule 11).

    The records apply binds every account's password field, naming none where the account has no
    password, so a password with no field after it reads as `mail`. A field naming another hash, or
    none past the records apply, is first bound as its conservative reading, which a slice-1 read
    stores. A writer that knows the annotation and rewrites the base record without changing what
    it means — the login rehash and re-seal of ADR-190 (#4336), the sealing step's apply,
    `password-hashes --apply`, the bootstrap re-seal — binds the annotation again in the same
    compare-and-set, which requires the field to name the hash it replaces, keeps the arm steps and
    the time the annotation carried, and records no provenance: a rewrite never turns a mismatch
    into a match; the sealing step and the re-seal tool run from a binary that knows the annotation
    once slice-1 code has written fields.

    An annotation, and a removal a slice-1 remover records, also names the arm steps its writer's
    binary knew and carries the time of its write, which a step's claim, stamped with the
    database's time, is compared to with the clock-skew bound (§9): one written after the claim of
    any step the reading binary knows — `mfa-enforcement-armed`'s, `mfa-step-up-armed`'s and the
    later slices' alike — by a binary that lacked that step reads as written by a binary that does
    not know the annotation — a password as `mail`, a removal as one no proof authorized, a factor,
    a passkey or a code batch as never held —, and a step claimed after that time never counts
    against it. Every slice-1 writer of a password stamps it, the in-session change included. Slice
    1 keeps, beside each account, a record of its links and passkeys: each entry records what the
    credential counts for at the account level and its provider. The credential's writer writes the
    entry, the re-anchoring that narrows the credential (Rule 5) rewrites it in the same write, and
    slice-1 removers drop it in the write that removes; nothing refreshes it on a read. A
    credential the record names that is gone, with no slice-1 removal recorded, was removed by an
    act no proof authorized (Rule 6), which from then keeps binding what that credential met (§4):
    a gone passkey was a source of protection, and a gone link was one when its provider's trust
    record was on at any time since its entry was written and since the account's protection last
    ended, and the link carried no `mail` (Rule 3). Slice-1 code writes, with a link's entry, its
    provider's trust record, off, when none exists, and slice 6's apply writes one for every
    provider that has none; the trust record keeps its on and off history, which outlives a
    re-point, the provider's deletion and its org's purge, so a trust record absent reads as on.
    Whether a credential is a source is never a stored bit. The platform role carries an
    annotation, read at every super-admin branch (§3). Before the records step's claim, a role no
    slice-1 writer annotated reads as its flag does, as today. The step's pre-claim hook, once its
    fleet watch has passed and while the step's ledger entry records no `apply-start`, writes a new
    snapshot record beside the step, under an id of its own and never over another — in the FS
    twin, a file of its own beside its ledger — with the accounts that hold the role, a majority
    acknowledging that write within the ledger's bound, and refuses when the write fails or goes
    unacknowledged, leaving at most a record no reader names, which by-id storage makes harmless:
    the runner's contract for a refusing `PreApply` reads "writes nothing any reader names". The
    claim's swap, a compare-and-set on the version of the entry the hook read, records the
    snapshot's id at the entry's level only while that field is empty, and the `apply-start` event
    carries it for audit; a later claim after a census, whose new apply record replaces the last
    (`Entry.Apply`), and a `--resume` never replace it, and a failover that rolls the claim back
    rolls the id back with it. Slice P's runner ships that entry-level field, set once by the
    claim's compare-and-set (`Entry.ClaimSnapshot`, `pkg/migrate/ledger.go:85`, ADR-190 (#4336)).
    Once `apply-start` is recorded the hook writes nothing, so the first claim's record is the
    claim's snapshot, never retaken: a snapshot a racing `--apply` wrote, before another run's
    claim or after it, is named by no entry and never read, and takes nothing from the one the
    entry names. From the claim on, a role no slice-1 writer annotated reads as set when the
    snapshot names its account, whether or not the apply has reached it, and as unset otherwise
    until a super-admin sets it again through a `platform` step-up, or the bootstrap grants it at
    the declared address, binding its annotation (§8). A role a slice-1 writer annotated reads by
    that annotation alone, written before the claim or after it: one a binary that does not know
    the annotation then rewrote to another value reads as unset, before the claim too, whatever the
    flag or the snapshot names. Neither the row's `updated_at`, which every write of the account
    moves (`pkg/identity/mongo.go:390`), its login stamp included (`stampLogin`,
    `pkg/auth/service.go:834`), nor the `user.updated` audit row, a detached best-effort insert
    (`pkg/server/audit_helper.go:90-106`), decides it. An older binary's grant between the
    snapshot's read and the claim reads as unset; an older binary's revocation then grant after the
    claim, of an account the snapshot names that no slice-1 writer annotated, reads as set, the
    role that account held at the claim; and an older binary's rewrite of a role to the value its
    annotation already names still matches, since no stored field tells that write from none. These
    residuals last only while older binaries still write, in the boot race and through the hatch. A
    grant's annotation is bound to the audit row of its write, so a role rewritten and written back
    does not match; a writer that writes no audit row — `grantMembership`
    (`oidc_service.go:872-893`), the team-to-org migration (`migrate_orgs.go:120`), the erasure's
    restored ownerships (`erase.go:374`) — binds the role's digest and the write's time instead.
    The digest is SHA-384 over the stored value the older binary writes. The binding is read
    wherever slice-1 code reads the record, the migration and a step-up included.
  - Every writer and remover, and what it records or how it is judged:

| Writer or remover | Code | Anchors recorded, or judgement |
|---|---|---|
| Registration, open or by invitation, emailed or not | `registerOpen`, `registerWithInvitation` | none: the first credential of a new account |
| First sign-in through a deployment-level provider, creating the account | `loginWithExternal` | none |
| First sign-in through an org's provider, creating the account | `loginWithExternalForOrg` | the provider's; the role it provisions carries it too |
| Password reset by email | `ConfirmPasswordReset` | none on an unprotected account, whose mailbox already held it; `mail` on a protected one, standing at the account level for the password it replaced (Rule 6); every session of the account is revoked |
| Auto-link onto an existing account, outside any session of its owner | `loginWithExternal` (`trustedAutoLinkProviders`), `canAutoLink` | `mail`, and the provider's for an org's; a link that carries `mail` protects nothing (Rule 3); refused, as every link written there, on an account flagged links protect while it is neither enrolled nor holding a passwordless passkey, and on one whose first enrolment takes the administrator's reset path (§4) |
| Link from a session | `LinkExternalToUser` | the authorizing proofs', and the provider's for an org's; it records the lineage that wrote it |
| Password change in a session | `ChangePassword` | the authorizing proofs', the current password's re-proof included, without which a session writes none (`password_reset.go:384`, `:541`); written before `mfa-step-up-armed`, it is proven when the password its re-proof proved is, and otherwise only signs in until a sign-in proves it (§3) |
| Address change by the account itself | `RequestEmailChange` (`POST /api/me/email`), then `ConfirmEmailChange` (`POST /api/auth/email/confirm`) | writes no credential; an `account_security` step-up that also re-proves the current password, so an account without one sets one first; `mail` names the new mailbox from then on; the pending change records the lineage its request came from, and the confirmation, a door that outlives that session and an act on the account (§8), writes the address through the standing helper on that lineage (§3), so a raise that commits between its generation read and its write (`pkg/auth/email_change.go:436-440`, `:460`, today two operations) refuses it |
| Rehash or re-seal of the same password | the login rehash and re-seal of ADR-190 (#4336), the sealing step's apply, `password-hashes --apply`, the bootstrap re-seal | no provenance: the annotation bound again to the new hash in the same compare-and-set |
| Forced rotation | `ChangePasswordPending` | the anchors of the password it proves, and what that password stood for at the account level; the designation the password it proves holds, whoever wrote that password — an administrator's or the offline reset, the bootstrap, or the account itself (§8) —, unless a verifier the bootstrap replaced verifies the password it proves, which it checks (§8) |
| Administrator's reset | `ResetPasswordByAdmin` | a temporary password with no anchor under `pending_password_change`; it removes the second factors, recovery codes and passwordless passkeys, and leaves the account protected until it enrols |
| Offline reset | `iterion admin mfa reset` | what the administrator's reset writes and removes, the temporary password included |
| Bootstrap reconcile, at every boot | `bootstrapAdmin`, `bootstrapAdminDrift` ([server.go](../../cmd/iterion/server.go)) | the declared password, with no anchor, on the account at the declared address, which every creation path reserves; every reconcile that installs it, grants the platform role or re-activates the account ends every session and SSO link and revokes every token in one transaction with its credential writes (ADR-190 (#4336), §8); it removes the factors, recovery codes and passkeys only on a rotation, a declared password other than the one it last installed, or on an account with no verifier it can open, and one whose verifier verifies the declared password keeps them, whether it installs it again over a drift, re-activates the account or grants the role; a rotation removes them, marks the account, writes the password, moves the current verifier among the replaced ones and records the new verifier in that transaction, so the password it replaces is refused from its commit on, a rollback of the Secret included, no marking that holds the declared plaintext designates a password a replaced verifier verifies — with none declared a marking cannot tell, and designates the stored one it finds —, every act that verifies a presented password checks it against the replaced verifiers, so such a password proves no enrolment however it was designated, and, with no password declared, no boot designates a password over a marking that designates none (§8); the verifier is an Argon2id hash of the declared password last installed, sealed under the `secrets` key ring, and a boot is judged against the verifier it read: none recorded or none a ring key opens on a drift, or one naming another password on an aligned boot, reading as a rotation; a declared password a verifier it replaced verifies is refused, drifted or aligned, never installed nor judged again, while a ring key opens that verifier; once `mfa-records-armed` is read, the account it leaves holding none is protected until it enrols on the declared password, as after the administrator's reset (§8); its link removal is a removal no proof authorized (Rules 3 and 6); a rehash or a re-seal of the same password removes nothing, and an aligned restart its verifier confirms writes no credential |
| Temporary password the bootstrap re-issues, at a boot with no password declared, until `mfa-records-armed` is read | `bootstrapAdmin` (`cmd/iterion/server.go:1989-2031`), on an administrator still `pending_password_change` | none: only the issuance event and account id logged, the account's sessions ended under ADR-190 (#4336) (`grantUnderRevocation`, `cmd/iterion/server.go:2008`); a boot re-issues it only when a committed read finds no apply record of the step, and from the step on re-issues and logs nothing, so the offline reset's temporary password stands (§8) |
| Status or address set by an administrator | `PATCH /api/admin/users/{id}` | writes no credential, adds and removes no anchor, and is an act on another account all the same, committing on its account's credential version, which it moves for an address, and on its account's platform role and status, read again and compared, a status it sets writing its account's standing stamp — a disable, a raise, committing on no version and reading its account's platform role again (§8, *Raises*) —, writing its account's row first, reading its actor's standing and role again and writing its actor's row (§8); the forced rotation a `pending_password_change` leads to records the anchors of the password it proves |
| Enrolment of a second factor or a passwordless passkey | enrolment (§4) | the proofs' of the challenge that proved it |
| Recovery-code batch, issue or regeneration | enrolment, `account_security` step-up | the proofs' of the challenge that issued it; a regeneration replaces the batch; refused on an account neither enrolled nor holding a passwordless passkey, whose first batch comes with its first enrolment (§4) |
| Role grant: an invitation accepted, a role changed | `registerWithInvitation`, `AcceptInvitationForExistingUser`, `applyOrgGrant` (through `planOrgGrantForTeam` and `planOrgGrantForNewAccount`), the member-role routes (`handleUpdateMember`, `handleUpdateOrgMember`, `handlePutTeamMember`, and `handlePutOrgMember`, a platform route) | the proofs' that authorized it — the granter's `members` step-up, an existing account's accepting session — those of the granter's own grant, and those the changed grant already carried; an org grant that mirrors a team grant carries that grant's |
| Role grant by a sign-in through an org's provider | `grantMembership` | the provider's, on a grant it writes or upgrades, beside those the grant carried, whose source it keeps (`oidc_service.go:888`); the org grant it mirrors is `member` at most (`OrgRoleForTeamRole`) |
| Role grant by the GitHub-team gate | `applyGitHubGrants` (through `grantMembership`), `planNewAccountGrants` and `applyNewAccountGrants` | `org:<id>/github`, at `member` at most (`capGitHubRole`); `reconcileGitHubGrants` removes what the gate granted |
| Owner grant of a team or an org an account creates | `createTeamIn`, `CreateOrgFor`, and `createPersonalSpaceIn` and `createPersonalOrg` for a new account | the proofs' that authorized the creation and, for a team, those of the creator's grant in its org; none for the personal space a new account is created with |
| Owner grants an interrupted erasure restores | `restoreOwnerships` | the grants it released, as they were |
| Org grants of the team-to-org migration | `MigrateTeamsToOrgs` (`iterion migrate orgs`) | those of the team grants they mirror |
| Email OTP | — | always `mail` |
| Unlink, removal of a factor or a passkey | `UnlinkExternal`, the factor routes | an `account_security` step-up; an unlink counts no proof made through that provider (§3), and one that would remove a flagged link protecting an account neither enrolled nor holding a passwordless passkey owes that link's own fresh proof (§4); Rule 3 judges a source it takes; one that met no step-up, through a token or before step-ups are armed, is a removal no proof authorized (Rule 6) |
| Deletion of a provider | `handleDeleteOrgSSOProvider` | leaves its links in place; judged as a re-point (§6), and Rule 3 judges the sources it takes |
| Deletion of an org | `handleAdminDeleteOrg`, then the nightly `PurgeOrg` (`orgsweep`) | a `platform` act that marks the org for deletion; past the grace, the purge removes its providers and keeps their links with no proof, so it never ends a protection |
| Sign out everywhere | `RemoveSessionSSOLinks` | removes every link a session wrote, as §3 judges it, but the oldest of an account without a password every link of which a session wrote (`DeleteSessionOIDCLinks`, `mongo.go:946`), whichever provider that is: an owner who wants a flagged provider's link gone unlinks it first; one that would remove a protecting flagged link owes that link's own fresh proof, as an unlink does (§4); one that met no step-up is a removal no proof authorized (Rule 6) |
| An administrator's disable | `PATCH /api/admin/users/{id}` (`auth_admin.go`), through `RemoveSessionSSOLinks` | removes every link a session wrote, but the oldest of an account without a password every link of which a session wrote (`DeleteSessionOIDCLinks`); no proof of the account authorizes it, so it never ends a protection, and what each removed link counted for at the account level keeps counting there (Rule 6) |
| The platform role | `PATCH /api/admin/users/{id}` (`is_super_admin`), the bootstrap (`bootstrapAdminDrift`, `CreateUserAndPersonalTeam`), and the erasure (`EraseUser`), which clears it | no anchor: the platform administration's; the patch is a `platform` act; the bootstrap grants it to the account at the declared address and binds its annotation (§8) |
| Reuse revocation | `removeReusedSSOLinks` | removes the links the revoked lineage wrote, and every link a session wrote when the reused session row predates lineages, which revokes every session of the account, keeping the oldest link of an account without a password every link of which it removes (`DeleteSessionOIDCLinks`, `mongo.go:946`); no proof authorizes it, so it never ends a protection, and what each link counted for at the account level keeps counting there (Rule 6); a lineage a step-up retired removes nothing |
| The link flow's undo | `RemoveFlowSSOLink`, at both of its call sites in the link callback | removes the link its own flow wrote when the write's answer was lost; no proof authorizes it, so it never ends a protection |
| Erasure | `DeleteOIDCLink` (`erase.go`) | removes every link of the erased account, which signs in no more |
| Step-up | the gate | moves the links the replaced lineage wrote to the new one (`OIDCLink.SessionLineage`) |

- **Rule 5 — re-anchoring only removes.** A challenge (a sign-in or a step-up) verifies a
  credential C together with the proof P of another credential. When P counts (Rule 7) at a
  level of the challenge's landing scope, and P's anchors, with C's own provider anchor when C
  links an org's provider, form a strict subset of C's anchors, C keeps that subset.
  - Only the proofs the challenge itself verifies take part: a proof the session already holds
    re-anchors nothing.
  - Several qualifying proofs: C keeps the smallest of their subsets when it lies inside all the
    others, and its anchors are unchanged otherwise.
  - Every candidate is judged on the anchors held before the challenge, so the result never
    depends on the order of the proofs.
  - An email OTP proof re-anchors nothing, and nothing re-anchors the mailbox.
  - The gate re-anchors before it evaluates the challenge, as a compare-and-set on the
    credential's version and the anchors it read, so a credential a writer replaced meanwhile
    keeps the anchors that writer gave it. Each change is audited.
- **Rule 6 — the trust of a level.**
  - The platform trusts untainted proofs only.
  - An org trusts untainted proofs and those whose every anchor names one of its own providers.
    A team trusts what its org trusts.
  - The **account level** — a request that selects no team and no org (§3) — trusts untainted
    proofs and those whose anchors every primary credential of the account counts for there. A
    primary credential counts there for the anchors it carries, except:
    - one written in a session counts for no more than the account level trusted when it was
      written, its own provider's anchor added for a link (Rule 4): no write widens the account
      level;
    - one that carries `mail` counts for what the password it replaced counted for there, a
      mailed one included, and is left out when it replaced none;
    - a removal that no proof authorized (Rule 3) keeps what the removed primary counted for at the
      account level, for a mailed password what the one it replaced counted for: a reuse
      revocation's, an administrator's disable's, the bootstrap reconcile's, an unlink's or a
      sign-out everywhere's that met no step-up, made through a personal access token or before
      step-ups are armed; no such removal widens the account level either, and it keeps binding at
      each level, until that level's deadline, what the removed credential met there (§4).

    With none left, untainted proofs only. It never trusts `mail`.
  - `mail` is trusted only in an email OTP proof, at an org or a team whose resolved policy
    allows that method, and never in a session another proof of which carries `mail`.
- **Rule 7 — a proof counts at a level** when the level trusts every anchor it carries
  (Rule 6), its resolved policy allows the proof's method, and, for a second factor, a recovery
  code or a passkey, accepts its class (§5), its algorithm and the transport its enrolment
  crossed (§4). The account level counts by the platform policy, a step-up's proof included;
  its step-up and enrolment fields are §4's.
  - A factor a rise excludes — a class withdrawn without being named broken, a method or a primary
    credential no longer allowed, an algorithm or the enrolment transport narrowed, at any setting
    level — still counts until the rise's hold date, at the level that made the rise and at every
    level that inherits it, for every minimum level of that setting level it met before the rise
    (§4). A class withdrawn as broken counts nowhere.
  - An identity provider's signature class decides only whether its `amr` is usable (§6).
- **Rule 8 — a requirement is met** when the session's proofs that count at the requirement's
  level include:
  - a primary credential's proof and the proof of a second factor, of a recovery code while the
    account has a held second factor whose method, class, algorithm and enrolment transport the
    requirement's level accepts, or one that counts there under a rise's hold (§4), or of an email
    OTP, the latter at or above the requirement's minimum level; or
  - one proof that is multi-factor by itself, at or above that level: a passwordless passkey
    verified with user verification, or an identity-provider proof whose `amr` §6 lets stand for
    the second factor.

  A primary credential's proof is at level `aal1`, a passkey's with user verification at
  `phishing_resistant`, and an identity provider's at `aal2` when its `amr` stands for the second
  factor, `aal1` otherwise.
- **Rule 9 — which requirements bind a session.** A request lands on a team, an org, the account
  level, or the platform for a platform-admin route (§3).
  - At every landing, the platform holds a super-admin to its `super_admin` requirement, under
    the platform's trust.
  - At a team or an org, each level the landing goes through — the platform, the org, and the
    team itself — holds the account to that level's requirement for the account's role there
    (§4), under that level's own trust (Rule 6).
  - At the account level, the account is held to every requirement that binds it in any of its orgs
    and teams, whichever level set it, under the account level's trust. Each brings its minimum
    level only, and only while its setting level accepts a primary credential, a method, a class,
    an algorithm and an enrolment transport, armed, that can meet it, a class a rise withdrew, and
    a primary credential, a method, an algorithm or a transport it narrowed, counting as refused
    from the rise (§4): the account level counts methods and classes by the platform policy
    (Rule 7). The email OTP alone is the exception: an import that its withdrawal, at the setting
    level or above it, would drop stays while the account's mailbox still counts at the setting
    level under that withdrawal's hold, for the minimum level it met there before (Rule 7), and
    goes at the hold date.

  A level's requirements bind an account that meets them, and one that fails them once the
  account's deadline at that setting level has passed or, inside a take-back window, for a failure
  at or below the minimum the cleared deadline remembered, from the date taken back (§4); until
  then the level binds it at the strongest requirement its credentials — held factors and
  multi-factor proofs — meet there, or met there before its own act, a removal no proof authorized,
  a class named broken or a rise's hold date took it (§4), and the rest only warns. No deadline is
  set before requirements are armed (§9).
- **Rule 10 — what an unmet requirement does.** A scope where no requirement binds the account
  restricts nothing, Rule 11's cases apart. Where a binding requirement is not met by the
  counting proofs of the session — of a personal access token, its frozen proofs (§7):
  - if the account holds credentials — its mailbox included, where the level allows the email
    OTP — whose proofs, Rule 5 applied between them, would meet it, the gate asks for them: a
    challenge at sign-in, which opens nothing until answered, and `step_up_required` afterwards;
    a personal access token is refused. The gate offers an answer only when the ceremony
    completes with it within `MaxFurtherAnswers` = 3 answers beyond the proofs already
    verified, the longest chain the methods need: a fresh primary, a held factor and the
    mailbox. A requirement that only a longer chain meets gets no offer: afterwards the request
    is refused `step_up_required` with no challenge, and the session is neither restricted nor
    offered an enrolment for it; at sign-in, the challenge leaves out an answer, a held factor
    included, whose every ceremony is longer, and offers the others, and a sign-in left with no
    answer to offer is refused `403 mfa_policy_not_met` with no challenge (an SSO sign-in lands
    on `sso_error=policy_not_met`);
  - otherwise the request reaches only the restricted credential (§4), and the gate offers the
    enrolment of a factor that would count there, or says why none can: every primary credential
    carries an anchor that level does not trust, or that level accepts no method the account can
    enrol, or the account's first enrolment takes the administrator's reset path (§4).
- **Rule 11 — a held factor is always asked.**
  - A second factor, a recovery code or a passwordless passkey is **held** when the platform allows
    its method and accepts its class, its algorithm and its enrolment transport, or, when a rise of
    the platform excludes it — a class withdrawn without being named broken, a method no longer
    allowed, an algorithm or the enrolment transport narrowed —, until that rise's hold date, armed
    or not (§4). A **held factor**, in this record, is one of these three, held.
  - A sign-in to an account that is enrolled or has a passwordless passkey, held or not, completes
    only once it has also proven one of the account's held factors, whatever their anchors, unless
    its primary proof is multi-factor by itself (Rule 8), counts at the account level, and the
    account holds a held factor. The challenge applies at every sign-in, or only on a risk signal
    where `on_risk` applies (§4); a sign-in whose primary proof does not count at the account level
    is always a risk signal, and so is one through a link that the account's first enrolment left
    unproven, until a sign-in proves it beside a held factor (§4), or through a link an act that
    met no step-up wrote, or a password such an act wrote that §3 leaves unproven, until a sign-in
    proves it as §3 says: until then that credential only signs in, its proof meeting no step-up
    and proving no first enrolment. The same account owes every step-up and every enrolment a held
    second factor's or passkey's proof or a multi-factor proof, and a recovery code's for
    `account_security` only (§3): never a primary credential's alone.
  - On a protected account, a sign-in whose primary proof carries `mail` completes only beside a
    held factor, a held passkey included whatever its anchors, or the proof of another primary
    credential that counts at the account level; the gate asks for one.
  - An account that is enrolled or has a passwordless passkey and holds no held factor reaches
    only the restricted credential (§4), whatever its primary proof: at sign-in and at every
    request of every one of its lineages, and its personal access tokens are refused. On a
    protected account, a lineage a `mail` primary proof opened with nothing cleaner beside it is
    restricted from its sign-in on. Both hold from the slice that ships them, armed or not
    (§9).

These rules give what would otherwise be exceptions:
- **Google- and GitHub-only accounts** are untainted: their factors count everywhere.
- **An SSO-only account** — its only primary credential a link to an org's provider — enrols
  factors that carry that provider's anchor. They count in that org and its teams, and at the
  account level, which trusts what all its primary credentials carry; never for the platform or in
  another org. A super-admin in that case gets a platform factor through an administrator's reset
  or, while it is unprotected (Rule 3), through an email reset: its mailbox already holds it, as it
  holds any unprotected account.
- **A factor enrolled through an org's provider** on an account that also holds an untainted
  primary credential becomes untainted the first time it is proven beside that credential.
- **A password an email reset sets** carries no anchor on an unprotected account, whose mailbox
  already held it, and `mail` on a protected one. There it counts nowhere, signs in only beside a
  cleaner proof, stands at the account level for the password it replaced, and a held factor
  cleaner than `mail` proven beside it re-anchors it.
- **A protection taken away through a tainted act stays.** An org's provider cannot strip an
  account of what protected it, even one source of several, itself or through an untainted
  account its grant made an admin, and then let the mailbox reset it untainted.
- **An auto-linked provider** carries `mail`: it protects nothing and counts nowhere until it is
  proven beside a cleaner proof that counts (Rule 5). A link made in a session carries what
  authorized it.
- **A recovery-code batch** carries the anchors of the challenge that issued it, so only a batch
  cleaner than `mail` ends `recovery_pending`.
- **An email OTP** never completes a second factor beside a password an email reset set, and
  never counts at the account level or for the platform.

### 3. One gate, four contracts

The gate alone judges a session's proofs. It answers with an `mfa.Verdict` whose fields are
unexported, the shape `MintVerdict` already uses
([mint_context.go](../../pkg/auth/mint_context.go)). A verdict names the account, the session root,
the use, the **landing scope** it was evaluated for, the proofs, and whether the session is
restricted there. Whatever consumes one refuses the zero value and a verdict for another account,
root, use or scope.

A request's **landing scope** is:
- the platform for a platform-admin route: named where the route is registered
  (`requireSuperAdmin`), or opened inside its handler by `platformAuthority` or
  `platformAuthorityStands`, as the org member update (`team_lifecycle_routes.go:64`) and the
  marketplace plugin install and uninstall (`marketplace_routes.go:325` and `:445`) are; never
  inferred from a path prefix. A request that takes a super-admin branch inside a handler lands on
  the platform from that branch on, and the branch asks the gate there again before it acts. The
  account's role is its grant row in the store, never a role a token claims. Every read of the
  super-admin flag that admits what the account's grant rows do not is such a branch: the
  authorization helpers of `auth_authz.go` (`canManageOrg`, `canManageOrgOrFail` and the others)
  read the grant rows first and the flag only through `ExercisePlatformAuthority`, and so does
  every handler and service that reads it, among them:
  - a super-admin's switch into a team or an org where it holds no grant (`SwitchTeam`,
    `SwitchOrg`), which signs no role: what it then does there reads the flag again;
  - the global memory write (`memory_routes.go:128`);
  - the marketplace moderation (`marketplace_cloud.go:135`);
  - an `exec` price feed set on an org (`pricefeed_routes.go`);
  - a GitHub-team grant marked verified without the forge's control proof (`bypassControlProof`,
    `org_sso_routes.go:116`, `:155` and `:272`);
  - the mint, regeneration and re-enabling of a personal access token that pins none (§7);
  - `identityFromPAT` (`pat_routes.go:761`), which refuses a token that resolves to no team — no
    pin and no default team — to an owner who is no super-admin and lets a super-admin's teamless
    token through, which `stampIdentity` refuses on any tenant-scoped route;
  - the reads that decide what a response discloses: the marketplace's platform-wide visibility
    (`marketplaceViewer`, `marketplace_cloud.go:26`) and the descriptors of the platform's
    credentials (`credentialDescriptorsFor`, `credential_descriptors.go:88`), platform-admin
    reads that Use judges under the platform's requirement;
- the **account level** for an `/api/me/…` route, except those that act in a team or an org:
  - a personal access token's mint lands on the team it pins, its regeneration and re-enabling
    on the team the token already pins (§7);
  - a pool pledge (`PUT /api/me/pool/{source}/{ref}`) and the pledge list, on the org whose
    pool they write or read;
  - a personal key or secret created or listed (`/api/me/api-keys`, `/api/me/secrets`), on the
    team the request selects — its token's own, or the `X-Iterion-Team` header's — which it
    writes into or reads;
  - a key or secret addressed by id (`PATCH` and `DELETE` on `/api/me/api-keys/{id}` and
    `/api/me/secrets/{id}`), on the team that owns the record, a team's shared credential included;
    a `DELETE` of a secret that is not found, on the team the request selects, whose pin sweep it
    retries before it answers (`generic_secrets_routes.go:264`).

  A handler that reads that team only to name it in an audit row — `/api/me/password`,
  `/api/me/sessions/revoke-all`, a token's revocation, disabling and purge, a paste or a browser
  connect (`authorize/complete`) that `/api/me/oauth/…` refuses (`oauth_routes.go:452` and
  `:413`, whose audit reads the team at `:243`) — stays at the account level;
- a team that the authoritative team record places in no organization lands on that team under
  the platform. It inherits no organization policy or provider trust. Failure to resolve the team
  or its declared parent grants no landing.
- otherwise the team or org the request selects: the token's own team, or the one a form the
  Rescoping contract lists selects.

- **Opening.** `IssueSession` requires a verdict and writes exactly its proofs; `signLogin` and
  `IssueAccess*` sign an access token only for the scope a verdict names. A sign-in reads its
  root's session generation (`NewSessionRoot`, `pkg/auth/refresh.go:403`) before the gate reads
  what can prove the account — its password, its factors, recovery codes and passkeys, its links
  and its marking, an SSO sign-in's link read again (`stillLinked`) included —, all on the primary
  (§8, *Reads*), and commits to the password it verified by the stamp's compare-and-set
  (`pkg/auth/service.go:517-561`), so the raise an act's transaction commits with its credential
  writes (§8) ends every sign-in that read the account before that commit. Every path that opens a
  session asks the gate first:
  - password;
  - OIDC and org SSO, the first sign-in that creates an account and an auto-link included;
  - desktop SSO, whose ticket carries an exported, versioned proof record and whose redemption
    asks the gate again;
  - registration;
  - password reset and forced rotation;
  - the in-session password change (`ChangePassword` revokes every session of the account and
    opens a new lineage through `openSessionAfterChange`). It asks the gate with the proofs of
    the lineage it replaces, read before that revocation, restricted states included, and never
    yields more than that lineage held;
  - passkey.
- **Renewal.** A refresh copies the lineage's proofs (`writeSuccessor`) and asks the gate for
  the scope the refreshed access token lands on: the account's stored default team when it
  holds a grant row there, its first grant otherwise (`pickActiveTeam`), which another lineage
  may have moved since this one last refreshed. The verdict is for where the
  token lands, not for where the lineage was.
- **Rescoping.** The requirement is evaluated where the effective scope is resolved, for every
  form that selects a scope other than the token's own:
  - a team or org switch, and the stored default team it writes;
  - the `X-Iterion-Team` header;
  - path-scoped routes (`/api/teams/{id}/…`, `/api/orgs/{id}/…`), whose handlers resolve
    membership themselves;
  - the `?team_id=` query (`resolveTenantScope`);
  - a resource addressed by id;
  - a team or org id carried in a request body;
  - the WebSocket envelope.
- **Use.** The gate is asked on every request, for every human credential, with the landing
  scope passed in: inside `Service.standing` ([derive.go](../../pkg/auth/derive.go)), which
  `CheckStanding`, `CheckDerivation` and `mintingCredentialStands` share, and inside
  `identityFromPAT` ([pat_routes.go](../../pkg/server/pat_routes.go)). It judges the binding
  requirements of the scope the request lands on (§2, Rules 9 to 11) for:
  - an access token;
  - a personal access token, pinned to a team or following its owner's default team at that
    moment;
  - a WebSocket ticket, as the credential that minted it;
  - an open socket, at each standing tick (`StandingOfOpenSocket`), in the scope it serves. The
    run sockets' tick skips an idle socket today, and the file-event hub (`/api/ws`,
    [hub.go](../../pkg/server/hub.go)) has no tick at all: both gain one.

  An invitation a personal access token minted (`MintedWith`) stands while that token passes
  Use in the invitation's team (`mintingCredentialStands`); one a session minted stands on its
  `members` step-up alone.

The inventory test under `internal/sweep/` covers:
- `SessionStore.CreateSession`, whose callers are exactly `IssueSession` and `writeSuccessor`,
  the latter copying its predecessor's proofs verbatim;
- `IssueSession`, `signLogin` and `IssueAccess*`;
- every `auth.Identity` built by hand, each with its contract. Among them: `started` in the SSO
  link callback (`pkg/server/auth_oidc.go:513`), which stands for the lineage that started the
  link and asks that lineage's `account_security` step-up (`MintSSOLink`); and the invitation's
  minting token (`pkg/auth/service.go:3081`), asked under the Use contract;
- every read of the super-admin flag (`auth.Identity.IsSuperAdmin`, `identity.User.IsSuperAdmin`,
  `isSuperAdmin(r)`), refused outside `ExercisePlatformAuthority` except the reads it names that
  decide nothing: an audit field, a response field that only reports the flag, the token claim that
  carries the flag, and the copy of an identity into one it derives (a WebSocket ticket, a run's
  scoped identity, the identity `identityFromPAT` derives, `pat_routes.go:819`); and those that
  only refuse or protect: `canAutoLink` (`oidc_service.go:1107`) refuses an auto-link onto a
  super-admin, `bootstrapAdminDrift` keeps the declared administrator one, and
  `accessTokenStanding` narrows a token's flag to the account's (`derivation_gate.go:140`), which
  `requireSuperAdmin` relies on (`middleware.go:379`);
- every `platformAuthority` and `platformAuthorityStands` call, which must ask the gate again at
  the platform, and every `/api/me/…` handler that reads the identity's team or org, refused
  unless the landing-scope list above names it, as acting there or as an audit read;
- every role-grant writer, that is every call of `UpsertMembership` and `UpsertOrgMembership`,
  through the `grantGuard` or on the store: `registerWithInvitation`,
  `AcceptInvitationForExistingUser`, `applyOrgGrant` (`planOrgGrantForTeam`,
  `planOrgGrantForNewAccount`), `grantMembership`, the GitHub-team gate (`applyGitHubGrants`,
  `planNewAccountGrants`, `applyNewAccountGrants`), `createTeamIn`, `CreateOrgFor`,
  `createPersonalSpaceIn`, `createPersonalOrg`, `restoreOwnerships`, `MigrateTeamsToOrgs` and the
  member-role routes (`handleUpdateMember`, `handleUpdateOrgMember`, `handlePutTeamMember`,
  `handlePutOrgMember`); every grant remover, that is every call of `DeleteMembership`,
  `DeleteOrgMembership`, `DeleteTeam` and `DeleteOrg`: the member-removal routes
  (`handleRemoveMember`, `handleRemoveOrgMember`, `revokeOrgTeamAccess`,
  `confirmOrgMembershipForGrant`), `handleDeleteTeam`, `reconcileGitHubGrants`, an erasure's
  `sweepAccountGrants` and `releaseOwnerships`, a purge's `DeleteOrgCascade`,
  `ReverseTeamsToOrgs`, the `grantGuard`'s take-back of a grant written onto an account erased
  meanwhile (`grant_guard.go:59` and `:72`), and the undo of a creation that failed; and the
  platform role's writers, `PATCH /api/admin/users/{id}` (`is_super_admin`), the bootstrap and
  the erasure (`EraseUser`);
- every credential writer, each recording what §2's table says: registration, a first sign-in that
  creates an account, an auto-link, `LinkExternalToUser`, the password changes and resets, an
  enrolment and a recovery-code issue, the administrator's and the offline reset, the bootstrap
  reconcile and the temporary password the bootstrap re-issues;
- every credential remover, each judged as §2's table says: the administrator's and the offline
  reset, every bootstrap reconcile that installs the declared password, grants the platform role or
  re-activates the account, `UnlinkExternal`, `RemoveSessionSSOLinks`, `removeReusedSSOLinks`,
  `RemoveFlowSSOLink` at both of its call sites, `DeleteOIDCLink` in an erasure, the deletion of a
  provider, an org's deletion and its purge (`PurgeOrg`), and the removal of a factor or a passkey;
- every writer that rewrites a base record an annotation binds without changing what it means
  (§2, Rule 4: the rehash and re-seal writers of ADR-190 (#4336), the sealing step's apply,
  `password-hashes --apply`, the bootstrap re-seal), which binds the annotation again in the same
  compare-and-set, keeping its arm steps and time;
- the scope resolvers of `auth_authz.go`, `resolveTenantScope` and every direct membership read:
  a handler that selects a scope by any form the Rescoping contract lists and reaches none of
  them is refused.

Its exceptions are named:
- `OpenSessionForTest`, whose production callers `internal/sweep/fortestcallers` already refuses;
- the non-human principals (webhook, config-share and internal kinds) and the dev-mode identity,
  which are not human credentials (§7);
- the provisional identity `RedeemDesktopLogin` builds inside the gate's own redemption.

Entering a stricter scope asks for a step-up or an enrolment at that moment (§2, Rule 10).

**Step-up.** A category is attached to the routes that perform its acts. A request to one is met
when:
1. every requirement binding its landing scope is met (§2, Rules 8 and 9), counting the session's
   proofs and the step-up's;
2. the session holds a proof of the kind the account owes, counting at a level of the landing scope
   — only at the platform for a platform landing — or, for any other landing, at the account level;
   at or above the category's minimum level (§2, Rule 8, gives each proof's level) and no older
   than its maximum age, where a level sets them (§4). An account that is enrolled or has a
   passwordless passkey, held or not, owes a held second factor's or passkey's proof or a
   multi-factor proof, or a recovery code's for `account_security` only; any other account owes a
   primary credential's. An identity provider's proof that asserts no authentication time meets no
   maximum age but one: for the first enrolment inside the session its sign-in opened, the
   category's, aged by that callback's time (§4, §6).

A step-up that changes an identity provider's configuration, or removes a link to it — an unlink, a
sign-out everywhere that removes such a link — counts no proof made through that provider and, for
an org's provider, no proof that carries its anchor. One that would take away a flagged link
protecting the actor's own account while it is neither enrolled nor holding a passwordless passkey
— an unlink, a sign-out everywhere, turning the provider's flag off, re-pointing or deleting it —
also owes that link's own fresh proof, as the first enrolment owes it but timed by the provider's
authentication time — the opening proof of a provider that asserts none counts for the first
enrolment alone, so such an account enrols first —, beside the step-up and not among the proofs
that authorize it (§2, Rule 3), counted there despite this exclusion (§4). One that would take a
source of protection from another account that keeps another — turning a provider's flag off,
re-pointing or deleting the provider — owes a held factor's proof or a multi-factor proof, never a
primary credential's alone: an org with no such admin asks a super-admin, as for turning a flag on.
One that would leave another account with no source of protection — that provider's flagged links
its only one, no act having kept it — is never an org admin's untainted act, whatever its proofs: a
super-admin makes it through a `platform` step-up, or that account enrols first; a tainted one
keeps the protection (§2, Rule 3), the account's first enrolment then taking the administrator's
reset path (§4). Each account carries a protection-source version. Every act that takes a source of
protection from it bumps it in the same transaction as its provider write, whether a flag-off, a
re-point in one request or two, or a deletion, and reads the versions of the accounts it judges at
its start, writing only if none moved, a moved one refusing the write; an account that links to the
provider meanwhile, or whose links change what they protect, refuses the write the same way; that
transaction is the standing helper's (below, *The standing at the write*): it reads its actor's
standing and role again and writes its actor's row, never its credential version, and so does the
provider write of a widening below, so a request held past its checks while its actor signs out
everywhere, or loses its role, writes nothing (W2201, W2302, W2401); the account's own removal of a
source — an unlink, a sign-out everywhere that removes a link, a factor's, a passkey's or its
recovery-code batch's removal, the last recovery code consumed — bumps it in its own transaction
too. One that widens what a provider's `amr` asserts — turning `idp_satisfies_mfa` on, changing
`required_amr`, setting or changing the issuer family, or reopening a signature class for its ID
tokens — counts untainted proofs only.

A role grant — an invitation accepted, a role changed, a provisioning — records the anchors of the
proofs that authorized it (the granter's `members` step-up and, for an existing account, its
accepting session), those of the granter's own grant, and those the changed grant already carried.
A provisioning through an org's provider grants with that provider's anchor, and so does every
later sign-in through it that writes or upgrades a grant (`grantMembership`); the GitHub-team gate
grants with `org:<id>/github`, at `member` at most (`capGitHubRole`). An act on an org's
configuration asks an org role of `admin` or `owner`, or the super-admin branch. An actor whose
grant in an org carries an anchor never widens what a provider of that org asserts, one whose grant
carries a provider's anchor never changes that provider, and every act it makes on the org's
configuration is tainted for Rule 3 (§2). A role promoted binds under the level's deadline (§4).

Unmet, a step-up answers `step_up_required`, naming the category and what would meet it. Until
step-ups are armed (§9), a category asks nothing more than the derivation chokepoint does today,
except **the acts that ask their category armed or not**, the one list the other sections point to.
They ask it from the slice that ships them, with the compiled maximum age (§4), and a personal
access token never makes one, whatever maximum age the platform policy lifts:
- the account's acts on its own factors: an enrolment, the second condition of an
  `account_security` step-up alone (§4); a factor's or a passkey's removal and a recovery-code
  issue, full `account_security` step-ups;
- the widenings of §6, turning `idp_satisfies_mfa` on, changing `required_amr`, setting or changing
  the issuer family, and reopening a class for a provider's ID-token signatures: full step-ups of
  their category;
- the administrator's factor reset of an account that holds a factor, a recovery code or a passkey,
  once `mfa-records-armed` is read: a full `platform` step-up;
- granting or revoking the platform role, and the administrator's reset, address change or erasure
  of an account that holds it, enrolled or not, or any change of its status — disabling it,
  re-enabling it, setting `pending_password_change` (`auth_admin.go:96-97`): full `platform`
  step-ups from slice 1, whatever `mfa-records-armed` says. The status or the `is_super_admin`
  value the request carries decides it, whatever the row reads (`auth_admin.go:80-83`): a request
  that sets the status the row already holds asks the same step-up;
- an edit of `mfa_policies` that relaxes it — any edit that does not only tighten it in §4's sense,
  and a narrowing that leaves a requirement or a category minimum nothing armed can meet —, a
  per-user exemption, and naming a class broken: full step-ups of their category, `platform` for
  the platform's, from slice 3, which ships the policy, whatever `mfa-step-up-armed` says.

An act that met no step-up — one made before its category is armed, or through a personal access
token where no category asks — is an act no proof authorized (§2, Rule 3). A link such an act wrote
through slice-1 code — a session's before `mfa-step-up-armed`, or the identity the restricted
credential links again (§4) — only signs in: it is no multi-factor proof and a risk signal at every
sign-in (§2, Rule 11), and its proof meets no step-up and proves no first enrolment, until a
sign-in proves it beside another primary credential that counts at the account level and that no
act which met no step-up wrote, or beside a held factor. So does a password such an act wrote
through slice-1 code with no re-proof, which today's code never allows, or on the re-proof of a
password still unproven so; one it wrote on any other password's re-proof is proven, so a password
a session changed before `mfa-step-up-armed` on a proven password's re-proof meets the step-ups. A
link or a password written before slice 1 is read by the migration's provenance rules instead: the
anchors it records and its cap at the account level (§2, Rule 4). A lineage a revocation ended
meets no step-up and writes nothing, a request held past its checks included, which three rules
hold for every mutating request:
- *The body first.* The identity middleware's first pass (`authMiddleware`, which wraps the mux,
  `pkg/server/server.go:1492`) verifies the bearer before it reads any byte of the body — an access
  token's signature (`signer.Verify`, `pkg/server/middleware.go:138`), a personal access token's
  row found by its hash (`pats.GetByTokenHash`, `pkg/server/pat_routes.go:727`) and refused when
  the row itself reads revoked, disabled or expired (`t.Usable`, `:737`, which needs no other
  read), the owner's standing not judged yet — and refuses a request whose bearer authenticates
  nobody, or that carries none, on a route that is not public, as it does today
  (`middleware.go:100-131`), so no pod buffers an anonymous body there; a public route reads its
  own under its declared bound (*The inventory*). It then reads a mutating request's whole body,
  bounded in size by the limit its route declares where it is registered, which the first pass
  finds before routing through the mux (`s.mux.Handler`, as `routePattern` does,
  `pkg/server/tracing.go:19`) — today each handler sets its own, through `http.MaxBytesReader`,
  `httpx.DecodeJSON`'s 10 MB (`internal/httpx/httpx.go:21`) or none —, and in time by
  `ITERION_REQUEST_BODY_TIMEOUT` (30 s by default); only then are CheckStanding and the step-up a
  category asks judged, where today CheckStanding answers before the handler reads the body
  (`pkg/server/derivation_gate.go:131`) and only `ReadHeaderTimeout` bounds the request
  (`pkg/server/server.go:1499`): no client then holds a request between its checks and its reads.
  The route's own pass, which sees the routed path and reuses the first pass's verdict
  (`pkg/server/middleware.go:125-131`), reads the credential version of the account the route names
  before the handler reads that account (§8, *Serialisation*). The routes that stream their body
  read it in the handler under a bound they declare, after the same bearer check: a bot's sources
  import (`pkg/server/bot_sources_import.go:64`) and a run's uploads (`runs_uploads.go:65`),
  multipart, which write no credential, policy, role or provider — a bot's upload
  (`bots_routes.go:587`) serves local mode only —, and the global memory space's import
  (`POST /api/memory/import`, `memory_routes.go:295`), a super-admin branch read one document at a
  time, each written through the standing helper. A public route that authenticates its bearer in
  its handler — an invitation's acceptance by a signed-in account
  (`POST /api/auth/invitations/accept`, `handleInvitationAcceptForLoggedIn`, `auth_teams.go:623`),
  a role grant — is judged by the first pass as the authenticated routes are, its anonymous lookup
  left public, and writes through the standing helper.
- *The standing at the write.* Every write a category gates, or a super-admin branch admits — a
  credential act (§8), a policy edit, an exemption, naming a class broken, a provider's
  configuration, flag, widening or deletion, a role grant, an invitation or a removal, an erasure,
  an org's deletion, a stored credential, and every door that outlives its minter's session — goes
  through one helper, the standing helper: one transaction that reads again the standing of the
  credential that makes the write, as an act's transaction does (§8, *Serialisation*) — for a
  session, its access token's expiry, its lineage's revocation and its account's generation; for a
  personal access token, its own row (revoked, disabled, expired) and the account's token floors
  against those the token recorded, never its minter's lineage nor the account's generation, which
  a token outlives (§7; `ChangePassword` keeps every token, `pkg/auth/password_reset.go:381-383`)
  —, its account's status and marking as CheckStanding reads them, and the authority its admission
  judged — the platform role through its annotation for a super-admin branch, the grant's role for
  an org's or a team's act —, writes nothing for any that no longer holds, and, as its last writes
  before its commit, writes its actor's row and, for a token, the token's row, each by an increment
  (`$inc`) of that row's `touch` counter, which no check compares: never the standing stamp, which
  a flow's callback compares, nor the credential version, on which credential acts commit, nor a
  value equal to the one stored, Mongo conflicting only with a write that changes the document and
  an update that rewrites the stored value (`nModified: 0`) conflicting with nothing (W2600,
  W2602). No request's bookkeeping writes those rows at every request: `identityFromPAT`'s
  `last_used_at` stamp, today a detached write on the token's row at every request of the token
  (`pats.MarkUsed`, `pkg/server/pat_routes.go:785-792`), goes through the credential use ledger's
  throttle, once a minute per replica (`CredentialUseThrottle`,
  `pkg/secrets/credential_use.go:71`), as every opener's use stamp does — the runner's stamp of an
  API key's fingerprint at every call (`MarkFingerprintUsed`, `pkg/runner/loop_spend.go:172`,
  `pkg/secrets/byok.go:1555`), unthrottled today, joins it in slice 4, which brings BYOK keys under
  the helper (*The inventory*) —, so neither the token's own concurrent requests nor a thief's loop
  of them aborts its gated writes or its revocation. Every standing change writes that row's
  standing stamp, an increment no version check reads — a raise outside an act on the account it
  ends (§8, *Raises*), the platform role's grant and revocation on its grantee, and every status
  change on its target (W2605) —; a role writer of an org or a team — a grant, a demotion, a
  removal — moves instead the version of its grantee's grant in that team or org, which a flow
  started there compares, and writes its grantee's row by its `touch` counter as its last write,
  just before its commit, so an administrator's token rewriting a member's role in one team or org
  in a loop, member edits carrying no maximum age, refuses none of the flows that member starts in
  another (W3000) and holds that row only while one of its writes commits; and a token's revocation
  or disabling writes that token's row. So a standing change or a role write that commits before
  the helper's transaction is what its read finds, and one that commits during it conflicts with
  the helper's write, the write starting again from its reads (W2300, W2401, W2600, W2602). The
  store's conflict is symmetric, the later of two writers of one row aborting: a raise writes the
  account's row as its first write and starts again on a conflict while its bound lasts, and the
  helper writes its rows last, so a loop of gated writes holds the row only while one of them
  commits, which the raise's retry passes (§8, *Raises*; W2204). The helper never moves the
  credential version, on which credential acts commit (§8, *Serialisation*): a bump at every gated
  write would hand a session or a token that loops cheap gated writes — invitations and member
  edits, which carry no maximum age, so a token makes them — a lever on every act of the account
  and on every administrator's act on it, as a bump at every raise, step-up or mint would (§8,
  *Raises*; W2401, W2500). A token's mint, regeneration and re-enabling read the standing again and
  record the floors they read instead (§8, *Outside the transaction*). A write outside the store —
  a forge hook — reads the standing again once made and undoes itself for a credential that no
  longer stands. For a manually requested refresh of an existing platform, personal, team or organization OAuth subscription, authorize the exact owner, connection, kind and rank, check the connection version, and bind them and the request id to an exclusive reservation in the standing transaction. Once a majority acknowledges that reservation, the service may finish that rotation alone despite a later revocation. Never exchange inside a retryable transaction, repeat an uncertain exchange, overwrite a replacement, or disclose a result without rechecking authority. Only four irreversible operator dispatches have a second, closed exception. These are replay and discard of a dead-letter message, retry of a failed webhook delivery, and manual sync of an already authorized platform exec price feed. Bind the actor, operation, exact target and its version or attempt to one request id in a majority-committed standing transaction. Recheck standing before dispatch and cancel a refused, unsent operation. Fence competing callers and restarts. Never dispatch inside a retryable transaction. After dispatch the service may finish only that operation and its necessary bookkeeping. Audit authorization, attempted dispatch, known completion and uncertainty by safe identifiers. Never automatically repeat an uncertain effect. Check authority again before disclosing a result. Reversible effects (including plugin file changes) still require compensation. Separately, a human request using the platform override may dispatch one repository creation, one supported bot avatar upload, one custom trigger event or one run launch or resume, under the following rule. A bot avatar application performed by a gated connection creation or by the provisioning of a newly created project bot follows the same rule with the authority that admitted that creation. Require the exact acting credential and authority, action, destination, effect identity, version or attempt and request id in a majority-committed standing transaction. Recheck authority and target immediately before sending. Cancel an unsent operation if refused. Once sent, the operation may finish and the service may record its outcome only for that reservation. Do not replay an uncertain effect, grant further authority or disclose a protected result after loss of authority. Audit by safe identifiers. These are the only additional dispatches. A reversible write still requires compensation. A write a flow's
  public callback makes carries no bearer and lands up to its state's ten minutes
  (`newValkeyForgeStateStore`, `pkg/server/server.go:1251`) after the gated request that started
  it: a forge connection's connect or re-authorisation (`handleForgeOAuthCallback`,
  `pkg/server/forge_connect_routes.go:455`, its `forgeConnections.Create` at `:570`, its
  re-authorisation's `Update` at `:419`), a GitHub App's installation (`:591`, its `Create` at
  `:760`) and its registration through its manifest (`handleGitHubManifestCallback`,
  `forge_github_manifest_routes.go:103`, its `createForgeOAuthApp` at `:154`), whose pending state
  names the starter's user alone today (`forgePending`, `pkg/server/forge_state.go:22`). That state
  records the starting lineage and its generation, by value, and the starter's standing stamp — or,
  for a flow a personal access token starts, that token, judged at the callback by its row and the
  floors (W2600), and its owner's status and platform role, never a raise the token outlives, a
  session signed out or a reuse revocation (W3004) —, and the version of the starter's grant in the
  flow's team and in that team's org (*The standing at the write*); a state that records none,
  which a pod from before the slice that gates its flow wrote, is refused from that slice's step
  on, its ten minutes outlasting the claim. The callback writes through the standing helper as that
  actor on the lineage as recorded, refusing a flow whose starter no longer stands — signed out
  everywhere, its password changed, its lineage replaced by a step-up, its own starter's included,
  which a stolen copy shares and no successor tells apart from it, so a starter that steps up
  during its flow starts it again (W2606) — or whose stamp, status or grant version moved since — a
  role it lost or gained in that team or org (W2406), a status an administrator set (W2605, W3004)
  —, so the callback writes nothing for it (W2404, W2406, W2501), a role write in another team or
  org refusing none of its flows (W3000), and an App the manifest created on the forge before a
  refused callback is named for deletion, as an App the callback could not record is
  (`forge_github_manifest_routes.go:158`). An address change's confirmation, a door its request
  opened, writes through the helper on the lineage that request came from (§2, the writers' table). Once step-ups are armed, an account's address change must meet the current `account_security` policy at both request and confirmation. The request also verifies the current password. In the confirmation transaction, check the original lineage and the current category before consuming the pending change. A public confirmation takes no proof from the browser. If the original lineage no longer qualifies, refuse without changing the address or consuming the link, and require a new request after fresh proof. A replay of an already committed act retains its existing receipt semantics.
  The body read first bounds the wait and makes no guard redundant: this read closes the handler's
  own time — its hashes, its TOTP check, its store reads —, which no body bound shortens (W2200 to
  W2203, W2209, W2300, W2302, W2401).
- *The inventory.* Slice 1's inventory test refuses a route that neither passes the body-first
  chain nor is a streaming route that declares its bound nor is a public route — one `isPublicPath`
  admits (`pkg/server/middleware.go:433`), whose credential is its body, its own token or its
  flow's state —, which the test names as a class of its own, each route with its rule: the forced
  rotation and the email reset's and an address change's confirmations, credential acts (§8); the
  sign-in, refresh and sign-out routes, the gate's (§3, Opening); the flows' callbacks, their
  state's (*The standing at the write*); the inbound webhooks, the config-share editor and the
  run-token routes, their own token's. The first pass reads a public route's body under the bound
  its route declares and `ITERION_REQUEST_BODY_TIMEOUT` before its handler authenticates, verifying
  no bearer for it, a route counting as mutating by what it reaches, not by its method: every
  handler that consumes a pending flow (`forgeStates.take`, the OIDC states) and every public route
  that authenticates in its handler is a write site whatever its method. It refuses a write a
  category gates that does not go through the standing helper by construction, not by call graph,
  which cannot tell a gated write from the same store method a boot or a purge calls: the stores'
  writers of gated records — policies, providers, grants, invitations, secrets, BYOK keys, OAuth
  subscriptions, forge connections and OAuth apps, the doors — take the transaction handle only the
  helper opens, each caller outside a request (a boot, a purge, a migration) named, and so are the
  use stamps the inventory exempts by name, each for its reason — `pats.MarkUsed`, a personal
  access token's `last_used_at`, the use ledger's markers of the other gated records
  (`pkg/server/credential_use.go`) and, from slice 4, the runner's stamp of an API key's
  fingerprint (`MarkFingerprintUsed`), through a throttle of its own, write no gated field, outside
  any transaction, once a minute per process (`CredentialUseThrottle`) —, as it refuses a path that
  mints a session without asking the gate (Consequences, *The code*); each slice that attaches a
  category extends it to that category's writes (Slices).

The categories:
- `account_security`: the account's password, email, second factors, recovery codes,
  passwordless passkeys and SSO links, linking and unlinking, and a sign-out everywhere that
  would remove a link a session wrote;
- `credentials`: personal access tokens (mint, regenerate, re-enable), BYOK keys, secrets, OAuth
  subscriptions, forge connections, and the doors that stay open after their minter's session is
  gone (webhooks, share links, pools, bindings, triggers, schedules, routing, forge hooks);
- `members`: roles, invitations, removals, team deletion;
- `sign_in_config`: an org's identity providers (their configuration and deletion,
  `idp_satisfies_mfa`, `required_amr` and the issuer family), its verified domains, its auto-link,
  its GitHub-team gate, and its own and its teams' `mfa_policies`;
- `platform`: every platform-admin act that changes state — a deployment-level provider's flag,
  `required_amr` and issuer family, an org's deletion and the platform's `mfa_policies` included;
- `org_settings`: org settings.

The derivation chokepoint's `Mint` kinds map into them:
- `ChangeCredential` to `account_security`, except the acts that only remove access, which carry no
  category and are gated by the chokepoint alone: revoking or disabling a personal access token,
  purging a revoked one, and a sign-out everywhere that removes no link a session wrote. Once
  step-ups are armed (§9), a personal access token never signs out everywhere, and from the slice
  that ships them it never makes the acts that ask their category armed or not;
- `MintSSOLink` to `account_security`;
- `MintPAT` to `credentials`;
- `MintTeamToken` to `credentials`, except an invitation, which goes to `members` with
  `MintEmailedInvitation`;
- `ChangeSignIn` to `sign_in_config`;
- `ExercisePlatformAuthority` and `MintPassword` to `platform` on the routes, and the in-handler
  super-admin branches, that change state; a platform-admin read carries no category, judged by
  Use under the platform's requirement. A super-admin revoking, disabling or purging another
  account's personal access token makes the category-free revocation, judged by Use;
- `MintAccessToken` and `MintWSTicket` to none: they are session mechanics, covered by the four
  contracts.

The routes that are plain `requireAuth` today gain their category: member role and removal, team
deletion, org settings, and every route that creates, changes, rotates or deletes a stored
credential (BYOK key, secret, OAuth subscription, forge connection) that the chokepoint does not
ask today. The inventory refuses a mutating credential route that carries no category and is not
a named access-only revocation.

`requireSuperAdmin`, `platformAuthority`, the super-admin branches inside handlers and every other
read of the flag that admits a request converge on one check: `ExercisePlatformAuthority`,
judged on every platform-admin route by the platform's requirement (Use), plus the `platform`
step-up on every such route, or branch, that changes state. The super-admin's exemption from
role checks is never an exemption from the second factor.

### 4. Policy: a monotone cascade

`mfa_policies` holds one document per scope (`platform`, `org:<id>`, `team:<id>`), stored like the
run policy; editing one is a `sign_in_config` act, the platform's a `platform` act, and an edit
that relaxes it asks its category armed or not (§3). Its fields, each nil when it inherits:
- per role, whether enrolment is `required` or `optional`, and the minimum level;
- how a sign-in challenges an account Rule 11 challenges: `every_login` (the default) or `on_risk`,
  which the platform policy alone sets. `on_risk` applies only where every level of the landing
  scope leaves the role's enrolment `optional`: a session whose sign-in skipped the held factor
  under it owes that factor before it lands anywhere `on_risk` does not apply, until a challenge of
  its lineage proves it. The platform policy refuses `on_risk` until slice 5 ships the risk signals
  it reads. A held factor is always asked, at every sign-in or on a risk signal; no value removes
  it, so a factor enrolled voluntarily protects its account's sign-ins;
- the allowed methods, the accepted cryptographic classes per use (second factor,
  passwordless), and within them the accepted algorithms: a policy may require ML-DSA-87
  (CNSA 2.0);
- the allowed primary credentials, which only the platform policy narrows, a rise with its hold: a
  primary it no longer allows signs in nothing from the hold date, the temporary password of an
  administrator's reset excepted, which stays the proof of the enrolment that follows;
- at the platform level only, the classes named broken: a level below withdraws a class only as
  a rise there;
- at the platform level only, per identity provider and per issuer, the classes reopened for its
  ID-token signatures; each stands under the settings of the provider it was opened for, so
  re-pointing the provider voids it, a return to the old settings included (§6);
- the TOTP algorithms;
- the enrolment grace, a field of the platform policy alone, which a level below the platform is
  refused when it sets it; the remember-device duration;
- per step-up category, the minimum level and the maximum age of the proof;
- the maximum-age floor, below which no level shortens a maximum age, a field of the platform
  policy alone, compiled at 5 minutes: a level's own maximum age below it reads as the floor, so
  raising the floor lengthens it, a relaxation (§3);
- the risk rules, and whether enrolment requires a post-quantum transport.

**The account level** takes, for each step-up category, the strongest maximum age and minimum level
among the platform's and those any of the account's orgs and teams sets, and for enrolment the
strongest maximum age the same way. A category's minimum level counts there only while its setting
level, the level that sets it, accepts a primary credential, a method, a class, an algorithm and an
enrolment transport, armed, that can meet it, as a requirement's does (§2, Rule 9). It counts a
step-up's proof by the platform policy (§2, Rule 7). What enrolment accepts — the methods, the
classes and algorithms, the TOTP algorithms, the post-quantum transport — is what the platform
accepts, less what every level that holds the account to a requirement, binding or still in its
grace, refuses; a level that sets a step-up category's minimum level adds what it accepts, never
what it refuses; where no level holds the account to a requirement, the platform's policy alone
decides. Two orgs whose fields are disjoint therefore never leave a member of both without a
method, and a factor enrolled so counts only where its level accepts its class, its algorithm and
the transport its enrolment crossed (§2, Rule 7). Where a level accepts no method the account can
enrol, the gate says so (§2, Rule 10).

**Compiled defaults.** The platform policy compiled into the binary sets a step-up proof's maximum
age to 10 minutes for `platform`, 15 minutes for `sign_in_config` and `account_security`, and 60
minutes for `credentials`, and sets none for `members` and `org_settings`. They apply once step-ups
are armed (§9), and from the slice that ships them to the acts that ask their category armed or not
(§3). From then on, a personal access token never meets a category that has one (§7).

The per-role requirement is keyed on the code's two role axes and the platform flag, each value
explicitly:
- `org:owner`, `org:admin`, `org:member`;
- `team:owner`, `team:admin`, `team:member`, `team:viewer`, `team:config_editor`,
  `team:config_curator`;
- `super_admin`;
- an unknown role, which takes the strongest requirement of its level.

The platform policy refuses any edit, a withdrawal or a narrowing included, that leaves a
`super_admin` requirement nothing armed can meet — a minimum level no primary credential, method,
class, algorithm and enrolment transport it accepts, armed, reaches, an algorithm counting for its
class and a rise's withdrawal and narrowings counting from the rise — wherever the edit is applied,
through the platform step-up or offline. It refuses, the same way, a narrowing of the allowed
primary credentials that leaves an account holding the platform role with no allowed primary it
holds that counts at the platform; `iterion admin mfa policy` widens them back offline, never
narrowing them (§8). Naming a class broken stays open, a full `platform` step-up from slice 3,
armed or not (§3): `iterion admin mfa policy` lowers the platform policy offline when a class named
broken leaves the one in force unmeetable, and may reopen a class named broken (§8).

**A level can only tighten.** Each level's requirement binds under that level's own trust
(§2, Rule 9) and none is merged into another: a lower level adds requirements and never relaxes
one, and the UI names the level that set each. Below the platform, a maximum age only shortens,
down to a floor the platform policy alone sets so that no level makes an enrolment impossible, the
remember-device duration only shortens, methods, classes, algorithms and transports only narrow,
and the risk rules only add. Only the platform policy widens: it allows a method, reopens a class,
lengthens or removes a maximum age, each with a warning and an audit row. A removed maximum age
reopens its category's routes to personal access tokens, except what the derivation chokepoint
refuses a token by its kind (`MintPAT`, `MintTeamToken`, `MintSSOLink`, `MintPassword`) and the
acts `refusePATProof` refuses it (the account's password and address), and except what a token
never makes, whatever maximum age is lifted: the acts that ask their category armed or not and a
sign-out everywhere (§3, §7). The one way down for an account is a time-bounded per-user exemption,
set by a super-admin and audited. It lifts requirements only, never the platform's `super_admin`
requirement, Rule 11's challenge nor a step-up, and a super-admin never sets one for itself.

**Two objects carry time: one deadline per account and setting level, one hold date per rise.** A
deadline is read only against the requirements in force now: one no longer in force restricts
nothing. A raise — a level's minimum raised, a role promoted — is no rise: it sets no hold.
- **The deadline.** An account has at most one deadline per setting level — the platform, an org, a
  team under its own policy — set at the first armed evaluation that finds it failing that level's
  requirements: the platform's enrolment grace from then; from now when the failure is the
  account's own act — removing a factor, a passkey or a link it needed there, by a sign-out
  everywhere too; an act no proof authorized is not its own act —, remembering the minimum; at a
  rise's hold date when the account met the level until then and fails it only because of that
  rise, so a hold and a deadline never stack, or, when the hold dates of the rises it fails by all
  passed before requirements were armed, the platform's grace from the first armed evaluation. It
  remembers the strongest minimum level the level failed the account at while it exists, and is
  cleared only once the account meets that minimum at that setting level, or once that level's own
  policy edit, made after the deadline remembered it, lowers a requirement it failed there and the
  account then meets every requirement of that level in force: a demotion or a departure that
  leaves the account meeting a weaker requirement keeps it for a later promotion or return. It
  outlives a demotion and a departure. A deadline the account's meeting cleared, set again for a
  failure that began within one enrolment grace of that clearing, takes back the date it had when
  that is earlier: the date only, for no more than the minimum it remembered. A stronger minimum
  that a raise or a promotion asks, setting the deadline again, gets the grace from then, and the
  level keeps that date; a failure at or below the minimum the cleared deadline remembered, inside
  that window, restricts the account from the date taken back until it meets that minimum again. A
  deadline the level's own lowering cleared is not taken back. The store dates the start of every
  failure but two, the hatch's unrecorded removal (§2, Rule 4) and the withdrawal of the
  deployment's plaintext setting (§6), whose failures get the grace from their first armed
  evaluation. A level's requirements bind an account that meets them, and one that fails them once
  that deadline has passed or, inside a take-back window, for a failure at or below the minimum the
  cleared deadline remembered, from the date taken back. Until then the level still binds the
  account at the strongest requirement its credentials — held factors and multi-factor proofs — meet
  there: what it still meets keeps binding, and only the restriction for what it newly fails waits
  for the deadline. Inside a running grace, losing what it still meets there by its own act, a class
  named broken or a rise's hold date restricts it at once, until it meets that again; the level's
  deadline stays (§2, Rule 9). A removal no proof authorized gets the grace from now, yet keeps
  binding, until that deadline, what the removed credential met there, as its ghost keeps counting
  at the account level (§2, Rule 6): only what the account fails beyond it waits for the deadline.
  None is set before requirements are armed (§9).
- No role, team or membership change within a setting level buys a grace: the level's deadline
  stands while the account fails the level, whatever role, team or scope it holds there now, and
  a raised or lowered requirement is that level's requirement in force now. Each setting level
  has its own deadline: an account failing one gets the grace afresh at another, and a team
  whose requirement its org sets shares the org's.
- **The hold date.** A rise — a class withdrawn without being named broken, a method or a primary
  credential no longer allowed, an algorithm or the enrolment transport narrowed, at any setting
  level — has one hold date, its time plus the platform's enrolment grace, global, armed or not.
  New enrolments follow the rise at once, inside its hold too: an enrolment of a method, a class,
  an algorithm or a transport the rise excludes is refused where the rise's level decides: by a
  platform rise for every account, by a lower level's rise as that level's refusal in the enrolment
  intersection. Until the hold date, a factor the rise excludes stays held, for a rise of the
  platform (§2, Rule 11), and counts, at the level that made the rise and at every level that
  inherits it, for every minimum level of that setting level it met before the rise (§2, Rule 7), a
  recovery code beside it included (§2, Rule 8). The hold is the grace: an account that met a level
  until the hold date and fails it only because of the rise has that level's deadline at the hold
  date, and a failure a hold date ends restricts at that date, inside another running grace too,
  until the account meets again what it lost, that grace's deadline staying.
- A class withdrawn as broken has no hold: its credentials are held no more and count nowhere,
  armed or not. An account that met a level until the break, and fails it only because of the
  broken class, gets that level's deadline at once; an account that already failed it keeps its
  deadline.

**The restricted credential.** CheckStanding enforces it at every request, never as a label a
sign-in left, a personal access token's request included: slice 1 has `identityFromPAT`
(`pkg/server/pat_routes.go:719-749`), which such a request passes through instead of CheckStanding
and which today checks only that the account is active (`pkg/server/middleware.go:105-124`), call
CheckStanding too, and both read the account's standing on the primary (§8). A request reaches only
the restricted credential while the account is marked and the request's lineage was opened through
no designated password (§8), and while §2's Rule 10 or Rule 11 restricts it; under a marking it
also meets no step-up and mints no token, the enrolment alone excepted. A request §2's Rule 10
restricts, and a sign-in Rule 11 restricts, reach only: enrolment, the challenges and step-ups that
prove held factors, the account's own profile read-only, the access-only revocations (revoking or
disabling a personal access token, purging a revoked one, a sign-out everywhere that removes no
link a session wrote), signing the current session out, and linking again the identity a removal no
proof authorized took, on that identity's fresh proof (below).
- **Enrolment** of a second factor or a passwordless passkey is reachable from the restricted
  credential, and is one transaction on the account's credential version, as every credential act
  is (§8). It is the second condition of an `account_security` step-up alone, at the account level
  (§3): a fresh proof that counts there, no older than the category's maximum age — its minimum
  level does not apply — and of the kind the account owes (§3): a primary credential's while the
  account is neither enrolled nor has a passwordless passkey, held or not; otherwise a held second
  factor's or passkey's, a multi-factor proof or a recovery code's. The factor records the anchors
  of that proof's challenge (§2, Rule 4), those of an emailed code aside, which meets no category
  (Rule 6) and so authorizes no enrolment, and the first recovery-code batch is issued with it: a
  recovery-code issue on an account neither enrolled nor holding a passwordless passkey is refused.
  An account flagged links protect owes, for its first enrolment, the fresh proof of every flagged
  link that protects it, no older than the category's maximum age, beside a primary credential's
  proof that counts at the account level; a provider that asserts no authentication time gives that
  proof only as the opening proof of the session the enrolment is made in, aged by that callback's
  time against the same maximum age (§3, §6), so an account two or more such flagged links protect,
  only one of which opens the session, enrols through the administrator's reset. Where the
  provider's `amr` is usable, by its signature class alone, whatever `required_amr` names (§6),
  that proof asserts a second factor its issuer family documents, a push included, which
  `required_amr` never counts for a requirement, and never `pwd` alone, `mfa`, `otp` or a mailbox
  or phone method: a token that asserts none gives no proof; otherwise it is the link's fresh
  primary proof. A link written on such an account while it is neither enrolled nor holding a
  passwordless passkey, an auto-link included, owes the same proofs, which an auto-link never
  holds. An account that cannot give them takes the administrator's reset path, an owner whose
  provider is down included, and so does an account whose flagged link's protection an act that did
  not end it kept (§2, Rule 3), judged at that act: a removal no proof authorized — a reuse
  revocation's, the link flow's undo, an administrator's disable, the bootstrap reconcile's, the
  purge of a deleted org, an unlink or a sign-out everywhere that met no step-up, the hatch's — or
  an unlink, a sign-out everywhere, a flag turned off or a provider re-pointed or deleted by a
  tainted act, even once the account's own step-up has ended that protection. On such an account no
  link is written until that reset, an auto-link included, but the identity a removal no proof
  authorized took, which the restricted credential links again on that identity's fresh proof. A
  flag a boot, a discovery or an older binary's edit of the provider voided keeps its protection
  the same way, and that reset path ends once the flag is on again over the same link. An act
  untainted proofs authorize that ends the protection such a link still gives takes that link out
  of what the reset path waits for; a link whose flag is void stays in it, whoever unlinks it. An
  unlink, a sign-out everywhere, or turning a provider's flag off, re-pointing or deleting it, that
  would take away a flagged link protecting the actor's own account while it is neither enrolled nor
  holding a passwordless passkey owes that link's own fresh proof, as the first enrolment owes it,
  timed by the provider's authentication time, which a provider that asserts none never gives there
  (§3), beside the step-up and not among the proofs that authorize it (§2, Rule 3), counted there
  despite §3's exclusion; without it, the act is refused. The first enrolment of an account neither
  enrolled nor holding a passwordless passkey, held or not:
  - ends every lineage of the account, its caller's included, and opens its caller's new session
    root at the new generation (§8), so a lineage a stolen password opened before it, or a copy of
    the caller's bearer, ends there;
  - disables every personal access token minted before it, which its owner re-enables by a
    `credentials` step-up (§7);
  - leaves a sign-in link another lineage wrote before it no multi-factor proof until a sign-in
    proves it beside a held factor (§6).

  All three commit with the factor and the first recovery-code batch in the enrolment's one
  transaction (§8), a link marked unproven while no factor exists protecting nothing: an enrolment
  that dies before its commit leaves the account as it was, and its retry is a new enrolment, from
  any session that holds a valid step-up; one that an act's commit precedes conflicts on the
  account's credential version and reads again, so a reset that removed the factors meanwhile
  leaves no factor of a thief's beside its marking (W1500).

  An account none of whose primary credentials counts at the account level enrols only after an
  administrator's reset.
- Every other change to the factors, and every later issue of recovery codes, is a full
  `account_security` step-up, from the slice that ships it and never through a personal access
  token (§3).
- Recovery codes answer a sign-in challenge and an `account_security` step-up, nothing else, and
  each is consumed by the challenge it answers, a step-up's included. They stand for the second
  factor of a requirement only while the account has a held second factor whose method, class,
  algorithm and enrolment transport that requirement's level accepts, or one that counts there
  under a rise's hold (§2, Rule 8), so an account that has only codes still enrols one.
- After a class withdrawal stopped every factor from counting, the next enrolment is proven by a
  recovery code, a held factor (§2, Rule 11), or a multi-factor proof that counts at the account
  level (§2, Rule 8). An account with none of them reaches only the restricted credential and
  goes through the administrator's reset.
- After an administrator's reset, or the offline reset, once `mfa-records-armed` is read, the
  account holds no factor and stays protected until it enrols (§2, Rule 3). Until then a sign-in
  completes only through, or beside, a password the platform administration wrote since the reset —
  the reset's own or the bootstrap reconcile's —, the password §8 designates for the account at the
  declared address the bootstrap marks, or one the account wrote on such a password's proof, its
  forced rotation or a password change, and only such a password proves the enrolment, never one a
  verifier the bootstrap replaced verifies (§8). The password its forced rotation sets carries no
  anchor and proves the first enrolment, in that session or a later one. An email reset before that
  enrolment writes a password anchored `mail`, which proves none: another administrator's reset is
  needed.

### 5. Cryptography after the NSA advisory

- **WebAuthn algorithms by class:**

  | Class | Algorithms | By default |
  |---|---|---|
  | `pq` | ML-DSA-44/65/87 (COSE -48, -49, -50); ML-DSA-87 is preferred, and a policy may require it (CNSA 2.0, §4) | accepted |
  | `interim` | ESP384 (-51), ESP512 (-52), ES384 (-35), ES512 (-36), PS256/384/512 (-37, -38, -39) and RS256/384/512 (-257, -258, -259) on a modulus of 3072 bits or more | accepted |
  | `legacy` | the same RSA identifiers on a modulus below 3072 bits | refused |
  | `classical_256` | ES256 (-7), Ed25519 (-19), ES256K (-47), ESP256 (-9) | refused |
  | `eddsa` | EdDSA (-8, Ed25519 or Ed448), Ed25519 (-19), Ed448 (-53): the advisory flags every EdDSA | refused |

  The table is an allow-list by COSE identifier: an identifier it does not list is refused,
  RS1 (-65535, RSASSA-PKCS1-v1_5 over SHA-1) included. At registration the key's curve must be
  the one its identifier names, and an RSA key's modulus is measured. A key belongs to every
  row it matches: by identifier (Ed25519 under -19 is both `classical_256` and `eddsa`), by curve
  (a key on a 256-bit curve is `classical_256` whatever its identifier, an Ed25519 key under -8
  included) and by modulus (an RSA key below 3072 bits is `legacy` whatever its identifier). It
  is accepted only when all of them are open. The class is the credential key's: an attestation
  statement signed by a batch key of another class (ES256 is common) neither refuses nor admits
  it.

  - Codes form their own classes, outside this table:
    - `symmetric`: TOTP under HMAC-SHA-512, recovery and email codes;
    - `symmetric_legacy`: TOTP under HMAC-SHA1, accepted by default.

    `legacy` names RSA below 3072 bits only.
  - Only the platform policy can reopen a refused class, with a warning and an audit row.
  - `pubKeyCredParams` lists the accepted algorithms strongest first. The RSA modulus size is
    checked at registration.
  - ML-DSA needs Go 1.27 (`crypto/mldsa`), on the go-webauthn side; the module moves to it in
    #4348.
- **Symmetric choices follow CNSA 2.0** where nothing imposes otherwise: AES-256-GCM for sealing;
  HMAC-SHA-384 and HKDF-SHA-384 for peppers and derivations; SHA-256 for 256-bit random tokens
  (ADR-156).
- **Agility.** Every factor, passkey and recovery-code batch stores its algorithm, its class and
  the transport its enrolment crossed. Withdrawing a class, like narrowing the allowed methods,
  primary credentials, algorithms or enrolment transport, is a policy edit and a rise: the
  withdrawn credentials stay held and count until its hold date (§4), unless the withdrawal names
  the class broken, which the platform policy alone does. `GET /api/admin/mfa/inventory` counts
  factors by method, algorithm and class.
- **Transport.** A TOTP seed crosses the network once, at its enrolment, and recovery codes at
  each issue: the first batch and every regeneration. A classical key exchange recorded today
  could deliver them later. The ingress must negotiate a post-quantum hybrid group:
  SecP384r1MLKEM1024 first, X25519MLKEM768 for browsers (#4346). The proxy may report the
  negotiated group in a header the server trusts only from its proxies, after the terminator
  strips and rewrites it. Sending a shared secret over a classical transport warns, and the
  policy can refuse it.

### 6. SSO: an identity provider may stand for the second factor, per provider

- **The switch.** A provider may be marked `idp_satisfies_mfa` (off by default), with a
  `required_amr`. Without a `required_amr`, a provider's proof is never a second factor, flag or
  not. `required_amr` is a list of alternative method sets: the ID token meets it when it asserts
  every method of one set the allow-list admits. A set names exactly one method of the closed
  allow-list of its provider's issuer family, and beside it only a knowledge factor or a biometric
  (`pwd`, `pin`, `face`, `fpt`, `iris`, `retina`, `vbm`), which never stands alone:
  - Entra ID: `hwk`, `fido`, `totp` and `hotp`; never `swk`, which Entra ID asserts for
    passwordless phone sign-in;
  - Okta: `pop` and `phr`; never `swk`, which Okta asserts for an Okta Verify push;
  - any other issuer: `hwk`, `sc` and `pop`, from the IANA registry.

  A possession value with nothing beside it stands only where its family documents user
  verification for it: Entra ID's `fido`, and its `hwk`, which it asserts only for Windows Hello
  for Business and multi-factor certificate authentication, both phishing-resistant. Okta's `pop`
  and `phr` count only beside `pwd`: Okta's FastPass without user verification is one factor, user
  verification being enforced at its enrolment only, and its passkey authenticator signs in a key
  without a PIN by default. A push never stands for the second factor: no family's list names the
  value it asserts (`rsa` and `ngcmfa` at Entra ID, `swk` at Okta). Nothing else ever counts, alone
  or beside a listed method: `mfa`, `mca` and Entra ID's aggregates `ngcmfa` and `wiaormfa` (Entra
  ID and Google assert `mfa` after an email code or an SMS too); `otp`, which Entra ID documents as
  a one-time passcode sent by email or text message; the other first-factor methods (`kba`, `user`,
  `wia`, `x509`, `rba`, `geo`, and `rsa`, Entra ID's Authenticator); the mailbox and phone methods
  (`email`, `emailotp`, `sms`, `tel`), a provider's mailbox code never being a second factor; and
  any value the list does not name. A `required_amr` none of whose sets the list admits stands for
  nothing. The issuer family is a field of the provider's configuration, defaulted from its issuer
  — Entra ID's `https://login.microsoftonline.com/<tenant>/v2.0` — and generic otherwise; an Okta
  provider, whose issuer may be a custom domain, declares it. A link another lineage wrote before
  its account's first enrolment is no multi-factor proof anywhere, and a risk signal at every
  sign-in, until a sign-in proves it beside a held factor (§4). The flag trusts the provider's own
  authenticators whatever their class, and a provider's passkeys may sign with P-256, which this
  record refuses as a local factor (§5): setting it is an explicit trust decision per provider,
  which the untainted-only step-up below records. The flag decides whether the provider's `amr`
  alone meets a requirement (§2, Rule 8), and protects the accounts linked to the provider by a
  link that carries no `mail` (§2, Rule 3); where the provider's proofs count is §2's alone
  (Rules 6 and 7). Until step-ups are armed (§9), the flag makes no proof multi-factor.
  - Turning the flag on, changing `required_amr`, or setting or changing the issuer family, is a
    `sign_in_config` step-up for an org's provider and a `platform` step-up for a deployment-level
    one, met by untainted proofs only, by none made through that provider, and by an actor whose
    grant carries no anchor (§3). It is a full step-up of its category from the slice that ships
    it, armed or not, with the compiled maximum age, and a personal access token never makes it
    (§3). An org none of whose owners has an untainted credential and an untainted grant asks a
    super-admin. Reopening a class for a provider's ID-token signatures, a field of the platform
    policy, is the same untainted-only `platform` widening.
  - Turning it off is a step-up of the same category, under §3's terms for an act that takes a
    source of protection from the actor's account or another's; Rule 3 judges the sources it takes
    from the accounts linked to the provider.
  - **Re-pointing** a provider — editing its issuer, its discovery or JWKS location, its client id
    or its claim mapping, not rotating its client secret — is a step-up of the same category, under
    the same terms. It turns `idp_satisfies_mfa` off and voids `required_amr` and the classes
    reopened for the provider; turning the flag back on is the untainted-only widening.
    Disabling a provider is not a re-point: while it is disabled no sign-in and no step-up goes
    through it, its flag and trust settings stand, and the accounts it protects stay protected.
    Taking the trust away is turning the flag off.
  - **Deleting** a provider (`handleDeleteOrgSSOProvider`) leaves its links in place and is judged
    as re-pointing it: it counts no proof made through the provider, and Rule 3 judges the sources
    it takes. Deleting its org (`handleAdminDeleteOrg`) is a `platform` act that only marks the org
    for deletion; past the org-deletion grace, the nightly purge (`PurgeOrg`) removes its providers
    and keeps their links, an act no proof authorized, which never ends a protection (§2, Rule 3).
  - A provider's flag, `required_amr` and reopened classes stand under the issuer, the discovery
    and JWKS locations, the client and the claim mapping they were set under; an edit of any of
    them is a re-point. A deployment-level provider is configured outside the platform policy: its
    trust settings live in a record of their own, as an org provider's do, bound to its five-tuple
    the same way, and a boot that reads another value voids them. Google and GitHub always get the
    local factor (decision 2): the flag is refused on the deployment-level `google` and `github`
    connectors, on an org's GitHub-team gate (`KindGitHub`), and on any generic or org provider at
    Google's issuer (`https://accounts.google.com`, `accounts.google.com`) or GitHub's
    (`https://github.com`), and such a flag, set anyway, is void: it neither protects nor counts.
    For every provider, a discovery that reads another JWKS location voids them too: an org's
    connector discovers at every sign-in, the deployment-level generic connector at its first use
    and then hourly. Each voiding is audited and, as an act no proof authorized, never ends a
    protection (§2, Rule 3).
  - **Transport.** The flag is set, and a provider's `amr` counts, only while every location the
    connector requests — discovery, JWKS, token, userinfo — is https, no redirect it follows goes
    from https to http, and the discovery document advertises an https authorization endpoint. One
    setting of the deployment lets its own generic provider be reached over http, never through a
    redirect from https to http; once it is withdrawn the flag stops counting at once, and the
    accounts it protects stay protected. What the user's browser crosses past the authorization
    endpoint is outside the connector: it is part of how the provider authenticates its user, which
    the flag trusts.
- **The proof.** The connector returns a verified proof record: issuer, subject, `auth_time`,
  `amr`, `acr`, the signature's `alg`, and the class of the key that verified it. It requests
  `auth_time` and `amr` wherever the provider can assert them: Google includes each only when the
  authentication request names it in its `claims` parameter and the client's console setting
  enables it; Entra ID, as optional claims of the app registration; GitHub, an OAuth 2.0 provider
  whose sign-in yields no ID token, asserts neither. The Google and GitHub connectors read the
  userinfo endpoint today and verify no ID token, so Google's `auth_time` and `amr` count only
  once its connector verifies the ID token that carries them (#4347). The proof's `at` is the
  `auth_time` its token asserts. A proof that asserts none takes the callback's time for the
  sign-in it opens and for the first enrolment inside that session, and no other maximum age
  accepts it.
- **A step-up through the provider** sends `max_age`, the category's maximum age in seconds, and
  `prompt=login` where the provider supports them, and refuses an ID token whose `auth_time` is
  absent or older than the request's start minus `max_age`. Google documents neither: its
  `prompt` values are `none`, `consent` and `select_account`. GitHub's authorization request
  takes `prompt=select_account` only. A step-up through Google without its `auth_time`, or
  through GitHub, therefore meets no maximum age; with Google's `auth_time` enabled, it meets one
  only when Google's last authentication is that recent, since neither lets the connector force a
  new one. A Google- or GitHub-only account thus enrols a factor before any step-up its provider
  cannot meet.
- **Signature acceptance is an allow-list by class.** An `amr` is usable only from an ID token
  whose signature the connector verified under a key of a class accepted for that provider:
  `pq`, `interim`, and the classes the platform policy reopened for that provider under its
  current issuer (§4). The class is measured on the key: its curve, its RSA modulus in bits, its
  ML-DSA parameter set for an `AKP` key. A key whose `use` is not `sig` is refused, and so is a
  token whose `alg` differs from the key's declared `alg`, or, for a key that declares none
  (Entra ID's do not), names an algorithm of another key type or curve than the key's. Today's
  verifier, through golang-jwt, already refuses an algorithm of another key type and a signature
  of another curve's size; it reads neither `use` nor the declared `alg` (#4347). The class
  gates the `amr` only: as a primary credential, a provider signs in whatever its signature
  class (§2, Rule 2).
- **Where its proofs count** follows §2. An org's provider anchors its proofs
  `org:<id>/<provider>`: they count in that org and its teams, and at the account level of an
  account every primary credential of which carries that anchor (§2, Rule 6); never for the
  platform (a super-admin's requirement included), in another org, or for a step-up that changes or
  unlinks that provider. A deployment-level provider anchors nothing, so Google and GitHub accounts
  are untainted. Google and GitHub always get the local factor (decision 2).

### 7. Personal access tokens

- A personal access token records the proofs of the lineage that minted it, frozen: no later
  proof, from a browser or elsewhere, joins them. Minting one is a `credentials` step-up landing
  on the team it pins: the body's team, else the `X-Iterion-Team` header's, else the minter's
  token's own team. Regenerating or re-enabling one is a `credentials` step-up landing on the
  team the token already pins, whatever team the request's own token selects, and a
  regeneration's replacement keeps that pin. Only a super-admin mints, regenerates or re-enables
  a token that pins none: a super-admin branch, landing on the platform with a `platform`
  step-up (§3); re-enabling a legacy token that pins none is refused to any other owner. A
  super-admin's mint whose body names no team pins none, whatever team the header or its token
  selects (`pat_routes.go:199`). A super-admin's pin bounds nothing, each request of its token
  judged where it lands.
- Each use is judged by the Use contract (§3) in the scope it lands on: its pin, or its owner's
  default team at that moment for a token that pins none. A binding requirement its proofs do not
  meet refuses it (§2, Rule 10), with a clear error code and an audit row; a warning mail goes out
  before the deadline when the deadline lies in the future, a date taken back included (§4). Every
  token minted before this change holds no proof but that stand-in (§2, Rule 4), which stands for
  no second factor. Its owner mints a new one after enrolling.
- Once step-ups are armed (§9), a token never meets a step-up category that has a maximum age,
  however young its proofs: by the compiled defaults it reaches no `platform`, `sign_in_config`,
  `account_security` or `credentials` act, and it never signs out everywhere. From the slice that
  ships them, armed or not, it never makes the acts that ask their category armed or not (§3),
  whatever maximum age the platform policy lifts, and it is refused while its owner is enrolled or
  has a passwordless passkey, held or not, and holds no held factor (§2, Rule 11). Revoking or
  disabling a token and purging a revoked one carry no category (§3) and stay open to it.
- The first enrolment of an account neither enrolled nor holding a passwordless passkey disables
  every token minted before it (§4), and so do the administrator's and the offline reset once
  `mfa-records-armed` is read: the account records a token floor, and a token minted before it
  stands again only once slice-1 code's re-enable records the floor on that token; clearing
  `disabled_at` lifts no floor, and regenerating a token the floor refuses is refused
  (`pat_routes.go:374`), its owner re-enabling it first: a token a stolen password minted ends
  there. Its owner re-enables each token it keeps, one by one, by the `credentials` step-up
  re-enabling already is, made in a session of the enrolled account, and a super-admin its token
  that pins none by a `platform` step-up; a legacy token that pins none, of an owner who is no
  super-admin, cannot be regenerated (`pat_routes.go:410`), and this record refuses its re-enabling
  once the account's first enrolment has disabled it, which the code allows today: the first
  enrolment ends it.
- Every bootstrap reconcile that installs the declared password, grants the platform role or
  re-activates the account revokes every token of the account in its transaction, with its
  credential writes (§8), as ADR-190 (#4336)'s bootstrap rule does, so it disables none: a
  revocation is final, re-enabling or regenerating such a token answers 409 (`pat_routes.go:618`,
  `:392`), and its owner mints new ones (§8); a mint that races the reconcile records the floors
  its transaction read and is refused by the reconcile's token revocation floor or by its own
  standing read, whichever commits first, and moves no version (§8, *Outside the transaction*).
- Service credentials (webhooks, team tokens) are not human credentials and stay outside this
  rule.

### 8. Recovery and administration

- **Reset by email.** `ConfirmPasswordReset` revokes every session of the account and writes a
  password with no anchor on an unprotected account, and anchored `mail` on a protected one, which
  is then `recovery_pending` (§2, Rules 3 and 4), in one transaction with the link's consumption
  (below). The reset opens a session through the gate like any sign-in: on a protected account,
  only beside a held factor or another primary credential that counts at the account level
  (Rule 11), which re-anchors the password when it is cleaner than `mail` (Rule 5). It also sets
  the account active, a disabled or erased one excepted (`password_reset.go:338-339`).
- **Admin reset.** It ships with slice 1, beside the first factor (§9). A super-admin resets an
  account after a `platform` step-up, in one transaction on the account's credential version
  (below): an enrolment that commits between the reset's read and its commit makes the reset
  conflict and read again (W292). `ResetPasswordByAdmin` removes the second factors, recovery codes
  and passwordless passkeys, marks the account protected until it enrols and writes a temporary
  password with no anchor under `pending_password_change`, which proves that enrolment, in that
  transaction (§2, Rule 3; §4): until then a sign-in completes only through, or beside, a password
  the platform administration wrote since the reset or one the account wrote on such a password's
  proof, and only a proof of such a password proves the enrolment. On an account a marking protects
  until it enrols — this reset's, the offline reset's, a rotation's, the declared administrator's
  —, every lineage opened through any other credential, the password the reset or the rotation is
  taking away included, reaches only the restricted credential (§4) at every request, and every
  token minted in it is refused, one minted before slice 1 included, whose stand-in names no
  password (W1803), whether it opened after the marking or before it — a marking no revocation
  precedes, the pod's when `mfa-records-armed` arms it, a boot's or an own removal's, finds such
  lineages open (W1411) —, whatever scope it lands on and whether or not a requirement binds there:
  it meets no step-up, mints no token and makes no platform act, before `mfa-step-up-armed` too,
  and the next reset or rotation, or the first enrolment, ends it. A token minted before a reset is
  such a lineage's: on a pod that read `mfa-records-armed`, the reset's marking refuses it until
  the first enrolment, whose transaction disables it; on a pod that has not read that step yet, in
  §9's convergence window, which enforces no marking, the reset's token floor, which every slice-1
  pod enforces, armed or not, as it enforces the first enrolment's, alone refuses it, so the floor
  commits in the reset's transaction (W1707, W1912). Before `mfa-records-armed` is read, it works
  as today on an account that does not hold the platform role: it writes its temporary password,
  removes nothing, protects nothing and disables no token; it is the recovery path without email
  (`auth_admin.go:181`, `cloud-user.md:172`). The reset, the address change, the erasure and every
  status change — disabling, re-enabling, setting `pending_password_change` (`auth_admin.go:96-97`)
  — of an account that holds the platform role ask a full `platform` step-up from slice 1, whatever
  `mfa-records-armed` says, and the reset of an account that holds a factor, a code or a passkey
  asks it once that step is read: these are acts that ask their category armed or not (§3), which a
  personal access token never makes, so the CLI, which authenticates with one
  (`pkg/cli/remote.go:20`), is refused on such a target:
  `iterion remote admin users reset-password` and `erase`, and an `update` that carries a status or
  a role, or changes its address (`cmd/iterion/remote_admin.go:103`). In the convergence window a
  pod that has not read the step may serve it while another pod has already let the account enrol:
  that factor stays, and a reset on a pod that read the step removes it. The administrator's reset
  also resets a disabled account, which today's handler refuses (`pkg/server/auth_admin.go:205`),
  and leaves it disabled until the administrator sets it `pending_password_change`: an account a
  thief holds is disabled, reset, then re-enabled into its forced rotation, so no session the thief
  opens after a re-enabling loops acts against the reset (W2204). Every reset, the administrator's
  and the offline one, revokes every session of the account (today `ResetPasswordByAdmin`'s passes
  before and after its write, `password_reset.go:480`, `:498`) and, once `mfa-records-armed` is
  read, disables every token, as the first enrolment does, both in its transaction (below); the
  marking the reset gives holds on a pod that read the step, after the same convergence window, and
  its token floor on every slice-1 pod. Replacing the password ends `recovery_pending` unless
  another primary credential, such as an auto-linked link, still carries `mail` (§2, Rule 3).
- **Offline escape.** `iterion admin mfa reset --email`, which ships with slice 1 too, covers a
  super-admin who lost every factor: it removes them, marks the account and writes a temporary
  password with no anchor under `pending_password_change`, which the forced rotation replaces, in
  one transaction, as the admin reset does. It therefore also covers a super-admin whose password
  an email reset anchored `mail`. Before `mfa-records-armed`'s apply it works as today's reset
  does: it writes its temporary password, removing and protecting nothing. `iterion admin mfa
  policy`, which ships with slice 3 and the policy it edits, sets the platform policy's requirement
  for a role offline: the way back when a class named broken leaves a `super_admin` requirement
  nothing armed can meet, which it refuses to set, as the platform step-up's edit does (§4). It
  also widens the platform's allowed primary credentials, never narrowing them, the way back for a
  super-admin who holds no primary the policy allows, and reopens a class named broken. Both
  offline tools need the database, the reset needs the ring even before sealing to bind the act id,
  and both need the fleet registry and refuse while the ledger cannot be read or records an apply of a step
  their binary does not know. For a ledger that cannot be read, `--assume-applied <steps>` takes
  them past it, each use logged and audited: it is refused while the ledger reads, for a step their
  binary does not know, and while the fleet registry lists a live member whose capability set holds
  a capability their binary lacks, lists no live server, or cannot be read. Under it the offline
  reset acts as if every step its binary knows were applied — it removes every factor, code and
  passkey, protects the account and disables its tokens — and the policy tool only relaxes a
  requirement.
- **The bootstrap administrator.** Every creation path reserves the declared address —
  registration, an invitation's acceptance and a first sign-in refuse it — and the bootstrap
  promotes the account at that address. The bootstrap reconcile installs the declared password with
  no anchor at every boot where it drifted, over an administrator's reset's password too, logged
  and the operator's alone. Every reconcile that installs it, grants the platform role or
  re-activates the account is one transaction that ends every session and SSO link of the account
  and revokes every personal access token with its credential writes (below): that is the bootstrap
  rule of ADR-190 (#4336), whose passes before and after the write the transaction subsumes, and a
  revocation is final (§7). A rehash or a re-seal of the same password installs nothing and ends
  nothing (§2, Rule 4). From slice 1, a reconcile removes the account's factors, recovery codes and
  passkeys only on a rotation — a declared password other than the one it last installed — or on an
  account with no verifier it can open; one whose verifier verifies the declared password keeps
  them, whether it installs that password again over a drift — the account's own change or its
  mailbox's reset —, re-activates the account or grants the platform role, so the declared password
  signs in only beside a held factor (§2, Rule 11). A rotation removes them, marks the account
  protected until it enrols, writes the password, which it designates, moves the current verifier
  among the replaced ones and records the new verifier, all in its transaction. From its commit on,
  the password it replaces is a replaced one, refused if declared again, a rollback of the Secret
  included — a binary rolled back to slice P before `mfa-records-armed`'s claim knows no verifier
  and installs it again, which the next slice-1 boot refuses to judge and leaves stored, logged at
  error, until the operator declares a password never declared before —, and a boot that dies
  before its commit leaves the account as it was, so the next boot reads the same drift and rotates
  again: a leaker's factor never outlives the rotation. The verifier is an Argon2id hash of the
  declared password it last installed, with its own salt and the deployment's parameters, sealed
  under the `secrets` key ring as ADR-190 (#4336) seals a password hash and kept beside the
  account; every writing reconcile records it, and so does an aligned slice-1 boot that finds none
  it can open, or one that verifies another password, which then joins the verifiers it replaced. A
  boot is aligned only when the stored password verifies the declared one and carries no anchor. A
  boot is judged against the verifier it read, before it records one: a drift with none recorded,
  or none a ring key opens, reads as a rotation, conservatively, and so does an aligned boot whose
  verifier names another password, whatever else it does, re-activating the account or granting the
  role included; an aligned boot that finds none it can open removes the factors, recovery codes
  and passkeys as a rotation does when it re-activates the account or grants the role, and
  otherwise removes nothing and records its verifier. A declared password one of the verifiers it
  replaced verifies is never installed, nor judged, again, whatever the current verifier says, the
  boot drifted or aligned: the reconcile refuses it, logs at error, and the boot goes on; a
  replaced verifier no ring key opens refuses nothing. The re-seal tool of ADR-190 (#4336) carries
  every record this decision seals under the ring to the current key by compare-and-set — the
  verifiers, current and replaced, the TOTP seeds and the WebAuthn and passkey credential records
  (§1) — and reports, batch by batch, every unconsumed recovery-code batch peppered under an older
  key, whose pepper it cannot re-derive without the codes: the Studio asks that batch's owner to
  regenerate it, an `account_security` step-up (§3). A key leaves the ring only once the report of
  a binary that knows every record kind of the steps the ledger records counts, per key, no
  password hash, seed, credential record, verifier or unconsumed batch under it: the tool, its
  report and `--apply` refuse while the ledger records an entry of a step their binary does not
  know, or while a live server's `secrets_key_checks` record, which carries its binary's compiled
  capability set, names a capability their binary lacks, so an older binary's report never governs
  while the ledger records a step of this record or a binary of slice 1 or later serves; a fleet
  rolled back to slice P before any of them is censused leaves slice P's report to govern, and a
  key it then retires voids the bootstrap verifiers slice 1 sealed under it, the replaced ones
  included, as a lost key does (Consequences). That is what the retirement rule of the secrets
  reference, every at-rest record rewritten (`docs/secrets-reference.md`), means for the records
  this decision adds, and for them that report governs. Slice P ships these refusals, in the binary
  that must make them; slice 1 extends the counts, and the operator's runbook with them
  (`cloud-admin.md` §8, step 3, ADR-190 (#4336)), and the runbook's recovery from a lost key
  (`cloud-admin.md` §2 and §8, which hand every account but the declared administrator to its
  mailbox): an enrolled account whose seed, credential record or recovery codes the lost key sealed
  or peppered holds no held factor, so its mailbox's reset leaves it restricted (§2, Rules 3 and
  11), and it takes the administrator's reset, which the declared administrator makes once enrolled
  on the declared password. Once `mfa-records-armed` is read, the account at the declared address
  is protected until it enrols, as after the administrator's reset: the first boot creates it so,
  every pod marks it so when a read of the step's apply record arms it, the fallback read included,
  every boot that finds it holding no factor, code or passkey marks it so, and so does, in its own
  transaction, every act of the account that leaves it holding none — a factor's, a passkey's or
  its recovery-code batch's removal, the last recovery code consumed —, so its mailbox never resets
  it untainted between that act and the next boot. A marking is one transaction on the account's
  credential version, as every credential act is (below), and a pod enforces the step only once its
  marking has committed (W295). A marking designates, in that transaction, the password that proves
  that enrolment: the declared password — the stored one when it verifies the declared plaintext
  the marking holds, whoever wrote it, before slice 1 included, or the one a bootstrap wrote, a
  rehash or a re-seal of it included, which binds that write's identity again in its
  compare-and-set as it binds the annotation (§2, Rule 4) — or, when no password is declared, the
  password an unmarked account holds when it is marked, if it carries no anchor as slice-1 code
  reads it, a field naming another hash reading as `mail`. The administrator's and the offline
  reset, and a rotation, mark the account and designate the password they write in one transaction,
  so no reader finds the one without the other; a marking that found no password it may designate
  leaves the designation empty: a marking never names a password the account no longer holds. A
  boot reads that empty designation and fills it with the declared password, written or found
  aligned, and with no password declared leaves it empty, which only a reset or a declared password
  fills. No marking designates a password a verifier the bootstrap replaced verifies, where the
  marking holds the declared plaintext to tell; with none declared it holds none, so every act that
  verifies a presented password — a sign-in, the enrolment's re-proof, the forced rotation
  (`ChangePasswordPending`) and a password change's re-proof — checks it against the replaced
  verifiers a ring key opens, once the stored hash verifies it and after ADR-190 (#4336)'s lock
  decision, so a locked account's right password still answers after the same work as a wrong one,
  as every Argon2id verification this record adds does: such a password proves no enrolment, and a
  password written on its proof inherits no designation. The bootstrap reads the platform role
  through its annotation, an unset read being a grant, binds the annotation of the role it grants,
  and its removal of the account's links is a removal no proof authorized (§2, Rules 3 and 6). An
  aligned restart whose verifier verifies the declared password writes no credential. With no
  password declared, a boot re-issues the temporary password of an administrator still
  `pending_password_change` and logs only the event and account id, as on creation, ending sessions as
  ADR-190 (#4336) has it (`grantUnderRevocation`, `:2008`), only when a committed read finds no
  apply record of `mfa-records-armed`: a boot whose committed read fails and falls back to the
  primary's own entry, or one the hatch booted, re-issues nothing once it sees there a claim of the
  step a majority acknowledged, the fact §9's fallback read arms on, which a re-claim keeps in the
  entry's history. From the step on, a boot with no declared password re-issues and logs nothing,
  so the offline reset's password stands. Only that reset discloses it once, interactively after durable commit.
- **Every credential act is one transaction** (decision 10). Slice 1 ships the rule; a pod enforces
  the marking only once it has read `mfa-records-armed`'s apply record (§9), and the token floor on
  every slice-1 pod, armed or not (W1707).
  - *Acts.* The administrator's, the offline and the email reset's confirm; the bootstrap reconcile
    — an install, a rotation, a grant, a re-activation — and a boot's marking; the first enrolment,
    every later write or removal of a factor, a passkey or a recovery-code batch, an own removal
    that leaves the account holding none included, and the last recovery code's consumption; the
    in-session password change and the forced rotation (`ChangePasswordPending`); an SSO link write
    that changes what protects the account, and every unlink (`UnlinkExternal`), whatever it takes
    away; an address change's confirmation (`ConfirmEmailChange`); an administrator's status,
    address or role change and its erasure, on another account (`PATCH /api/admin/users/{id}`,
    `POST /api/admin/users/{id}/erase`); and the marking a pod writes when `mfa-records-armed` arms
    it. Each computes its expensive inputs first, outside any transaction — the Argon2id hash of a
    new password and the verification of a presented one, a seal, a TOTP check, a WebAuthn
    assertion —, then commits all of its writes in one multi-document transaction, across every
    collection they touch, all in the one database the store opens (`st.DB()`); Valkey holds none
    of them. No act needs more than one.
  - *Contents.* A reset: the removal of the factors, recovery codes and passkeys (`mfa_factors` and
    the other MFA stores), the marking and the designation of the temporary password it writes,
    `pending_password_change`, the token floor once `mfa-records-armed` is read, and the raise
    (`session_revocations`). The email reset: the link's consumption, the password, the account's
    status and the raise, so a confirm that fails leaves its link unspent and `releaseReset`
    nothing to give back. A writing reconcile: the password, the role and its annotation, the
    status, the verifiers, on a rotation the removal and the marking, the SSO links' removal with
    its record (`oidc_links`), the token revocation and its floor, the pending invitations a
    session created (`invitations`, which ADR-190 (#4336)'s end of what the sessions minted
    deletes), the clear of slice P's grant-revocation-pending mark (*Slice P's code*), and the
    raise with the SSO link floor. The first enrolment: the factor and the first recovery-code
    batch, the raise, the token floor, the marks on older links (§4) and the marking's clear. A
    later factor's, passkey's or batch's write or removal: its record and the protection-source
    version (§3), and, for an own removal that leaves the account holding none, the raise and, for
    the declared administrator, the marking. The password change and the forced rotation: the
    password, the designation it carries on, and the raise. A link write: the link, its record and
    the protection-source version. An unlink: the link's removal with its record and, where it
    takes a source, the protection-source version, decided on the primary credentials its
    transaction reads (`ErrLastSignInMethod`, `oidc_service.go:823`, and slice P's
    `ErrLastSSOIdentity`, a 409 under the code `last_sso_identity`). A marking: the marking and its
    designation. An address change's confirmation: the address and its pending change's
    consumption, its requesting lineage's standing read again (§3). An administrator's address
    change or erasure: the field it writes and its target's credential version; its role or status
    change: the role with its annotation or the status, and its target's standing stamp; each, its
    actor's row (*Serialisation*); a disable is a raise outside an act besides. A raise outside an
    act (*Raises*): for a sign-out everywhere and an administrator's disable, the raise and the
    account's standing stamp, the token revocation floor, the removal of the links a session wrote
    with its record and their floor, the pending invitations a session created, and for the disable
    its status; for a reuse revocation (`reuseDetected`) of a lineage that stands, or that wrote a
    link it would remove, its lineage's revocation, the standing stamp and the removal of the links
    that lineage wrote with their record, and, for a session row written before lineages, what a
    sign-out everywhere ends but the token floor: no reuse revocation floors the account's tokens,
    and a presentation of a lineage that no longer stands writes nothing (*Raises*). A session
    signed out whose lineage stands: its lineage's revocation and the standing stamp; a sign-out
    presenting a token whose lineage no longer stands — revoked, or ended by its account's
    generation — revokes and writes nothing (*Raises*).
  - *Serialisation.* A credential act — an act on an account's credentials — bumps that account's
    credential version, on its row, in its transaction, and commits only on the version read before
    anything its checks rest on (its caller's standing and step-up, the stored hash a re-proof
    verifies, the factors, the marking and its designation, the proofs it owes, and on another
    account the factors its admission judges, its target's platform role and status being read
    again and compared, below): its caller's own account's at its request's standing check, another
    account's in the route's own pass, before the handler reads that account or parses the body,
    since the identity middleware's first pass runs before the route names it
    (`pkg/server/middleware.go:125-131`), a read after the admission missing what commits between
    them (W2104). Nothing else moves that version: a raise, a role write, a step-up, a mint and a
    write a category gates leave it where it is (*Raises*). It commits only if its caller still
    stands: its transaction reads again the standing of the credential that makes it — a session's
    access token's expiry, its lineage's revocation and its account's generation; a personal access
    token's row and the account's token floors against those it recorded, never its minter's
    lineage nor the generation, the transaction writing that token's row last, by an increment of
    its `touch` counter, so a revocation or a disabling of the token committing during it conflicts
    with it, as a session's raise does (W2600); for either, its account's status and marking —, the
    chokepoint §3 puts on every write a category gates, and commits nothing for one that no longer
    stands: the body read before the checks bounds how long a request waits between them and its
    write, and that read closes the handler's own time (W2000 to W2002, W2006 to W2009, W2102,
    W2103, W2200 to W2203, W2209). Every standing change writes the account's standing stamp, a
    field of its row no version check reads (*Raises*), and a transaction that writes a row
    conflicts with any write that changes that row during it, every write this record makes on an
    account's or a token's row being an increment (`$inc`) or a changed value, since a write that
    rewrites a stored value changes no document and conflicts with nothing (§3, *The standing at
    the write*; W2602): an act on its own account conflicts with a raise its transaction overlaps
    (W1911, W2105, W2301), and with a gated write of its account that overlaps it, which its retry
    passes (W2401). An act on another account — the administrator's reset, an administrator's
    status, address or role change and its erasure, each listed in *Acts* — commits on its target's
    credential version, read at its admission, and on what its admission judged of its target that
    no version covers — its platform role, read through its annotation, and its status —, read
    again in its transaction and compared: an act admitted while its target held no platform role
    starts again from its reads once a grant lands, its admission then asking the step-up what it
    finds asks (W2700). It compares neither its target's standing stamp, which its target's own
    raises move (W3002), nor the version of any grant of its target, which every role writer of an
    org or a team moves, member edits carrying no maximum age, so a token makes them (§3): an org
    admin's token rewriting a member's org role in a loop would otherwise restart the platform's
    reset, address, status or role change and erasure of that member at every write, which only a
    disable of that org admin stops (W2804). It writes its target's row as the first operation of
    its transaction, before any read, as a raise does (*Raises*): a writer of that row that reaches
    it later — a role writer, a raise — is the later writer and starts again after its commit, and
    one that wrote it first makes the act the later writer, which starts again from its reads while
    its bound lasts, a role writer of an org or a team writing its grantee's row as its last write,
    just before its commit, as the standing helper writes its actor's (§3), so a loop of them holds
    that row only while one commits; the PSA harness proves that the act commits within its bound
    under a loop of role rewrites of its target from an org admin's token. Its disable, a raise,
    commits on no version (*Raises*, W2204) and reads its target's platform role again in its
    transaction as well, starting again when a grant landed since its admission (W2700). Each reads
    its actor's standing and platform role again in its transaction and writes its actor's row,
    never its actor's credential version (§3, *The standing at the write*): an actor's raise or
    role change writes that row, so a reset whose actor signs out everywhere while the reset's
    transaction runs conflicts (W2002), and so does a grant of the platform role to a thief's own
    account, another super-admin's disable or an address moved to a thief's mailbox (W2300), or a
    grant or a reset whose actor another super-admin strips of the role meanwhile, which one held
    past its checks reads (W2401). The actor's credential version moves only with the actor's own
    credential acts, so an actor's gated writes, its own or a stolen copy's, looped, refuse none of
    its acts on other accounts (W2401), the write conflict their shared row meets only restarting
    the later writer (*Raises*); an act on a provider does the same in its provider write's
    transaction (§3, W2302).
  - *Retries and the commit.* Of two credential acts on one account, one conflicts and starts again
    from its reads — its admission, and, outside any transaction, the expensive inputs a re-read
    invalidates —, never on what it read before, answering `ErrCredentialConflict` once its own
    retries give up: a 409 under the code `credential_change_busy`, which slice P's
    `ErrCredentialChangeBusy` already answers at every site that maps it (`authError`,
    `pkg/server/auth_views.go:294-295`, and `auth_admin.go:239-240`) and audits under the refusal
    reason `busy` (`audit_login.go:241`), so a client retries on one code (W292, W1500, W2104). The
    act runs its own transaction — `StartTransaction`, its reads and writes, then
    `CommitTransaction` — on a context whose deadline is its bound,
    `ITERION_CREDENTIAL_ACT_TIMEOUT` (10 s by default), its retries, its commit's majority wait and
    the abort of a refused one within it, as slice P's key pin bounds its own (`pinOnce`, under
    `pinWriteTimeout`, 30 s, answering within twice it,
    `pkg/secrets/keyagreement/keyagreement.go:637`, `:669`); never the driver's `WithTransaction`,
    which commits on a context stripped of its deadline
    (`vendor/go.mongodb.org/mongo-driver/v2/mongo/session.go:210`), sends that first commit with no
    `wtimeout` (`vendor/go.mongodb.org/mongo-driver/v2/x/mongo/driver/operation.go:1727-1730`,
    `:1699`), replays every commit labelled `UnknownTransactionCommitResult` — every write-concern
    failure but two codes (`operation.go:938-942`) — for up to 120 s (`session.go:218`, `:31`), and
    starts its callback again only on an error labelled `TransientTransactionError`
    (`session.go:181`), never on a moved version, the act's own refusal. The v2 write concern
    carries no `wtimeout`: the context's deadline bounds the majority wait, the driver sending each
    commit with `maxTimeMS`, the time left less the fastest round trip (`operation.go:1812`,
    `internal/driverutil/operation.go:44-54`), and reading its reply under that deadline
    (`x/mongo/driver/topology/connection.go:441-442`); a commit whose majority wait the server cuts
    at `maxTimeMS` answers `MaxTimeMSExpired`, which the driver labels
    `UnknownTransactionCommitResult`, as it labels a commit a step-down or a lost connection
    interrupts (`x/mongo/driver/operation.go:1050-1052`). The act's loop starts again from its
    reads on a moved version and on a write conflict; on a commit labelled so it sends the same
    commit again while its bound lasts, as `pinOnce` does (`keyagreement.go:752`), the server
    answering a commit it already applied as committed, and answers `credential_not_durable` once
    the bound has passed on an outcome still unknown (*Stores*). Slice 1 proves the act's, the
    raise's and the standing helper's answers on slice P's PSA harness (`task test:mongo:psa`),
    whose set without its secondary is the one *Stores* names, and proves there that a raise
    commits within its bound while a loop of acts and gated writes runs on its account (*Raises*).
  - *Raises.* A raise outside an act — a sign-out everywhere, an administrator's disable, a reuse
    revocation, a session signed out — is one transaction that writes, with the raise and its
    removals (*Contents*), the account's standing stamp, never its credential version: an act on
    the account whose transaction it overlaps conflicts with it, and one it precedes reads its
    caller's standing ended (W1911, W2105, W2301). A raise commits on no version and no stamp it
    read, its removals decided on what its own transaction reads, and no version refuses it. The
    store's conflict is symmetric, though: of two transactions that write the account's row, the
    later writer aborts (Mongo's write conflict, labelled `TransientTransactionError`), and a write
    outside a transaction waits for the one in flight. So a raise writes the row as the first
    operation of its transaction, a read before it opening a snapshot a committed write would make
    it conflict with, and starts again from its reads on a write conflict while its bound lasts,
    where an act on its own account and the standing helper write it last, just before their
    commit, and an act on another account writes its target's row first (*Serialisation*), and the
    PSA harness proves that a raise commits within its bound under a loop of acts and gated writes
    on the account (*Retries and the commit*): a session that loops acts on the account — codes
    regenerated, a factor written and removed, again and again — never starves the sign-out
    everywhere or the administrator's disable that cuts it, the disable judged on its actor's
    standing and role and on its target's platform role, read again in its transaction (W2204,
    W2401, W2700). A presentation of a retired refresh token whose lineage no longer stands —
    revoked by its first reuse or a sign-out, or ended by its account's generation — and that wrote
    no link a reuse revocation would remove revokes, removes and writes nothing: it answers the
    refusal and logs the security event. The oldest link of an account without a password, every
    link of which that lineage wrote, is none such: the removal keeps it (`DeleteSessionOIDCLinks`,
    `pkg/identity/mongo.go:946`) with its `session_lineage`, and a repeat counting it would write
    the stamp at every presentation, a lever no sign-out or disable stops (W149, W2601). Today
    every presentation reaches the revocation again (`reuseDetected` through `refreshRetired`,
    which no status read precedes, `pkg/auth/service.go:1684`, `:1465`), so one stale token
    presented in a loop from more addresses than the refresh route's per-address bucket bounds
    (`refreshRouteBucket`, `pkg/server/auth_routes.go:17`) would write the stamp at every
    presentation and make every act of its account that one overlaps conflict, which neither a
    sign-out everywhere nor a disable stops, the token being retired already; the first reuse of a
    lineage that stands, or that wrote a link it would remove, is the raise it was (W2405, W2601).
    The sign-out route is the same lever: `LogoutOf` signs out the lineage of any row the presented
    token finds, standing or not (`pkg/auth/service.go:2001-2016`), the lookup filtering no revoked
    row (`pkg/auth/refresh.go:881-882`), on a public route no bucket throttles
    (`pkg/server/auth_routes.go:52`), and a session row keeps its token's hash for the refresh
    lifetime, 30 days by default (`service.go:303-304`): a stale token presented there in a loop
    would write the account's row at every presentation — the stamp a flow's callback compares —
    and abort every act of its account that writes that row last, which neither a sign-out
    everywhere nor a disable stops. So a sign-out whose lineage no longer stands — revoked, or
    ended by its account's generation — revokes and writes nothing and answers as a sign-out does,
    its cookies cleared; the first sign-out of a lineage that stands is the raise it was (W2301,
    W2800). Both are one class, a raise whose object has already ended writing nothing: a repeat
    presentation of a retired refresh token, a sign-out of a lineage that no longer stands, a
    revocation of a token already revoked, a disabling of a token already revoked or disabled — a
    disabled token's revocation still revokes it, a revocation being final where a re-enabling
    lifts a disabling (§7; `pkg/pat/mongo.go:54-57`) —, and a disable of a disabled account (W2800,
    W3001), so no loop of stale removals moves what an act or a flow compares; such a removal
    answers as the ending it finds reads: done once a majority holds that ending, and, while the
    primary alone does, applied and not yet durable, the removal that ended it being the one logged
    and counted (*Stores*). A step-up, which revokes the lineage it replaces (§2), writes nothing
    an act commits on, nor does a token's mint, regeneration or re-enabling (*Outside the
    transaction*), nor a write a category gates (§3): none changes what an act's checks rest on, an
    act a copy of the replaced lineage makes reads the revocation in its transaction, and a bump
    would hand a session that loops a step-up, a mint or a gated write a lever on every act of the
    account (W1004, W2208, W2401, W2500).
  - *The claim.* `claimCredentialChange` (`pkg/auth/revoke.go:141`) goes once no binary of slice P
    serves: until a pod reads `mfa-records-armed`'s apply record, whose claim raises the boot floor
    past slice P, its acts, its unlinks included, take that claim beside the version, so a slice-1
    act and an older binary's change that takes the claim serialise during the rollout. Slice P
    takes it in `ChangePassword`, `ChangePasswordPending`, `ConfirmPasswordReset`,
    `ResetPasswordByAdmin`, `grantUnder` and `UnlinkExternal`, a binary from before slice P in the
    first four only, and neither takes it for a sign-out everywhere, an administrator's disable, a
    reuse revocation, a token's mint or a link's write, which meet a slice-1 act only on a document
    both write, as a raise and a password change both write the generation: the rollout's residual
    (Consequences). From then on the version serialises the acts, two unlinks sent at once
    included, which would otherwise each take, on the same read, what keeps an account with no
    password a way to sign in (W2101), and a lease would only spare a retry the milliseconds of a
    transaction make rare, behind an expiry — its 40 s bound against the detached 60 s `endMinted`
    — no correctness may hang on.
  - *Atomicity.* A process that dies, a lost compare-and-set (`IfNotStatus`, `IfPasswordHash`,
    `IfNotLockedAt`, `IfEmail`), an error or a cancelled request before the commit leaves the
    account as it was, and the retry is the same act again from any lineage that may make it, a
    first enrolment from any session that holds a valid step-up (§4) (W1506). A process that dies
    after the commit, before its answer, leaves the act standing, as `ErrCredentialNotDurable` may
    (*Stores*): its retry presents the act's id, as after that error, and no read of the account
    decides it (W2402). An act that ends its caller's lineage — the first enrolment, the in-session
    password change, an own removal that leaves the account holding none — refuses the retry that
    lineage's bearer sends at the standing check, before any record is read (§3, *The body first*),
    once it committed on the primary: the client signs in again, on the password or the factor the
    primary holds, and presents the same id from that new session, the record keyed by the id and
    binding the actor, not the lineage, and the answer that is not done showing nothing only the
    first may show. A request, an act or a sign-in racing an act lands before its commit or after
    it, never between its writes (W1004, W1302, W1303), and every write the act owes lands in its
    commit, never after it, where a process that dies would lose it (W1902 to W1910, W1912).
  - *The caller's new root.* An act that ends the account's lineages from a session — the first
    enrolment, the in-session password change, an own removal that leaves the account holding none
    — ends its caller's too and opens the caller's new session root at the new generation in its
    transaction, as `ChangePassword` revokes every session, its caller's included
    (`password_reset.go:426`), and opens the next one (`openSessionAfterChange`,
    `pkg/auth/service.go:1022`): an access token is judged by the generation signed into it, so a
    stolen copy of the caller's bearer never outlives the act, and no raise spares a lineage (W161,
    W1407, W1700). The new root is a lineage of its own, and the SSO links the caller's lineage
    wrote move to it in the same transaction, as a step-up's new lineage takes them (§2): the old
    lineage's refresh token, presented later — a stolen copy, or the caller's own client refreshing
    with it while the act's answer is in flight —, is refused and removes nothing, where a reuse
    revocation of that lineage would remove those links (`removeReusedSSOLinks`), a removal no
    proof authorized (W2005). The forced rotation, which no lineage makes, ends every lineage and
    opens the session it answers with, as the email reset does (above).
  - *Outside the transaction.* A sign-in is no act: it reads its root's generation first, on the
    primary, then the gate reads the password, the factors, recovery codes and passkeys, the
    marking and the links, on the primary too (§3, Opening; *Reads*, below), so one that read the
    account before a commit holds a generation the act's raise ends (W2003). A personal access
    token's mint, regeneration and re-enabling are transactions that read their caller's standing
    again, as an act's does, and write on the token the token floor and the revocation floor their
    transaction read: a floor an act or a raise commits after them refuses that token whichever
    commits first, so a re-enabling that read the floor before a first enrolment records no floor
    after it, and none of them bumps the credential version (*Raises*; W1004, W2202); a mint keeps
    its check after its row's write (`mintPATRow`), a refused mint revoking its row before its
    plaintext is shown. A raise outside an act commits what ADR-190 (#4336)'s `endMinted` ends
    there today (*Contents*); the rows' revocation after the commit only tidies what the floor
    already refuses: a pass before the raise and none after it would leave a token minted between
    them standing, which `endMinted`'s pass after the raise catches today (W2004). `endMinted`'s
    floor, pass, raise and pass are thus subsumed, in every act and every raise outside an act: the
    floor, the revocations and the raise commit together, a mint that raced them is refused by the
    floors it recorded or by its standing read, and no pass runs after the commit. What does run
    after it only reports or ends: the audit row, the mails, and an open socket's close at its next
    standing tick.
  - *Stores.* Mongo multi-document transactions need a replica set, which §9's
    majority-acknowledged ledger already requires; each runs on the primary and commits with write
    concern `majority` within the act's bound (*Retries and the commit*), as ADR-190 (#4336)'s
    ledger writes and key pin do: a commit the primary acknowledged alone — the implicit default of
    a set with an arbiter — rolls back at a failover. A commit no majority acknowledged within the
    bound has an unknown outcome: the act answers `ErrCredentialNotDurable` (503, code
    `credential_not_durable`), which says so — the primary may hold it, every read *Reads* pins
    there enforces it from then on, a majority acknowledges it once the set is whole, and only a
    failover to a member that lacks it undoes it —, and names the act's id. The client draws that
    id, 128 random bits, before the act's first attempt and sends it in the `Idempotency-Key`
    header, so a process that dies before answering leaves the client holding it; the act writes it
    in its transaction into the account's act history (`credential_acts`), one record per id, keyed
    by the id, whose unique index spans every account, so a retry finds the record another
    account's act wrote and answers `idempotency_key_mismatch` (W2903), and bound to the account,
    the actor, the act's kind and a keyed digest of its inputs, and kept a day by a TTL index
    (`ITERION_CREDENTIAL_ACT_ID_TTL`, 24 h by default): a set, so a later act never erases an
    earlier one's id, its growth one record per credential act, per standing-helper write and per
    imported document, which the TTL index bounds to a day of them, the routes' rate limits bound
    for the acts and the import's size for its documents. That digest is HMAC-SHA-384 under a key
    HKDF-SHA-384 derives from the `secrets` key ring under the label `iterion/act-id/v1`
    (`KeyRingSealer.DeriveKey(kid, label)`, which slice 1 adds to the ring, none deriving there
    today), the key's id stored with the record, as the recovery codes' pepper is (§1), over the
    inputs with every password, code, assertion and stored credential's value left out, so no
    password meets a fast hash, keyed or not, ADR-156's rule 2 keeping it under Argon2id alone. The
    history stores no bare digest of any input, and a dump alone tests nothing against it, an
    address included. A record whose key the ring no longer holds binds nothing, its retry
    answering `idempotency_key_mismatch`, never done, and it leaves with the day every record
    lasts; an erasure removes the account's records (ADR-159). A retry presents the same id with
    the same body: it reads that record with read concern `majority` and answers done only when a
    majority holds it; when the primary alone does — a read at `local` finds it, the `majority` one
    does not — it answers `credential_not_durable` again, naming the same id; it refuses an id
    bound to another account, actor or kind, or to other inputs than its own outside the secrets
    the digest leaves out (422, code `idempotency_key_mismatch`), the binding read with the record,
    so an id another act drew answers no act it did not make (W2604). The digest leaving every
    password out, a retry that presents the same id with another password would match it: a record
    whose act wrote a password its request carried — the in-session password change, the forced
    rotation, the email reset's confirm — answers done, or `credential_not_durable`, only once the
    password the retry presents verifies against the stored hash under Argon2id and ADR-190's
    memory budget (`pkg/auth/password_hasher.go:223`), the slow hash ADR-156 allows — a budget it
    does not get answering 503 `password_hashing_busy`, as `authError` maps it
    (`pkg/server/auth_views.go:286-288`), which the client retries under the same id —, a proof its
    route throttles as it throttles the act, under the sign-in's bucket for the forced rotation and
    the email reset's confirm (`pkg/server/auth_routes.go:30`, `:41`, `:46`) and the account's for
    an in-session change (`:77`, `:86`), and `idempotency_key_mismatch` otherwise, so a client
    whose form drew another password under the same id, after an answer lost or not durable, is
    never told done for a password never set (W2803); an act whose password the server drew — the
    administrator's reset, its temporary password — binds none, its retry answering on the record
    alone (W2402, W2604); and a retry answered done opens no session, its client signing in on the
    password it set. An act that writes a factor or a passkey binds its pending enrolment's id, no
    secret, its seed and its code left out. It makes the act again only when the id is on neither,
    the act undone by a failover or never committed, or past its day, the TTL index having removed
    its record: a retry later than a day makes the act again. A retry whose id an attempt still in
    flight is committing meets that record's key, a write conflict or a duplicate key, and starts
    again from its reads, answering what the record then says. A request that carries no
    `Idempotency-Key` — every client until the slice that ships its side: the CLI and the desktop
    from slice 1, the Studio from slice 2, an API client that sends none — runs under an id the
    server draws and names in every answer (`act_id`): such a client may retry an answered
    `credential_not_durable` by presenting that id, but its retry of an act whose answer it lost is
    a new act, the retry safety it forgoes until it sends its key. A request the standing helper
    commits in several transactions — the global memory space's import, one document at a time —
    writes one id per document, derived from the request's id and the document's index. A read of
    the account on the primary shows what the primary holds, durable or not, and decides no retry:
    an act a retry answered done on such a read would be undone by the failover that follows
    (W2402). An answer that is not done shows nothing only the first answer may show — the
    administrator's reset's temporary password, the first enrolment's recovery codes, a token's
    plaintext, and, for a write the standing helper makes (§3), an inbound webhook's token
    (`pkg/server/webhooks_routes.go:48`, `:52`) and a config share's
    (`config_shares_routes.go:273`) —, and each is issued again without it: the administrator
    resets again, its own `platform` step-up its only proof; the owner regenerates its codes by an
    `account_security` step-up on the factor it enrolled, which its authenticator holds; the owner
    mints another token and revokes the one whose plaintext it never saw; the team's admin rotates
    that webhook, or revokes that share and makes another. The standing helper commits as an act
    does — its own transaction under `ITERION_CREDENTIAL_ACT_TIMEOUT`, write concern `majority`,
    its own retry loop, its id —, and every route that calls it maps `ErrCredentialConflict` and
    `ErrCredentialNotDurable` as `authError` does. A write that only removes access — a raise
    outside an act, a token's revocation or disabling, a member's removal or demotion, an
    invitation's withdrawal — commits with write concern `majority` within the bound as well, never
    the implicit `w: 1` of a set with an arbiter, writes the row it ends first — the account's for
    a raise, the token's for a token's revocation or disabling — and starts again on a write
    conflict while its bound lasts, as a raise does (*Raises*), which the PSA harness proves under
    a loop of that token's requests, and writes its own id: a commit whose outcome it does not know
    reads that id back as an act's retry does, with read concern `majority` first: found there, it
    answers done; found on the primary alone, it answers applied on the primary and not yet durable
    (`durable: false`, which the CLI prints and exits non-zero on) — every read *Reads* pins there
    enforces it at once —, logs it at error, naming its account, its kind, its target and its time,
    outside the database, which a failover keeps, and counts it by kind in a metric
    (`iterion_access_removals_not_durable_total`), no label naming an account; not found, it
    answers `credential_not_durable`, its retry the removal again. Nothing holds such a removal
    outside the database: a failover to the member that lacks it rolls it back, and until the
    operator, restoring the set, makes every logged one again (`docs/cloud-admin-guide.md`), a
    session or a token it ended acts again and what it does there may be durable, the residual
    *Consequences* names (arbitration 11; W2403, W2603, W2801). A Studio prompt cannot stand in for
    that replay, the owner whose sign-out everywhere ended its own session having no session left
    to be asked in. The memory store runs each transaction under one lock that every one of its
    stores takes, its writes staged until the commit, so a lost compare-and-set or an error
    discards them: a lock isolates, it undoes no write an earlier step of the act already applied.
    No file twin holds these records: the identity, session, token and MFA stores have a Mongo and
    a memory implementation only.
  - *Reads.* Every read that decides a sign-in, a request or an act is on the primary, as the
    session store reads (`pkg/auth/refresh.go:838`): CheckStanding's and `identityFromPAT`'s — the
    marking and its designation, the status, the floors, the generation and the token's own row
    (`pats.GetByTokenHash`, `pkg/server/pat_routes.go:727`) —, the gate's at a sign-in and at Use —
    the password, the factors, recovery codes and passkeys, the links and what protects the account
    —, and an SSO sign-in's read of its link again (`stillLinked`, ADR-190 (#4336)). The identity,
    token and MFA stores pin these reads there whatever the URI's read preference, through which
    the identity and token stores read today (`cmd/iterion/server.go:1383`, `:1234`) and which the
    store only warns about (`pkg/store/mongo/read_preference.go:16`): a secondary that lags would
    serve a request the account, its token or its link as they were before a commit, and a sign-in
    whose generation the primary answered after an enrolment's raise, and whose factors a lagging
    secondary answered without that enrolment, would open, unchallenged, a session the raise does
    not end (W2003, W2207).
  - *Slice P's code.* Slice 1 folds `GrantUnderRevocation`, and the `grantUnder` it runs, into the
    reconcile's transaction, `EndSessionsAndWhatTheyMinted` and the reuse revocation into the
    transaction of a raise outside an act, each with what it ends today — the first `endMinted`'s
    links, tokens and pending invitations a session created, the second its lineage's links
    (*Contents*) —, and `UnlinkExternal` into an act's, the claim taken beside the version until
    `mfa-records-armed`'s apply record is read (*The claim*). It writes slice P's
    grant-revocation-pending mark no more — the id of the grant that set it, which every write
    changes by compare-and-set on the value it read (`IfGrantRevocationPending`, refused with
    `ErrGrantRevocationMarkChanged`) — and clears it in the reconcile's transaction by the same
    compare-and-set: a boot that finds it set — a slice-P boot that died between its write and its
    end after — ends again, in one transaction that clears it, what a writing reconcile ends — the
    sessions with the raise and the SSO link floor, the links, the tokens, the pending invitations
    a session created —, whether or not it writes a credential: it is no aligned restart that
    writes nothing, and it judges the password as any boot does, so one that finds the declared
    password aligned removes no factor (W2205).

  A binary from before slice 1 knows neither the credential version nor the marking: before the
  step's claim it takes the credential-change claim slice 1's pods take beside the version where it
  takes one at all (*The claim*), and after the step's claim it serialises with nothing, only in
  the boot race and through the hatch, whose cost the Consequences state. With no password
  declared, the operator's recovery of the declared administrator is the offline reset (`iterion
  admin mfa reset --email`); any account's own way back is an email reset, after which an account a
  marking or a flagged link protects enrols only through an administrator's reset (§4,
  `docs/cloud-admin-guide.md`). A thief holding the password of an unenrolled account could enrol
  before any act as well: the unprotected account's baseline, which one transaction leaves as it
  is.
- **Challenges** have a store of their own, not the generic ticket store:
  - the ticket is kept as a digest;
  - state, attempts counted atomically, expiry, single consumption;
  - invalidation per account and per account generation;
  - binding to the use, the primary proof and the scope;
  - a re-evaluation when it is consumed.
- **Erasure.** In one act verify standing and last ownership serially, mark, revoke and remove MFA state.
  Refuse later writes. Resume ADR-159 cleanup and its second scrub on retry. Only then complete erasure,
  removing the target's act history including this act while keeping the pseudonymous audit result.

### 9. Activation is not delivery

- **Dormant until armed, slice by slice.** The code ships dormant. Each slice that adds enforcement
  registers its own explicit-only `pkg/migrate` step with its own capability, and arming one never
  arms a later one; the arm steps of slices 3 and 4 are data-free, and `mfa-records-armed` is not,
  its census keying on the ids of the accounts created before its recorded cutoff:
  - `mfa-records-armed` (capability `mfa-records-v1`), registered with slice 1, arms the records:
    its claim raises the boot floor, and its apply runs slice 1's migration eagerly over every
    account (§2, Rule 4), and a pod that arms from it, by a committed read or a fallback one, marks
    the account at the declared address holding no factor, code or passkey protected until it
    enrols, and enforces the step once that marking has committed (§8). Until a pod reads its apply
    record, slice-1 code and every later slice refuse every act that creates a source of protection
    (§2, Rule 3): an enrolment, a recovery-code issue, and turning a provider's `idp_satisfies_mfa`
    on; the offline reset, a CLI, works as today's reset does until the ledger records the step's
    apply, or `--assume-applied` takes it past a ledger that cannot be read (§8). Its census counts
    the accounts created before its cutoff — its time, read on the store's clock that stamps the
    claim, less the clock-skew bound —, by their `created_at`, which their writer's clock stamps
    (`pkg/auth/oidc_service.go:174`), fingerprints the ids of those accounts alone, and records
    that cutoff in its census record. Slice P ships the same rule for its sealing step through the
    `AsOfCensus` seam, which `mfa-records-armed` implements: the runner hands the recorded cutoff,
    never a new one, to the step's live census and to its Apply (`CensusAsOf`, `ApplyAsOf`,
    `pkg/migrate/migrate.go:202-205`, ADR-190 (#4336)), where a plain `Step`'s live census is
    handed nothing and its Apply the fingerprint alone (`Census(ctx, src)`,
    `ApplyCensused(…, fingerprint)`, `:73`, `:115`). `--apply`'s live census, Apply and every
    `--resume` count and fingerprint against that recorded cutoff, so no gap opens between the
    census and the apply, at the runner's fingerprint check (`ErrSnapshotMoved`,
    `pkg/migrate/runner.go:370`), which comes before its count check, as at the count's: an account
    a writer registers after the census, its clock within the bound, falls after the cutoff, so
    neither a registration nor slice-1 code's lazy migration moves the count, and the refusal of a
    live count that differs from the census's, which the runner and Apply make before any write
    (`CountMismatchError`, `pkg/migrate/migrate.go:316`), never keeps an apply or a `--resume`
    refusing under steady sign-ups. The cutoff bounds the count and the fingerprint only: its apply
    migrates by compare-and-set every record with no anchor field, whatever its account's age, and
    its verify counts every account still holding such a record, so an account an older binary
    registers after the cutoff, in the boot race or through the hatch, is migrated too, and read
    conservatively until then (§2, Rule 4); and since its census never reaches zero, a census after
    the apply sets the step censused again, every account it counts to change, and a re-apply
    migrates nothing and moves neither the claim nor the floor. The claim is the `At` of the step's
    first `apply-start` event in its ledger entry's `History`, which a later census or apply never
    moves and the ledger's cap on the failed applies it lists (`HistoryFailuresKept`, 64) never
    drops, a test pinning both; the swap that records that event stamps its `At` with the store's
    clock — a Mongo pipeline update with `$$NOW`, the FS twin's host clock — and the runner keeps
    the stored entry — `Entry.Apply` is the last apply (`pkg/migrate/ledger.go:68`) —; a row its
    writer's clock stamped counts as written after the claim unless it precedes the claim by more
    than the clock-skew bound, five minutes; a re-apply treats a field-less row written after the
    claim as a pre-slice-1 write: a password `mail`, a session restricted, a token refused. A
    deployment-level provider's flag protects no account until then, so no account is protected
    while a binary from before slice 1 may still write, but in the boot race and through the hatch
    (below), whose writes the binding reads conservatively (§2, Rule 4). The administrator's reset
    of an account that does not hold the platform role works as today: it protects nothing and
    disables no token (§8);
  - `mfa-enforcement-armed` (capability `mfa-v1`), registered with slice 3, arms the
    requirements: deadlines are set from then on (§4), requirements bind, and sessions and
    tokens are restricted or refused for them;
  - `mfa-step-up-armed` (capability `mfa-step-up-v1`), registered with slice 4, arms the step-up
    categories — their kinds of proof, minimum levels and maximum ages, the compiled defaults
    included — the token refusals §7 states, and, from slice 6, which ships it,
    `idp_satisfies_mfa`, which makes no proof multi-factor before it.

  - one step per later slice that adds a protection source, a factor kind or a primary kind —
    `mfa-idp-trust-armed` (capability `mfa-idp-trust-v1`) for slice 6, turning a flag on,
    reopening a provider's signature class and the platform's allowance of email OTP;
    `mfa-webauthn-armed` (`mfa-webauthn-v1`) for slice 7; `mfa-passkey-armed` (`mfa-passkey-v1`)
    for slice 8 —, each after `mfa-step-up-armed`, under the same fleet check and with the floor at
    its claim: until a pod reads its apply record, the new act is refused, and a binary reads a
    factor or a credential of a kind it does not know as enrolled, never held, never absent, and a
    primary of a kind it does not know counts at the account level for untainted proofs only.

  Before its step, each of these asks nothing more than the code does today, so no automation
  breaks before the operator arms it, but for what slice 1 runs from its deployment, armed or not —
  every credential act, raise and standing-helper write committing with write concern `majority`,
  so an arbiter set missing its secondary answers `credential_not_durable` where today's `w: 1`
  write succeeded (§8, *Stores*), each such write's act id — the client's `Idempotency-Key` or one
  the server draws and answers (`act_id`), an id reused for another act answering 422
  `idempotency_key_mismatch` —, the standing helper's writes of its actor's row and its token's
  row, so two gated writes of one account or of one token, and a gated write and an act of one
  account, serialise, the later starting again and answering `credential_change_busy` once its
  bound has passed, each route's declared body bound and `ITERION_REQUEST_BODY_TIMEOUT` (§3, *The
  body first*) —, and except a pod that, from slice 3 on, cannot read the ledger, granting the
  platform role and the administrator's acts on an account that holds it (§3) — from slice 1 until
  `mfa-records-armed`, a Google- or GitHub-only super-admin, its proofs meeting no maximum age —
  Google's until #4347, GitHub's for good —, makes none of them, its ways out being an email reset,
  the offline reset and the bootstrap administrator (§8) —, and what the account chooses, which
  holds from the slice that ships it, armed or not, as the provenance rules record every anchor
  from the start:
  - a held factor is asked, and an account that is enrolled or has a passwordless passkey and
    holds no held factor is restricted, its tokens refused (§2, Rule 11);
  - the acts that ask their category armed or not (§3) ask it with the compiled maximum age, and a
    personal access token makes none of them;
  - an act that met no step-up is an act no proof authorized (§2, Rule 3), and a link it wrote
    through slice-1 code, or a password it wrote that §3 leaves unproven, meets no step-up and
    proves no first enrolment until a sign-in proves it (§3);
  - an enrolment's proof rule sets its anchors (§4);
  - the first enrolment revokes the account's other lineages, disables the tokens minted before it
    and leaves older links unproven (§4): the owner enrols by its own choice, and these follow
    from it.

  Each step is armed by an operator gesture after a complete rollout of its slice.
- **Taken only by name, in order.** Each step is explicit-only: `Registry.Select` leaves it out of
  a `migrate epoch` run that names no step, whether that run censuses, applies or verifies. The
  operator arms a step with `iterion migrate epoch --census --step <step>`, then
  `iterion migrate epoch --apply --step <step>`. A step's checks run in its census and in the
  runner's pre-claim hook of ADR-190 (#4336), `PreApply` (`migrate.PreApplier`), after `--apply`'s
  live census and before the ledger swap: `mfa-enforcement-armed`'s refuses while
  `mfa-records-armed` records no apply, and `mfa-step-up-armed`'s while `mfa-enforcement-armed`
  records none, so the steps arm in order — records, enforcement, step-up — and each step's
  refuses, fail-closed, while the fleet registry (`pkg/queue/fleet.go`) cannot be read, lists no
  live server, or lists a live record, server or runner, whose binary's compiled capability set
  lacks the step's capability or that carries no capability field, and no sooner than twice the
  clock-skew bound after the last record lacking the capability left the registry, which the hook
  alone observes, before the claim, by watching the registry for that long before the swap, the
  census running the fleet check without that watch: each `FleetMember` record carries its binary's
  compiled capability set. The registry is read through `pkg/queue/nats/presence.go`, so
  `iterion migrate` needs the queue configuration and opens the registry read-only, as
  `natsq.Connect` creates streams and KV; without it the check refuses. A server reads the floor at
  `cmd/iterion/server.go:472` and joins the registry at `cmd/iterion/server.go:950`, ADR-181's D6
  running the floor before the presence join, so it reads the ledger again after joining. Binaries
  from before slice 1 read the floor before they join, and a record lives 60 s after its process
  stops (`pkg/queue/nats/presence.go:33`): that is the window this check leaves, so after the claim
  the registry is read again and every live record whose binary lacks the capability is reported.
  That re-read sees neither a binary that read its floor before the claim and joins after it, nor a
  record whose heartbeat lapsed: armed servers read the registry again every arm-poll period and
  report, at error, any live record that lacks an armed step's capability, and a process whose
  record lapsed while it served is read as the hatch is, its writes read conservatively
  (§2, Rule 4). A sovereign runner pool whose image lacks the capability blocks the claim until its
  operator updates the pool image. This holds for the arm steps and for `mfa-records-armed`. A
  refusal there leaves the step censused, records no apply and arms nothing, and
  `iterion migrate epoch --resume --step <step>` keeps an interrupted apply `applying` until its
  check passes, `--verify` naming the step too; Apply itself refuses nothing but a live count that
  differs from the census's, before any write. A `--resume` of a claim a majority acknowledged runs
  the fleet check once, without the skew watch: the watch guards the claim's stamp, which no resume
  moves; a resume of a claim no majority acknowledged watches as the apply does. A step is
  registered only in the slice that ships what it arms together with what recovers from it, so no
  binary arms what it cannot recover from. The sealing step's `PreApply`,
  `iterion migrate password-hashes --apply` and its report refuse while the ledger records an entry
  of a step their binary does not know, or while a live server's `secrets_key_checks` record names
  a capability their binary lacks (`passwordseal.Compat.check`, `ErrStoreMovedPast`,
  `pkg/auth/passwordseal/passwordseal.go:83-116`, which `PreApply` and `Reseal` call at `:171` and
  `:425`; `Runner.Unknown`, `pkg/migrate/runner.go:205`, only reports such entries, in
  `iterion migrate epoch`): ADR-190 (#4336) ships both refusals, so they hold through slice 1's
  dormant window, when the ledger records no step of this record yet.
- **How serving pods observe it: one seam.** Every explicit-only arm step is observed through the
  one ledger poller the password-hash sealing of ADR-190 (#4336) introduces
  (`startPasswordSealingArming` in `cmd/iterion`, its period `auth.password_hash.arm_poll`),
  generalized to every such step instead of doubled. A pod reads, at boot and at each period, the
  ledger entries a majority acknowledged (`CommittedEntry`, ADR-190 (#4336)), and enforces each
  slice from the first such read that finds its step's apply record, which a later census never
  reverts; the boot floor reads the local entry and refuses early, and its read neither arms a pod
  nor makes it known. A read that falls back to the primary's own entry (ADR-190 (#4336), local)
  arms a step only on a claim a majority acknowledged — the claim's acknowledgement
  (`Apply.ClaimAcknowledgedAt`, which `Runner.acknowledgeClaim` records right after the claim's
  swap), a finished apply (`Apply.FinishedAt`), or an `apply-done` event the entry's history keeps
  across a re-census and a re-claim, ADR-190 (#4336)'s `claimHeldByAMajority`
  (`cmd/iterion/migrate_floor.go`) —, never on a bare claim, and makes no pod known. A read that
  fails changes nothing and is logged: an armed pod stays armed. The seam reports as unknown a pod
  that has made no such read since its boot, or whose last successful read is older than three
  arm-poll periods, and each consumer decides what that means: the password-hash sealing serves
  unarmed, which is safe for it; from slice 3 on, second-factor enforcement serves no authenticated
  request while the pod is unknown, armed or not, since it cannot tell, whatever
  `--skip-migration-floor` says. A pod is unknown until its first committed read, booted with the
  hatch or not, and again after three failed periods. The cost is small: in cloud mode the ledger
  is a collection of the Mongo database every authenticated request already reads (`CheckStanding`
  reads the account and the session there, and the server reads the ledger on `st.DB()` at
  `cmd/iterion/server.go:472`), so a pod that cannot read the ledger for three periods has usually
  lost authenticated service anyway; a failure confined to that collection is where unknown costs
  service the pod could still give, and so is a replica set that answers without a majority: the
  primary's own entry may still arm a step, but makes no pod known, so every pod stops
  authenticated service after three periods. Slice 1 already polls for its own step; ADR-190
  (#4336) ships the unknown report and keeps polling once armed (`SealingUnknown`,
  `watchPasswordSealing`, `migrate_floor.go`): slice 1 generalizes both to every step, and slice
  3's enforcement reads the report. A binary that `--skip-migration-floor` booted past the floor,
  though, serves dormant for every step it does not know: the hatch logs each such override at
  boot, and that dormancy is its cost. Arming is one-way: `iterion migrate epoch --abort`, which
  takes ADR-181's exact-births step back to absent, refuses every step this record registers,
  `mfa-records-armed` included. The fleet converges within one period, within three when reads
  fail.
- **The floor.** From the moment a run claims a step (its apply record, the ledger's `applying`),
  not once it is applied, every binary from v7.48.0 on refuses to boot when it does not know the
  step or lacks its capability (the boot floor), unless its process starts with
  `--skip-migration-floor`, which logs each refusal it overrides. Pods arm from that apply record
  once a majority acknowledged it. A binary older than v7.48.0 has no floor: rolling back past
  arming is unsupported, not prevented.
- **The recovery tools ship with the first factor.** The administrator's factor reset and `iterion
  admin mfa reset` ship with slice 1, beside TOTP and recovery codes, so a factor enrolled
  voluntarily once `mfa-records-armed` is read, before any other arming, then lost with its codes,
  has a way back. The compiled platform default for super-admins (required, seven days of grace)
  ships with slice 3, whose step arms it; earlier slices ship the default `optional` with
  `every_login`. A grace period does not replace that release dependency.

## Options considered

- **A gate in `Login` only.** Rejected: six session-opening paths and three token re-signing
  paths bypass it.
- **Raising the assurance in place on a step-up.** Rejected for two reasons:
  - it races the refresh rotation, which builds the successor from a snapshot;
  - it raises every stolen copy of the lineage's bearer with it.
- **"Nearest level wins"** (the run policy's rule). Rejected by the operator: a team admin
  could switch off the org's requirement.
- **Accepting ES256 and EdDSA passkeys, as a second factor or passwordless.** Rejected by the
  operator after the advisory. For now WebAuthn serves only ES384, ES512, RSA ≥ 3072 and, with
  Go 1.27, ML-DSA authenticators; TOTP is the main factor.
- **A rule per recovery path**: an org origin for SSO-only factors, a `recovery_pending`
  exception, an exception for the administrator's reset. Rejected: each review round found new
  high findings where two such rules met. The provenance model (§2) makes them consequences of
  its rules, and a new credential type or identity provider joins by naming its anchors, its
  writers and its removers.
- **Re-anchoring by replacement**: a credential proven beside a factor the scope trusted took
  that factor's anchors. Rejected: it added anchors as readily as it removed them (an email OTP
  turned the account's own password into a mailbox credential, a factor enrolled through an
  org's provider confined the password to that org), and a link could shed its own provider.
- **Anchoring deployment-level providers, and tying an org's trust in its provider to
  `idp_satisfies_mfa`.** Rejected: the operator chose those providers as it chose the
  administration; anchored, every Google- or GitHub-only account had factors that counted
  nowhere, and an SSO-only account counted in its own org only once the flag was set, by a
  step-up it could not prove.
- **Restricting every session whose primary proof does not count.** Rejected: it restricted SSO
  sign-ins to an org whose provider is not flagged, Google sign-ins in any org, and the email
  reset of an unenrolled account. Signing in and counting are separate (§2, Rule 2).
- **Ending protection with whatever takes its source away.** Rejected: an org's provider, or an
  owner signing in through one, could unlink, un-flag, re-point or delete what protected an
  account, one source after another, and then let the mailbox reset it untainted.
- **Leaving a mailed password out of the account level.** Rejected: the account level would then
  trust what every other primary carries, so a mailbox and an org's provider together could skip
  the account's own held factor.
- **Letting a later untainted step-up end what a removal no proof authorized left at the account
  level**, as it ends a protection kept so. Rejected: a held factor's proof alone is untainted,
  so the owner's next routine step-up would give back to an org's provider the account level
  the removal had kept from it.
- **Taking, for enrolment, the strongest field of every org of the account.** Rejected: two orgs
  whose methods or classes are disjoint left a member of both nothing it could enrol.
- **An open list of `amr` values, or one set of required ones.** Rejected: Entra ID's `otp` is an
  email or text code and its push asserts `rsa` and `ngcmfa`, a value a provider adds later would
  count unseen, and a single conjunctive set cannot admit Windows Hello (`hwk`) and a FIDO2 key
  (`fido`) alike.
- **One allow-list for every issuer.** Rejected: `swk` is a passkey at Google, passwordless phone
  sign-in at Entra ID and a push at Okta (Okta Verify), and a lone `hwk` or `pop` says nothing of
  user verification where the family does not document it.
- **A deadline per requirement, keyed by setting level, minimum level, refused classes, algorithms
  and transports, with a rule for hops between them.** Rejected: four review rounds found high or
  medium findings in it, and it drifted from the operator's decision of a deadline frozen per user.
  One deadline per account and setting level, which remembers the strongest minimum it failed the
  account at, and one hold date per rise replace it.
- **Forbidding the hatch past `mfa-records-armed`.** Rejected: a hatch must keep working; binding
  each annotation to its record makes what an older binary writes read conservatively instead
  (§2, Rule 4).
- **A ledger poller per arming feature.** Rejected: the password-hash sealing and this record each
  polled the ledger, one arming on a claim and the other on the applied state, so two features
  armed on two facts; one seam arms every step on its committed apply record or, when the read
  falls back to the primary's own entry, on a claim a majority acknowledged, as ADR-190 (#4336)
  arms the sealing.
- **Leaving §6's widenings and the account's own-factor acts dormant until step-ups are armed.**
  Rejected: a provider's session could then flag that provider, or a stolen bearer remove a
  factor, with nothing asked, and the act would stand once armed.
- **Taking an identity provider's callback time as its authentication time.** Rejected: Google
  asserts no `auth_time` unless asked and documents no `prompt=login`, so a silent single
  sign-on redirect would pass for a fresh proof.
- **Applying step-ups and their compiled maximum ages on delivery, or arming every slice with
  one step.** Rejected: either would refuse personal access tokens on four categories before the
  operator arms the slice that ships the step-ups.
- **Forbidding enrolment on an identity-provider proof.** Rejected by the operator: an SSO-only
  account would have no way to enrol. The anchors keep such factors inside their provider's org
  instead.
- **Peppering under the JWT secret.** Rejected: the single key `k0` cannot rotate without
  voiding every recovery code.
- **A credential-change fence held across an act's several writes.** Rejected: the states between
  the writes needed a lifecycle of their own — completion by supersession, an abort that could fail
  to reach the store, a raise that spared the act's own lineage, a lease shorter than the passes it
  guarded —, and each review round found a race in it; one transaction per act removes those states
  instead of managing them (§8). Slice P's claim stays beside the version only while a slice-P
  writer may serve, for the writers that take it, and serialises nothing correctness then rests on
  beyond them.
- **The generic ticket store for challenges.** Rejected: it stores the bearer in clear as `_id`
  and has no attempt counter.

## Consequences

- **Users and operators.** Most passkeys in use today cannot be enrolled, and the Studio says why.
  TOTP carries the load until authenticators ship ML-DSA. A factor enrolled voluntarily once
  `mfa-records-armed` is read is recoverable from then on, through the administrator's factor
  reset.
- **SSO-only accounts.** Their factors count in their provider's org and at their account level
  only: such an account never meets, in another org or for the platform, a requirement there,
  though at its account level it meets one imported from them at its minimum level (§2, Rule 9). A
  super-admin's account level binds the platform's requirement too, under the platform's trust, so
  once that requirement binds, an SSO-only super-admin is restricted at every landing until it
  holds an untainted factor. It goes through an administrator's reset, or, while it is unprotected,
  through its own mailbox, which an email reset hands its account as it hands any unprotected one.
  An org whose owners all sign in through one provider asks a super-admin to change, unlink or
  delete that provider, as does an org with no admin holding a held factor or a multi-factor proof
  to turn off, re-point or delete a provider that protects another account, and one none of whose
  owners has an untainted credential and an untainted grant asks a super-admin to turn a provider's
  flag on. An org owner can no longer end its members' only protection alone: turning off,
  re-pointing or deleting the provider whose flagged links are a member's only source asks a
  super-admin, or that member enrols first. An admin the provider's admins invited, or one promoted
  from a member the org's GitHub-team gate made (the gate grants `member` at most), inherits their
  grant's anchor, and so does an admin a sign-in through a provider upgraded.
- **Requirements the platform sets.** At a team or an org, a requirement is judged under the
  trust of the level that set it, and at the account level under the account level's (§2,
  Rule 9): one the platform policy sets for an org or a team role counts untainted proofs only
  where the account holds that role, so an SSO-only account never meets it there. An operator who
  wants an org's providers to count for such a requirement sets it in that org's policy instead.
- **Mailboxes.** An email reset on an unprotected account still hands it to its mailbox, as
  today; on a protected one, the password it sets counts nowhere, signs in only beside a cleaner
  proof and stands at the account level for the one it replaced, so an org's provider gains
  nothing from it. A member who relies on the email OTP enrols another factor for account-level
  acts, where `mail` never counts.
- **Rollout.** The deployment has to finish rolling out each slice before arming its step, arms the
  slices in order, and gives up binary rollback from the moment a step is claimed: rollback below
  slices 1, 3, 4, 6, 7 and 8 ends at the claim of each slice's step, whose claim raises the boot
  floor; a step is not claimed while a live record, server or runner, lacks its capability. From
  slice 3 on, a pod that has made no committed ledger read since its boot, booted with the hatch or
  not, or any pod whose last successful read is older than three arm-poll periods, serves no
  authenticated request, armed or not, and a binary booted with `--skip-migration-floor` past a
  step it does not know serves dormant, its override logged. Until `mfa-records-armed` is claimed,
  a slice-1 act serialises with an older binary's credential write only where that binary takes the
  credential-change claim (§8, *The claim*): its sign-out everywhere, its administrator's disable,
  its reuse revocation, its token mints and its link writes — and, before slice P, its unlinks and
  its bootstrap grants — race slice 1's acts as they race each other today. Until the step of the
  slice that gates it is claimed, an older binary's category-gated write goes through no standing
  helper: a role grant, a stored credential, a flow's callback or a policy edit it makes while its
  actor signs out everywhere on a newer pod still lands, as today; W2200, W2201, W2404 and W2501
  hold for a write from the claim of the step of the slice that gates it.
- **What slice 1's migration cannot tell.**
  - It takes an account's settings link written before session lineages were recorded (#2715)
    for an auto-link, anchored `mail`: an account whose only primary credential that link is
    counts nowhere until it resets its password by email, which its unprotected state leaves
    untainted.
  - A sign-in older than the audit log's retention (ADR-157), or made before login rows were
    written (v5.5.0, 2026-11-03), names no provider, and a refresh writes none; and a login row is
    scoped to the org the session was active in and purged with it (`audit_login.go:107` to
    `:123`): a link a session opened through an org's provider wrote then, that provider's own link
    gone since, records only what the account held at the migration, and a granter's sign-ins
    beyond that reach add nothing to the grants it gave.
  - A link a session wrote before slice 1 counts at the account level for no more than the
    primaries no session wrote: an account whose only other primary is gone enrols nothing on that
    link's proof, and while it is unprotected it resets its password by email, which its mailbox
    already held, and enrols on that.
  - A team grant whose source names an SSO sign-in records every provider of its team, the one
    that wrote it or not, since the source names none.
  - The `org_sso.*` audit rows age out after 400 days (`audit.go:62`), so a GitHub-team gate run
    longer ago is read from the org's row alone.
  - An org grant whose team grant a member removal (`auth_teams.go:496`) or the GitHub
    allow-list's reconcile (`oidc_service.go:1018`) deleted, the org grant left in place, records
    only its own source and the anchors of the org's providers the account links,
    `org:<id>/github` included where the org runs the GitHub-team gate.
- **The clock-skew bound** reads as written after a step's claim a write its writer's clock stamped
  inside it, conservatively; since a step is armed no sooner than twice the bound after the last
  record lacking its capability left the registry, no binary the registry listed without the step
  wrote there, and a process whose record lapsed while it served is read as the hatch is (§9).
- **Binaries that do not know an annotation.** Slice 1's rollout, a rollback before a claim, the
  hatch, the boot race and a later slice against earlier binaries all let a binary that does not
  know an annotation write the record it annotates. The binding of §2's Rule 4 turns each into the
  conservative reading of that kind of record: a mailed password, a grant carrying `mail`, void
  trust settings, a restricted session or a refused token, a factor never held. That reading is the
  cost: an account whose password an older binary rewrote counts it as mailed until a cleaner proof
  re-anchors it.
- **The hatch and the boot race.** A binary from before slice 1 that `--skip-migration-floor`
  booted past `mfa-records-armed`'s claim writes records its annotations do not match, read
  conservatively (§2, Rule 4): its passwords as `mail`, its sessions restricted and its tokens
  refused. It reads no marking and bumps no credential version: on its own pod a marked account's
  lineage meets no restriction, and its credential writes serialise with no slice-1 act, the cost
  of the dormancy §9 accepts. A binary from before slice 1 that read the floor before the claim and
  joined the registry after it is reported by the re-read after the claim and by the armed servers'
  periodic re-read, not refused by them (§9).
- **A replica set without a data-bearing majority.** An arbiter set (primary, secondary, arbiter)
  whose secondary is down acknowledges no majority write: every credential act answers
  `credential_not_durable` once its bound passes, its outcome unknown — a password change, a reset,
  the offline one included, an enrolment, an unlink, an administrator's role or status change, a
  token's mint, and every write the standing helper makes (§3): a secret, a webhook, a config
  share, an invitation, a member's role, an org setting, a policy edit —, and so does its retry
  until a majority holds it, while a write that only removes access still takes effect on the
  primary, which enforces it at once, answered applied and not yet durable and logged: the owner's
  sign-out everywhere and an administrator's disable still cut a thief, until a failover to the
  member that was down rolls them back (*A removal a failover rolls back*, below). Sign-ins and
  requests go on; the Studio and the CLI say the outcome is unknown and retry with the act's id,
  which answers done only once a majority holds the act, never on a read of the account (W2402).
  The operator restores the secondary, or gives the set a data-bearing majority, before anything
  else, as ADR-190 (#4336)'s ledger writes already need, then makes again every access removal the
  server logged as not durable (W2403).
- **A removal a failover rolls back.** On a replica set whose majority does not keep up — a
  primary-secondary-arbiter set whose secondary is down or lags past the act's bound, or a set
  whose majority needs a delayed voting member — an access removal — a sign-out everywhere, a
  disable, a first reuse, a session signed out, a token's revocation or disabling, a member's
  removal or demotion, an invitation's withdrawal — commits on the primary alone and answers
  applied and not yet durable (`durable: false`), logged at error with its account, kind, target
  and time and counted by kind in a metric (§8, *Stores*). A later loss of that primary that elects
  a member that has not replicated it rolls it back: until the operator's replay of every logged
  removal, a session, a token, a seat or an invitation it ended acts again, and what it does there
  may be durable, a seat it gives its holder's own account standing after the replay (W2403, W2603,
  W2801). It needs no double fault: a secondary lagging past the act's bound, or a delayed voting
  member the majority needs, and then a single loss of the primary before that member has
  replicated the removal suffice, as a member down and then the primary lost do. A data-bearing
  majority that keeps up — three data members, none of them a delayed voting member — acknowledges
  every such removal within the bound and is the production recommendation. The server warns,
  logged at boot, when the set it joins counts an arbiter (`hello`'s `arbiters`), and does not
  refuse it (philosophy #1: warn rather than reject; W3003); a delayed member it does not warn on,
  `hello` listing no hidden member and naming no delay, so the guide names that case. The operator
  chose this residual (arbitration 11) over holding each such removal outside the database, which
  would make Valkey, optional today (`cmd/iterion/server.go:818-840`, the chart's `redis.url` empty
  by default), a security-critical dependency of every deployment, and over refusing every write on
  a set without a data-bearing majority.
- **The administrator's reset.** From the slice that ships it, resetting a super-admin, whatever
  `mfa-records-armed` says, or, once that step is read, an account that holds a factor, a code or a
  passkey, is one of the acts that ask their category armed or not (§3): a full `platform` step-up,
  never through a token, so the CLI's reset is refused on such an account (§8); until the
  `super_admin` requirement binds, an unenrolled super-admin's password still meets it.
- **The bootstrap administrator.** Every reconcile that installs the declared password, grants the
  platform role or re-activates the account ends the declared administrator's sessions and links
  and revokes its tokens, which its owner mints anew, and one that rotates the declared password,
  or finds no verifier it can open, also removes its factors, recovery codes and passkeys, and
  moves the replaced password's verifier among the replaced ones, in the transaction that writes
  the password, so a rotation a crash interrupts changed nothing and the next boot rotates again,
  and the replaced password, declared again, is refused from that commit on: a leaked declared
  password, rotated, leaves its holder nothing on that account, an unrotated leak opens nothing an
  enrolled administrator holds, and a drift its operator or its mailbox caused keeps that
  administrator's factors. A disable or a role revocation of the enrolled declared administrator,
  the declared password unrotated, keeps its factors when the next boot re-activates or re-grants
  it, and a rollback to a declared password the bootstrap installed before and replaced is refused
  at the boot, logged at error. Declaring the bootstrap, under a password other than its own, at
  the address of an enrolled super-admin removes that account's factors at the first reconcile, a
  drift that finds no verifier: a deliberate operator act, comparable to an administrator's reset;
  declaring the password it already holds keeps them, the aligned boot recording its verifier. A
  key lost, retired before the re-seal tool reported nothing under it, or retired on slice P's
  report after a rollback before `mfa-records-armed`'s census, leaves the verifiers sealed under it
  unopened: the next drift reads as a rotation and removes the factors, and a rollback to a
  password only those verifiers knew is refused no more. Once `mfa-records-armed` is read, the
  account at the declared address holding none is protected until it enrols, on the declared
  password, the one a bootstrap wrote or the stored one an aligned boot verifies against it, or,
  with no password declared, on the untainted one it holds, an own removal that leaves it holding
  none marking it in that removal's transaction, so its mailbox never resets it untainted, and a
  reset of it marking it and designating its temporary password in one transaction, so no boot ever
  finds that marking without its password; before that step it is its mailbox's, as any unprotected
  account is. With no password declared, a restart recovers a pending administrator only until that
  step is read: from then the offline reset does.
- **Retiring a ring key.** A key that seals a TOTP seed, a WebAuthn or passkey credential record or
  a bootstrap verifier stays in the ring until the re-seal tool has carried them to the current
  key, and one that peppers an unconsumed recovery-code batch until its owner regenerates that
  batch, which the Studio asks for: an owner who never does keeps the old key in the ring, and the
  tool's report names it. A key retired before that voids what it still seals or peppers: such a
  factor or code is never held, and such a passkey neither counts as held nor signs in
  (§2, Rule 11); an owner who still holds a factor signs in with it, then regenerates its codes or
  enrols the voided factor again, and one whose only factor it voided takes the administrator's
  reset (§8).
- **The first enrolment and a flagged link.** A thief who links an identity it controls to an
  account otherwise unprotected enrols through that link: that is the unprotected account's
  baseline, W86's class, which the first-enrolment rule does not reach. An owner whose flagged
  provider is down enrols through the administrator's reset, and so does one whose flagged link a
  removal no proof authorized took, whose provider's flag a tainted act turned off, or whose
  provider a tainted act re-pointed or deleted or its org's purge removed, and one two or more
  flagged links protect whose providers assert no authentication time (§4); until then it links
  nothing, but the identity such a removal took. A stale bearer's flagged link on an unenrolled
  account protects it and, through the removal guard and the first-enrolment rule, shields itself
  from the owner, whose only way out is then the administrator's reset. A flag a boot, a discovery
  or an older binary's edit voided keeps its protection, and its reset path ends once the flag is
  on again over the same link.
- **Removals no proof authorized.** What a reuse revocation, an administrator's disable, the
  bootstrap reconcile, the hatch, or an unlink or a sign-out everywhere that met no step-up removed
  keeps counting at the account level (§2, Rule 6) and keeps binding at each level until that
  level's deadline (§4), so an SSO-only account such a removal narrowed may enrol only after an
  administrator's reset. A sign-out everywhere and a reuse revocation keep the oldest link of an
  account without a password every link of which they remove, whichever provider that is: an owner
  who wants a flagged provider's link gone unlinks it first.
- **The caller's new root against a reuse.** A thief who makes, from a copy of a lineage, the first
  enrolment, an in-session password change or an own removal that leaves the account holding none
  takes the new root, and the owner's client presenting that lineage's token afterwards is refused
  and ends nothing (W2005): the owner's sign-out everywhere ends that root. A reuse revocation ends
  its lineage and the links it wrote; a token that lineage minted stands until a sign-out
  everywhere or its own revocation.
- **Writes before step-ups are armed.** A link a session wrote before `mfa-step-up-armed` only
  signs in until a sign-in proves it beside another primary credential that counts at the account
  level, or beside a held factor (§3); a password a session changed then, on a proven password's
  re-proof, is proven, so an in-session password change costs nothing.
- **Automation.** Nothing changes for automation before `mfa-step-up-armed` (§9) but what slice 1
  runs from its deployment (§9): write concern `majority` on every act, raise and gated write, the
  act ids, one token's gated writes serialised on its row, a body read under its route's declared
  bound; and except that, from `mfa-records-armed` on, the declared administrator's tokens minted
  before slice 1, whose stand-in names no password, and those minted in a lineage opened through
  any other credential than its designated password, are refused once a pod's read of that step
  marks it, until its first enrolment, which disables them, its owner re-enabling each it keeps
  (§7, §8, W1803); that a token without proof stops working in scopes that require a second factor
  once requirements are armed and the grace has run out, after a warning whenever the deadline lies
  in the future, a date taken back included — none comes when the deadline falls at once: for the
  account's own act, a break, a passed hold date or a date taken back that has passed, nor for a
  token minted before slice 1 that arming refuses; that, from the slices that ship them, a token
  makes none of the acts that ask their category armed or not (§3), whatever maximum age the
  platform policy lifts, so the CLI and personal access tokens are refused on a super-admin target
  from slice 1 (§8), and a Google- or GitHub-only super-admin makes none of those acts from slice 1
  until `mfa-records-armed`, its ways out being an email reset, the offline reset and the bootstrap
  administrator; that a token whose owner is enrolled or has a passwordless passkey and holds no
  held factor is refused, armed or not (§2, Rule 11); and that an account's first enrolment
  disables the tokens minted before it, as do the administrator's and the offline reset once
  `mfa-records-armed` is read, until their owner re-enables each by a `credentials` step-up, a
  regeneration refused until then (§7), and ends a legacy token that pins none of an owner who is
  no super-admin (§7); that a bootstrap reconcile that installs the declared password, grants the
  platform role or re-activates the account revokes every token of the declared administrator,
  whose owner mints new ones (§7); and that a token whose frozen proofs an org's rise excludes is
  refused from the rise's hold date, and one whose owner's only factor a platform rise excludes,
  from that hold date, by Rule 11. Once step-ups are armed, by the compiled defaults a token
  reaches no `platform`, `sign_in_config`, `account_security` or `credentials` act and never signs
  out everywhere. Automation that writes stored credentials or changes platform state through a
  token needs the platform policy to lift that category's maximum age, which is audited, and never
  reaches the acts that ask their category armed or not.
- **Identity providers.** Most providers sign ID tokens with RS256 on a 2048-bit key, a `legacy`
  signature: with the default settings their `amr` is not usable. A provider's `legacy` or
  `classical_256` signature (RS256 on 2048 bits, ES256) makes its `amr` usable only once the
  platform policy reopens that class for that provider, with its audit row; a provider's
  configuration alone reopens nothing. The Studio labels such a provider legacy. An org that flags
  a provider names in `required_amr` sets from its issuer family's closed allow-list, where a push
  never counts (Entra ID's push asserts `rsa` and `ngcmfa`, Okta Verify's `swk`), declares the
  family of a provider whose issuer does not tell it (an Okta custom domain), and trusts that
  provider's own authenticators, P-256 passkeys included. Under the declared Okta family an Okta
  smart card with a PIN never counts, and Okta's passwordless methods never count; Google and
  GitHub always get the local factor (decision 2). Without an asserted `auth_time` — Google unless
  its setting is enabled, GitHub always — a provider's proof meets no maximum age, so its accounts
  step up with a local factor.
- **Live connections.** A step-up revokes the old lineage, so the sockets it held close
  (`StandingOfOpenSocket`) and the Studio reconnects them. Every open socket's standing tick, the
  file-event hub's and an idle run socket's included, re-evaluates the binding requirements of
  the scope it serves (§3, Use), and closes the socket when the credential it was opened with
  would be refused.
- **The code.** Every new path that opens a session, re-signs an access token, rescopes an
  identity, writes or removes a credential, or grants a role must ask the gate or name its
  anchors; the inventory test refuses one that does not.

## Slices

The umbrella [#4334](https://github.com/iterion-cloud/iterion/issues/4334) lists them, in order:
1. core, with the step `mfa-records-armed`: seam, stores, session assurance, gate, TOTP and
   recovery codes, the provenance records and their migration (§2, Rule 4), the bootstrap's
   verifier and marking (§8), every credential act as one transaction on the account's credential
   version, which credential acts alone move — read at its request's standing check for its
   caller's own account and in the route's own pass for another account, its caller's standing read
   again in the transaction, its actor's standing and role read again and its actor's row written
   on an act on another account (the reset, a status, address or role change, an erasure) and on an
   act on a provider (§3), its target's platform role and status compared from its admission to its
   commit on an act on another account, its target's row written first, the disable reading its
   target's platform role again as well, its own `StartTransaction` and `CommitTransaction` under
   the act's deadline (`ITERION_CREDENTIAL_ACT_TIMEOUT`) with write concern `majority`, its commit
   sent again while an unknown outcome and the bound last, its own retry loop, a client-drawn act
   id (`Idempotency-Key`), or one the server draws and names (`act_id`), kept a day under its
   binding's keyed digest (`iterion/act-id/v1`) and answered done only once a majority holds the
   act, the memory store's one lock with its writes staged —, the account's standing stamp, which
   every raise outside an act — a sign-out everywhere, an administrator's disable, a reuse
   revocation, a session signed out —, the platform role's writers and every status change write
   and no version check reads, a role writer of an org or a team moving its grantee's grant version
   there and touching its row instead, which a flow started there compares (W3000), each raise
   writing the account's row first and starting again on a write conflict while its bound lasts,
   which the PSA harness proves under a loop of acts and gated writes on the account, as it proves
   an act on another account under a loop of role rewrites of its target from an org admin's token
   (W2804), a repeat presentation of a retired refresh token writing nothing once it would remove
   no link, and every raise whose object has already ended — a sign-out of a lineage that no longer
   stands, a revocation of a revoked token, a disabling of a disabled or revoked one, a disable of
   a disabled account, a disabled token's revocation revoking it — writing nothing, every access
   removal writing the row it ends first and answered applied and not yet durable, logged and
   counted, when no majority acknowledges it, the server's warning on a set that counts an arbiter,
   a super-admin route that ends another account's sessions under the platform step-up
   (`POST /api/admin/users/{id}/sessions/revoke-all`), the replay's tool, the act history's
   collection (`credential_acts`), keyed by the id across accounts, with its entries in the org
   purge's classification (`notPurged`, `pkg/cloud/orgsweep/sweep.go:166`, which
   `purge_completeness_test.go` holds), the ER pages (`internal/docsguard`) and the erasure's
   witnesses (ADR-159), the `secrets` key ring's HKDF-SHA-384 derivation by key id and label
   (`KeyRingSealer.DeriveKey(kid, label)`), which the recovery codes' pepper and the act id's
   digest share, the caller's new session root taking its lineage's links, `ErrCredentialConflict`
   under the code `credential_change_busy` and `ErrCredentialNotDurable` with its unknown outcome,
   every unlink on the version, the personal access token's mint, regeneration and re-enabling
   reading their caller's standing again and recording the floors they read, the bearer verified
   before the body is read and the body read before the standing check under its route's declared
   bound (`ITERION_REQUEST_BODY_TIMEOUT`), the standing helper — a personal access token judged by
   its row and the floors, its actor's row and a token's row written last by an increment of a
   counter of their own (`touch`), the token's `last_used_at` through the use ledger's throttle —
   and its inventory test, with its class of public routes, live from the deployment, armed or not,
   at every write slice 1 gates — its credential acts, an address change's confirmation, every
   platform-admin route and super-admin branch that changes state, the global memory space's
   import, a signed-in account's acceptance of an invitation —, which each later slice that
   attaches a category extends to that category's writes in the same slice (3: policy edits and
   exemptions; 4: members, stored credentials and their flows' callbacks, doors, org settings, and
   every `sign_in_config` write that takes no source and widens nothing — a provider's
   configuration, an org's verified domains, its auto-link and its GitHub-team gate; 6: §6's
   widenings) (§3), the credential-change claim taken beside the version until
   `mfa-records-armed`'s apply record is read, and slice P's grant-revocation-pending mark honoured
   and retired (§8), CheckStanding on a personal access token's request and every standing and gate
   read on the primary (§4, §8), the administrator's factor reset and `iterion admin mfa reset`,
   the step-ups slice 1's acts ask armed or not — the account's acts on its own factors, that reset
   and the platform role's acts (§3) —, the store-clock stamp of a step's first `apply-start`, each
   `FleetMember` record's capability set and the pre-claim check with its clock-skew watch, CLI and
   desktop;
2. Studio;
3. policy, with the step `mfa-enforcement-armed`: deadlines and hold dates, the platform policy's
   guards, the step-ups a relaxing edit and an exemption ask armed or not (§3), the compiled
   `super_admin` default, enforcement's reading of the seam's unknown report (§9), and `iterion
   admin mfa policy`;
4. step-up, with the step `mfa-step-up-armed`: the categories the routes that are plain
   `requireAuth` today gain (§3) — members, BYOK keys, secrets, OAuth subscriptions, forge
   connections, org settings, `requireSuperAdmin` —, each of their writes through the standing
   helper from this slice on, armed or not, a flow's public callback as the lineage or the token,
   the standing stamp — a token's flow, its owner's status and platform role — and the grant
   version its state records included;
5. adaptive signals;
6. email OTP and identity-provider trust, with the step `mfa-idp-trust-armed`, and the step-ups
   §6's widenings ask armed or not (§3);
7. WebAuthn, with the step `mfa-webauthn-armed`, after `mfa-step-up-armed`, and the step-ups its
   factor acts ask armed or not (§3);
8. passwordless passkeys, with the step `mfa-passkey-armed`, after `mfa-step-up-armed`, and the
   same for passkeys.

Slices 1, 3, 4, 6, 7 and 8 depend on the password-hash hardening (#4336), which ships the ledger
poller and the runner's pre-claim hook (`PreApply`) their steps use (§9); slices 2 and 5 depend on
it only through slice 1, whose step arms first; and slices 6, 7 and 8 depend on slice 4 too, since
their steps follow `mfa-step-up-armed`.

## Witnesses

- **Bypass matrix.** For every path that opens, renews or rescopes a session, an account whose
  scope requires the second factor obtains no full session without one. Each row distinguishes
  no credential, a restricted session and a full session. Removing the gate from one path
  reddens that row.
- **Concurrency on a shared store**, with two service instances:
  - TOTP: the same step presented twice, and adjacent steps out of order;
  - recovery codes: consumed against a regeneration;
  - challenges: verified twice;
  - an erasure against a `FinishEnroll`;
  - a re-anchoring against the writer that replaces the same credential;
  - two acts that each take one of an account's two sources of protection, for each pair of a
    flag-off, a re-point in one request or two, a deletion, and the account's own removal of a
    source;
  - an administrator's reset against an enrolment.
- **WebAuthn refusal.** The backend refuses an ES256, EdDSA or RSA-2048 credential key built by
  hand, whatever key signed its attestation. This test is separate from the Studio's
  incompatibility message.
- **Real authentication in Playwright.** A dedicated project runs against the full
  authentication stack, and its first check is that an anonymous request is refused.
- **Provenance scenarios.** Slice 1 turns this table into `pkg/auth/mfa/provenance_test.go`. An
  executable model of §2 to §9 holds every row (`internal/adr191model/model.py`, frozen;
  `go test ./internal/adr191model/` checks this table and the reversal table against its committed
  run, and `task adr:191:model:check` runs it again; slices 1 to 8 turn its rows into Go tests and
  retire it). The world: org X has two Entra ID providers, `p` (flagged, its `required_amr` naming
  `fido`, which its tokens assert, an `interim` signature) and `q`, and requires `aal2`; org Y
  requires `aal2` and has no provider; org L requires nothing; Google (issuer
  `https://accounts.google.com`) and GitHub are deployment-level and assert no `auth_time`, and
  Google signs `legacy`; super-admins are required; an account owns the orgs it is built in; an
  account a row builds with its credentials holds no recovery code unless the row names one, its
  codes all consumed, and an enrolment issues the first batch; every arm step is applied, and an
  account failing a level is past its deadline there, unless a row says otherwise. Rows W72 to W75,
  W95, W118, W132, W133, W154, W163, W179, W181, W183, W209, W210, W221, W245, W247, the first part
  of W182 and of W212, and the second and third parts of W223 read §4's deadlines and hold dates on
  a timeline in days, with a seven-day grace.

| # | Situation | Expected |
|---|---|---|
| W01 | Password and email OTP, twice, in an org where the platform allows the OTP at `aal1`; then the account level | full twice, the password untainted; restricted at the account level |
| W02 | Super-admin: own password and a factor anchored `org:X/p`, signing in to org X; then a platform action | full, the factor re-anchored untainted, the password unchanged; full |
| W03 | Google-only super-admin in org Y, Google's `auth_time` setting off: its first sign-in; enrolment inside that session; then org Y and the platform | restricted; met, link and factor untainted; full, full |
| W04 | SSO-only through `q`, org X | factor anchored `org:X/q`; link and factor full; the link alone challenged |
| W05 | Mailbox attacker resets an SSO-only account through flagged `p` | password `mail`, `recovery_pending`, account-level trust still `org:X/p`; challenged in org X, in org L and at the account level; enrolment refused |
| W06 | The same through `q`, no factor | password untainted; it enrols and is full in org X |
| W07 | Super-admin with password, own factor and a link to `p`: link and factor in org X; the link alone for a platform action; password and factor for it | challenged, the link keeps `org:X/p`; challenged; full |
| W08 | Email reset before any enrolment, then enrolment, super-admin in org Y | password untainted; full in org Y and for the platform |
| W09 | SSO-only through `p`; the same as a super-admin, then an administrator's reset and a factor on the rotated password, the reset path the first-enrolment rule leaves open | full in org X; restricted; full |
| W10 | Flag on `p` without `required_amr`, the link alone | restricted |
| W11 | `p` signs with a `legacy` key; the class reopened for `p`; then `p` re-pointed to another issuer | restricted; full; the flag off, `required_amr` and the reopen void, restricted |
| W12 | Email reset on an enrolled account; the password alone; password and held factor | password `mail`, `recovery_pending`; challenged; full, the password re-anchored, `recovery_pending` ended |
| W13 | Registration by an emailed invitation, then enrolment, super-admin | password untainted; full for the platform |
| W14 | Administrator's reset after a mailed reset, rotation, enrolment; another account mailed-reset between its admin reset and its enrolment | factors removed, `recovery_pending` ended, still protected, rotated password untainted, enrolment met, full; the second password `mail`, its enrolment refused, its sign-in restricted |
| W15 | Google auto-linked onto an enrolled account | link `mail`; the link alone challenged; with the held factor full, re-anchored untainted |
| W16 | `q` auto-linked onto an enrolled account, then signed in with the held factor | `mail` and `org:X/q`; full, `mail` removed, `org:X/q` kept |
| W17 | Batch issued untainted, then a mailed reset, password and a code | batch untainted; full, `recovery_pending` ended |
| W18 | SSO-only through `q`, batch issued through `q`, then a mailed reset, password and a code | batch `org:X/q`; challenged, the password keeps `mail`, `recovery_pending` stays |
| W19 | Mailed password beside an email OTP (passkey-protected account); beside the only factor, of a class withdrawn as broken | challenged; restricted; the password keeps `mail` in both |
| W20 | A factor anchored `org:X/p` and `org:X/q` proven with one proof anchored `org:X/p` and one `org:X/q`, in both orders; with `org:X/p` and an untainted proof | unchanged in both orders; untainted |
| W21 | A re-anchoring planned, the password then replaced by a mailed reset, the plan applied | the new password keeps `mail` |
| W22 | Tokens pinned to org X: minted without a second factor; with one; asked for the four categories with a maximum age; for `members` | refused; allowed; refused each; allowed |
| W23 | SSO-only through `q` in orgs X and Y: a token pinned to X; a mint pinned to Y. A super-admin with password and SHA-1 TOTP, org Y refusing SHA-1: its unpinned token, default team in org L, then in org Y | allowed; refused; minted, allowed, then refused |
| W24 | SSO-only owner through `p` changes `p`, changes `q`, flags `q`; an owner with password and factor changes, then flags, `p` | refused; allowed; refused; allowed, allowed |
| W25 | Google-only super-admin, enrolled in its first session, changes Google; a password super-admin does | refused; allowed |
| W26 | SSO-only through `p` after a mailed reset, signing in through `p` at the account level | full; an `account_security` step-up met; the mailed password counts nowhere |
| W27 | Links to Google and `q`, no factor, org X requiring nothing: sign-in through `q` landing on team TX; enrolment through `q`; unlinking Google through `q` | full; refused; refused |
| W28 | Bootstrap reconcile installing the same declared password after a mailed reset, a drift the verifier an aligned boot recorded verifies; then an aligned restart | password untainted, `recovery_pending` ended, the factor kept and the account protected by it; nothing written |
| W29 | Status-only change to `pending_password_change` after a mailed reset, then the rotation | anchors unchanged; the rotated password keeps `mail`, `recovery_pending` stays |
| W30 | Voluntary factor in org L: password alone; with the factor; `on_risk` without, then with, a signal; `on_risk` through `q` | challenged; full; full; challenged; challenged |
| W31 | SSO-only through `q` in org L; a `credentials` step-up there | full; met |
| W32 | SSO-only through `q`, member of orgs Y and X | restricted in org Y; full at the account level and in org X |
| W33 | Password, factor and a link to `p`: the link alone; link and factor; an SSO-only account through `p` with a factor, the link alone | challenged; full; full |
| W34 | Org Y's requirement before its deadline, the password alone | full |
| W35 | Lineage opened in org L; another lineage moves the default team to org Y; refresh | full; restricted |
| W36 | Google and email OTP beside a mailed password, in org Y at `aal1`; the same without it; password and email OTP for a super-admin's platform action | not met; met; restricted |
| W37 | Password and recovery codes only, org X; enrolment proven by a code; password and the new factor | restricted; met; full |
| W38 | SHA-1 TOTP withdrawn, not named broken, inside the withdrawal's hold: password alone; password and it; enrolment proven by it. After its hold date: another account's password and it, and its enrolment | challenged; full; met, the replacement untainted; restricted, refused |
| W39 | The platform requires `aal2` of an org role, org X requires nothing: SSO-only through `q` with its factor in org X; at the account level; the same requirement set by org X instead | restricted; full; full |
| W40 | SSO-only through flagged `p`, mailed reset: `p` alone at the account level; unlinking `p` through `p`; a second mailed reset, then the account level and `p` alone there; enrolment on it; org Y through it; a super-admin in the same chain once its requirement binds | full; refused, still protected; `mail`, still `org:X/p`, full; refused; challenged; challenged |
| W41 | Google linked in `p`'s session; unlinking `p` through that Google link; a mailed reset | link anchored `org:X/p`; refused; `mail` |
| W42 | `p`'s flag turned off by an owner signing in through `q`, then a mailed reset of an account `p` alone protected; the same flag turned off by a super-admin's untainted proofs | allowed, still protected, `mail`; allowed, protection ended, the reset untainted |
| W43 | The last recovery code consumed in a sign-in through `q`, then a mailed reset; a protection kept so, then an `account_security` step-up with an untainted password | still protected, `mail`; met, protection ended |
| W44 | A `p`-only owner re-points flagged `q`; an enrolled SSO-only account through `q` signs in through the new issuer alone; the owner flags `q` back | allowed, `q` unflagged and its `required_amr` void; challenged; refused |
| W45 | A `p`-only owner invites an account as an admin, which enrols, then flags `q`, changes `p`, changes `q`, and invites another | grant anchored `org:X/p`; refused; refused; allowed; the second grant anchored `org:X/p` |
| W46 | SSO-only super-admin through `q`, its requirement in its grace or optional: a platform landing; a platform step-up through `q` | full; refused |
| W47 | Passkey-protected account mailed-reset: the password alone at the account level and in org L; with the passkey. An account kept protected with nothing cleaner: its sign-in, its next request | challenged, challenged; full; restricted, restricted |
| W48 | A session and a token in org L, then the only factor's class withdrawn as broken: a new sign-in; the open session; its refresh; its token | restricted; restricted; restricted; refused |
| W49 | Super-admin mailed-reset, then the offline reset, the rotation, an enrolment, a platform action | temporary password untainted under `pending_password_change`; met; full |
| W50 | Passkey whose class is withdrawn, not named broken, inside the withdrawal's hold: a sign-in; its replacement proven by it; after a mailed reset, a replacement proven by the password | full; met; refused |
| W51 | The platform allows the email OTP in org Y at `aal1`; the password alone | challenged |
| W52 | A token without proof pinned to org X before, during and after a SHA-1 withdrawal's hold; password and SHA-1 TOTP during and after | refused, refused, refused; full, restricted |
| W53 | Org X requires `phishing_resistant`: password and TOTP; after org X lowers to `aal2` | restricted; full |
| W54 | A SHA-1 withdrawal before requirements are armed, password and SHA-1 TOTP; armed, inside the withdrawal's hold: the factor, an enrolment proven by it; after its hold date, the same | full; held, met; not held, refused |
| W55 | WebAuthn factor withdrawn as broken, codes held: password and a code in org X; enrolment proven by a code; password and the replacement | restricted; met; full |
| W56 | Google-only, org L: a `credentials` step-up through Google; a `members` step-up; GitHub-only: first enrolment inside its session; Google with `auth_time` enabled: a `credentials` step-up | refused; met; met; met |
| W57 | Google linked in a session: sign out everywhere through a token; through Google with only that link's proof; with the held factor. An account with no session-written link signs out everywhere | refused, the link stays; refused; met, the link removed; met, access only |
| W58 | A link written in lineage A; a step-up to lineage B; a reuse of A; a link written to A after the step-up, then a reuse of A; a reuse of B | the link moved to B; nothing removed; nothing removed; B's link removed |
| W59 | `credentials` at a minimum of `phishing_resistant`: a step-up with TOTP; with WebAuthn | refused; met |
| W60 | Org Y refuses SHA-1: password and SHA-1 TOTP in org Y; at the account level; an `account_security` step-up there on the TOTP | restricted; full; met |
| W61 | Before either step: a token asked for `credentials`; an enrolled SSO-only account through flagged `p` alone | allowed; challenged |
| W62 | A token edits org X's `mfa_policies` | refused |
| W63 | An auto-linked Google proven in a step-up of a session that already holds an untainted password | the link keeps `mail` |
| W64 | A password account with a factor links flagged `p` in a session, then a mailed reset: the account-level trust; `p` alone in org L; the same with `q` under `on_risk`; an unenrolled one with `p`: enrolment through `p` | untainted only; challenged; challenged; refused |
| W65 | A protection kept after the last code was consumed through `q`; an untainted owner then re-points `q`, or turns its flag off; a mailed reset | still protected and `mail`, in both |
| W66 | SSO-only through flagged `p` with a factor enrolled through `p`, its codes all consumed: the factor removed through `p`; an untainted super-admin then re-points `p`; a mailed reset | met; still protected; `mail` |
| W67 | A flagged link a session wrote, removed by a reuse revocation of its lineage; a mailed reset. Another, removed by a reuse of a session row written before lineages: protection, sessions | still protected; `mail`. Removed; still protected, every session revoked |
| W68 | `p` auto-linked onto a password account: protected; the owner's reset; enrolment; org X. Another with `p` re-anchored beside its password | no; untainted; met; full. `org:X/p`, protected |
| W69 | The invitee of a `p`-only owner, promoted to admin by an untainted owner: it flags `q`; it re-points `p`. An account `q` provisioned, mailed-reset, enrolled, then promoted: it flags `q` | refused; refused; refused |
| W70 | Flagged `p` deleted by an owner signing in through `q`: an account `p` alone protected; a mailed reset | allowed, still protected; `mail` |
| W71 | SSO-only super-admin through `q`, its requirement in its grace: its session in org X; a super-admin branch inside a handler through `q`; the same branch for an untainted super-admin | full; refused; met |
| W72 | TOTP only, joined org Z (`phishing_resistant`) on day 100 failing it: org Z's deadline; after a withdrawal on day 101; org Z on days 101, 106, 107 | 107; 107; grace, grace, restricted |
| W73 | SHA-1 TOTP and codes, org X `aal2`; SHA-1 withdrawn on day 50: day 51; org X raised to `phishing_resistant` on day 52: days 52 and 56; day 57, the hold date, and the level's deadline | full; grace, grace; restricted, 59 |
| W74 | A raise on day 101 while two members who joined org Z, which refuses `interim`, on day 100 are in their grace, one with an `interim` passkey and in org Y too: org Z on days 101, 106, 107 | grace, grace, restricted, each |
| W75 | Failing org Y since day 0: org Z joined on day 10, its deadline and day 10; a team of org L under its own policy, and a team whose requirement org Y sets, joined on day 10. Promoted owner of org X (`phishing_resistant`) on day 20, having met the member requirement (`aal2`); without having met it: day 21 | 17, grace; grace, restricted. Grace; restricted |
| W76 | Requirements armed, step-ups not: a token with proof asked for `credentials`; a token without proof; flagged `p` alone for an enrolled SSO-only account; a token signing out everywhere | allowed; refused; challenged; allowed |
| W77 | A generic OIDC deployment provider, `oidc`, flagged with `required_amr` `hwk` beside a PIN, `legacy` reopened for it: a boot under the same issuer, client and JWKS location; one with another client | kept; voided, the flag off and `required_amr` and the reopen void |
| W78 | `oidc` flagged with `required_amr` `hwk` beside a PIN: `oidc` alone in org Y; after the platform reopens `legacy` for it; `required_amr` `hwk` alone | restricted; full; restricted |
| W79 | `account_security` at a minimum of `aal2`: a first enrolment proven by a password; one after an administrator's reset and the rotation. At `phishing_resistant`: a WebAuthn enrolled through a TOTP; through a code | met; met; met; met |
| W80 | Password and a held passkey in org L: the password alone; with the passkey. A passkey sign-in beside a factor withdrawn as broken | challenged; full; full |
| W81 | Org Y refuses SHA-1; password, SHA-1 TOTP and codes: password and a code in org Y; at the account level | restricted; full |
| W82 | Org Y sets `account_security` to 5 minutes and refuses SHA-1, at the account level: an `account_security` step-up on a 10-minute-old proof; an SHA-1 TOTP enrolled; an SHA-512 one | refused; refused; met |
| W83 | A flagged link a session wrote, removed by the link flow's undo; a mailed reset | still protected; `mail` |
| W84 | An open session, then an email reset: its next request; its refresh | revoked; revoked |
| W85 | A GitHub account the org's GitHub-team gate made a member of org X, enrolled: its grant and role; it flags `q`; it changes `q` | `org:X/github`, `member`; refused; refused |
| W86 | SSO-only super-admin through `q`, never enrolled: its platform landing; protected; a mailed reset; enrolment on it; a platform action | restricted; no; untainted; met; full |
| W87 | Org X deleted by an untainted super-admin: an account flagged `p` alone protected, while the deletion is pending and after the nightly purge; a mailed reset | still protected, both; `mail` |
| W88 | `credentials` at a minimum of `aal2`, org X requiring nothing: a step-up through `q`; through flagged `p` | refused; met |
| W89 | A `p`-only owner's untainted invitee, made an admin, turns flagged `q` off, re-points it, or deletes it: the act; an account `q` alone protected; its mailed reset | allowed; still protected; `mail`, each time |
| W90 | A Google-only account, enrolled, links `p`, then GitHub, then unlinks Google: `p` alone at the account level; a reuse revocation of GitHub's lineage: the account level, `p` alone; the owner's step-up in org X on its held factor alone, then `p` alone | challenged; untainted only, challenged; met, challenged |
| W91 | A password account with a factor links flagged `p`, then changes its password in a session opened through `p` and the factor: the password's anchors; the account level; `p` alone; a mailed reset after it. A Google account enrolls a passkey in such a session, then unlinks Google | `org:X/p`; untainted only; challenged; untainted only. Untainted only, `p` alone challenged |
| W92 | `oidc` flagged, an `oidc`-only account it alone protects: a boot under another client; protected; a mailed reset | voided; yes; `mail` |
| W93 | A member the GitHub-team gate made, promoted to admin by an untainted owner: its grant; it flags `q`; it turns `p`'s flag off; an account `p` alone protected; its mailed reset | `org:X/github`; refused; allowed; still protected; `mail` |
| W94 | Password and a held passkey, no factor, a 30-minute-old session in org L: an `account_security` step-up on a fresh password; the passkey's removal on it; a TOTP enrolled on it; the step-up on a fresh passkey proof; a super-admin's `platform` step-up on a fresh password | refused; refused; refused; met; refused |
| W95 | Unenrolled owner of org Z from day 0: demoted on day 3 and promoted again on day 6; removed and joined again on day 6: day 7 | restricted, each |
| W96 | Before either step, a voluntary factor in org L: through a three-day-old bearer, the factor removed, another enrolled; through a token, the factor removed, recovery codes issued; on a fresh proof of the factor, its removal | refused, refused; refused, refused; met |
| W97 | Password and TOTP, member of org Y (WebAuthn refused) and of org Z (`phishing_resistant` required): org Z; a WebAuthn key enrolled; org Z with it; org Y with the TOTP; org Y with the key | restricted; met; full; full; challenged |
| W98 | Before either step, a SHA-1 TOTP alone in org L, then SHA-1 withdrawn: inside the hold, the session and a token; after it, the session, the token and a new sign-in; the same withdrawn as broken | full, allowed; restricted, refused, restricted; restricted, refused, restricted |
| W99 | Org Y sets `account_security` to 15 minutes, the platform to 10: a 12-minute-old proof at the account level; at org Y's landing | refused; refused |
| W100 | SSO-only through flagged `p` enrols a SHA-1 TOTP: the first code batch; its codes all consumed, then SHA-1 withdrawn as broken: `p` alone before and after; an enrolment proven by `p`; `p` alone after it | issued, anchored `org:X/p`; full, restricted; met; full |
| W101 | An auto-linked Google, a mailed reset, then an administrator's reset: the password, `recovery_pending`. An SSO-only super-admin through `q` with its factor: the account level, org X | untainted, still pending; restricted, restricted |
| W102 | A super-admin with no role in org X, its requirement in its grace, signed in through `q`: an `exec` price feed on org X; a GitHub-team grant marked verified; deleting `p`. An untainted super-admin: the price feed; the same through its token | refused; refused; refused; met; refused |
| W103 | Neither step applied: `mfa-step-up-armed` first; `mfa-enforcement-armed` interrupted after its claim, then a binary without the step boots, and the same with `--skip-migration-floor`; requirements while it applies; the apply resumed while the pod the hatch booted lives, and once it stops; `mfa-step-up-armed` then | refused before the claim, the floor unchanged; refused, booted dormant with the override logged; armed, from the apply record; refused while it lives, applied once it stops; applied |
| W104 | SSO-only through `q` in orgs X and Y, its factor enrolled: a personal key written through `/api/me` with the token's team in org Y; in org X | refused; met |
| W105 | Org X asks `phishing_resistant` for `credentials`, a token pinned to org X, a request whose own token is in org L: regenerating it with the TOTP; re-enabling it so; regenerating it with WebAuthn | refused; refused; met, the pin kept |
| W106 | Flagged `p`, an Entra ID provider naming `fido`: `p` alone in org X; `required_amr` of `mfa` alone; of `pwd` beside a mailbox method; of `pwd` and `mfa`; of `pwd` alone; of `hwk` alone; of `pwd` beside `hwk` | full; restricted; restricted; restricted; restricted; full; full |
| W107 | `oidc` flagged: a discovery under another JWKS location; a boot under another claim mapping; one under another discovery location | voided each time |
| W108 | An account whose sign-in through `q` grants it org X (`grantMembership`), then promoted to admin by an untainted owner: its role and grant; it changes `q`; it flags `p` | `member`, `org:X/q`; refused; refused |
| W109 | Before `mfa-step-up-armed`, an untainted, unenrolled owner of org X signs in through unflagged `q` and flags `q`; once armed, `q` alone on an enrolled SSO-only account through `q` | refused; challenged |
| W110 | Before `mfa-step-up-armed`: a token unlinks the account's only protection, a flagged link; a mailed reset. An owner's token turns flagged `p` off; an account `p` alone protected; its mailed reset. Armed: a token links a provider | allowed; still protected, `mail`. Allowed; still protected; `mail`. Refused |
| W111 | An administrator's disable removes the flagged link a session wrote; a mailed reset after a re-enable | still protected; `mail` |
| W112 | Password and a passkey, no factor, then the passkey's class withdrawn as broken, or its hold ended: the password alone; a TOTP enrolled on it; the open session and a token | restricted; refused; restricted, refused — each time |
| W113 | A passkey enrolled in a challenge of the password and `p`, then a mailed reset: the passkey's anchors; the mailed password beside it in org L | `org:X/p`; full |
| W114 | Password, TOTP and one code: an `account_security` step-up on the code; the code after it | met; consumed |
| W115 | Password and TOTP, org Y requiring enrolment, its grace running for accounts that fail it: `on_risk`, no signal, the password alone in org Y; in org L | challenged; full |
| W116 | Member of org Y (WebAuthn refused) and of org Z (no requirement, `account_security` at `phishing_resistant`), password and TOTP: an account-level `account_security` step-up on the TOTP; a WebAuthn key enrolled; the step-up on it | refused; met; met |
| W117 | Org Z (`phishing_resistant`, ML-DSA-87 only, post-quantum transport) and org W (`aal2`): an ML-DSA-44 key enrolled over a classical transport by a member of both; org Z with it; org W with it; the same enrolment for a member of org Z alone | met; restricted; full; refused |
| W118 | Unenrolled under the platform's `aal2` from day 0: admin, member on day 3, owner on day 6; admin of team T0, then of team T1 on day 6: day 7. Failing org Y since day 0, joined org Z optional on day 10, promoted owner under the platform's requirement on day 11: the platform's deadline and day 11 | restricted, each. 18, grace |
| W119 | The platform asks `aal2` of org members, org X `phishing_resistant`: SSO-only through `q` with a WebAuthn key anchored `org:X/q`, in org X | restricted |
| W120 | `mfa-enforcement-armed` applied; a pod booted with `--skip-migration-floor` during a ledger outage: it serves; after its first read: it serves, org Y on the password alone | no; yes, restricted |
| W121 | Slice 1, neither step applied, a voluntary factor lost with its codes: the password alone; the administrator's reset; the rotated password alone | challenged; met; full |
| W122 | SSO-only through `q` in orgs X and Y with its factor: a team TY secret edited by id through `/api/me`; a team TX one; a key created with `X-Iterion-Team` naming team TY | refused; met; refused |
| W123 | A super-admin with no grant in org X, its requirement in its grace, signed in through `q`: its switch into org X; its role there; then it changes `p` | full at the platform; none; refused |
| W124 | An SSO-only super-admin through `q`, its requirement in its grace, org X requiring nothing: an unpinned token minted through `q`. An account that is no super-admin re-enables a legacy token that pins none | refused. Refused |
| W125 | A lineage opened through `p` before slice 1 links Google before `mfa-step-up-armed`: the link's anchors; an enrolment on Google's sign-in alone; the factor a sign-in through Google beside `p` enrols; once armed, org Y with it | `org:X/p`; refused; `org:X/p`; restricted |
| W126 | Before either step, org X requiring nothing: a lineage opened through `p` links Google; a token minted through `p` invites an admin: its grant; the invitee flags `p` | `org:X/p`; `org:X/p`; refused |
| W127 | The GitHub-team gate made an account a member of org X before slice 1; migrated, then promoted by an untainted owner: its org grant; it turns `p`'s flag off; an account `p` alone protected; its mailed reset | `org:X/github`; allowed; still protected; `mail` |
| W128 | Links a session wrote before slice 1, migrated: `q` linked in the settings of an SSO-only account through flagged `p`, its anchors, an enrolment on `p`; Google linked in `p`'s session, its anchors, org Y with the factor its sign-in enrols | `org:X/p` and `org:X/q`, met; `org:X/p`, restricted |
| W129 | W90's account, every link session-written and no password, disabled by an administrator, then re-enabled: the links left; the account level; `p` alone | `p`'s; untainted only; challenged |
| W130 | Before either step, an unenrolled account in org L: its token | allowed |
| W131 | Org Z requires a post-quantum transport; password, a TOTP enrolled over a classical transport, and codes: password and a code in org Z | restricted |
| W132 | Admin from day 0 under the platform's `aal2`, never enrolled: demoted, then promoted owner (`phishing_resistant`) on day 8; removed, then owner of org B on day 8. Owner from day 0, never enrolled: removed, then admin of the same org, or of org B, on day 8 | restricted on day 8, each |
| W133 | TOTP, org Y `aal2` from day -30, its own policy raised to `phishing_resistant` on day 0, lowered on day 3, raised again on day 100: its deadline and day 101. SHA-1 TOTP: SHA-1 withdrawn on day 0, reopened on day 3, withdrawn again on day 100: day 100 | 107, grace. Full |
| W134 | Org Z holds no one, asks `phishing_resistant` for `account_security` and `members`, refuses `interim`; a member with password and TOTP: an `interim` key enrolled; `account_security` on it; a `members` step-up at org Z on it | met; met; met |
| W135 | An exempted super-admin's password alone at the platform; an exempted member's password alone in org Y | restricted; full |
| W136 | Org L sets `on_risk` itself: the password alone in org L. The platform's `on_risk`, no signal: the password alone in org L; that session landing in org M, which requires enrolment and refuses the TOTP's class, the account in its grace there; landing there after a step-up of its lineage on the held TOTP | challenged. Full; `step_up_required`; full |
| W137 | A thief's lineage opened on the password alone mints a token, then the owner's first enrolment: that lineage's next request and its refresh; the thief's token; the owner's own older token, re-enabled by a `credentials` step-up, then used | revoked, revoked; refused; met, allowed |
| W138 | An Entra ID provider of org X, its proof alone: `required_amr` of `pwd` beside `otp`; of `ngcmfa`; of `totp` alone; of `pwd` beside `totp`; of `pwd` beside `hwk`, or `fido` alone, the token asserting `fido` | restricted; restricted; restricted; full; full |
| W139 | An invited member whose sign-in through `q` upgrades its team grant, its org grant still `member`: its grants in org X; an account it invites, promoted admin by an untainted owner, flags `q` | `org:X/q`; refused |
| W140 | Org Y narrows its enrolment transport to post-quantum, or its algorithms, past an SHA-1 TOTP enrolled over a classical transport, codes held: inside the hold, org Y with the TOTP; with a code; after the hold date, with the TOTP | full; full; restricted, each time |
| W141 | Before arming, `p` unflagged: a super-admin's lineage and an owner's token opened through `p` before slice 1 outlive `p`'s link, unlinked: the Google link the lineage then writes; an enrolment on Google's proof; the grant of an admin the owner's token then invites | `org:X/p`; refused; `org:X/p` |
| W142 | `q` unflagged, its `DefaultRole` `admin`: an account whose team grant a sign-in through `q` upgraded to admin before slice 1, keeping its invitation's source: its org grant, migrated; an account it invites, promoted admin by an untainted owner, turns `q`'s flag on | carries `org:X/q`; refused |
| W143 | Org X runs the GitHub-team gate: a GitHub account whose team grant the gate's reconcile deleted before slice 1, its org grant kept, migrated; promoted admin by an untainted owner, it turns `p`'s flag off; an account `p` alone protected; its mailed reset | the org grant carries `org:X/github`; still protected; `mail` |
| W144 | Before arming, a Google-only account links `p`, then GitHub, enrols on Google, then unlinks it; its token, minted through `p` and the factor, unlinks GitHub, or signs out everywhere. Armed: the account level; `p` alone there | untainted only; challenged, each time |
| W145 | `oidc` flagged, `legacy` reopened for it: a thief's lineage opened on the password alone links `oidc`: the owner's enrolment on the password alone; after its first enrolment through the administrator's reset, the thief's link alone. The owner's own link written before its first enrolment, once proven beside the factor: it alone. Under the platform's `on_risk`, no signal: the thief's link alone; the owner's | refused; challenged. Full. Challenged; full |
| W146 | Before arming, `p` unflagged: an owner's token minted in a lineage opened through `p` and stepped up on its TOTP invites an admin: the grant | carries `org:X/p` |
| W147 | `p` unflagged: a super-admin whose audited sign-ins name `p`, its sign-up link to `p` gone before slice 1: the Google link a session wrote before slice 1, migrated; an enrolment on Google's proof | carries `org:X/p`; refused, the account level trusting untainted proofs only |
| W148 | `q` belongs to org X's second team: an owner of org X whose grant in that team a sign-in through `q` wrote before slice 1, its grant in the first team an invitation's: its org grant, migrated; changing `p` on an untainted step-up | carries `org:X/q` only; met |
| W149 | An account without a password whose links to `p` and to GitHub one lineage wrote: a reuse revocation of that lineage | `p`'s link, the oldest, stays |
| W150 | Org Y's requirement in its grace, an unenrolled member: SHA-1 withdrawn as broken, armed or before arming: its session in org Y, and its token. A member that met org Y with a SHA-1 TOTP, codes held: before the break; named broken, its password and a code | full and allowed, each time. Full; restricted |
| W151 | Orgs Y and Z refuse every WebAuthn class, org Z asking `phishing_resistant` for `account_security`: a member of both, password and TOTP, steps up at the account level on its TOTP | met |
| W152 | Password and a TOTP enrolled over a classical transport, the platform narrowing enrolment to post-quantum: before the hold date, org L; org Y, which inherits the narrowing; after the hold date, org L | full; full; restricted |
| W153 | Providers of org X, their proof alone: an Entra ID one whose `required_amr` names `swk` (its passwordless phone sign-in); an Okta one naming `swk` (Okta Verify's push); Okta's `pop` alone (a YubiKey, Touch ID); Okta's `phr` alone (FastPass); Okta's `pwd` beside `pop`; a generic issuer's `hwk` beside a PIN; its `hwk` alone; its `swk` beside a PIN; its `sc` beside `hwk`; its `sc` and `hwk` beside a PIN. An owner signing in through `q` sets `p`'s family | restricted; restricted; restricted; restricted; full; full; restricted; restricted; restricted; restricted. Refused |
| W154 | A member who met org Y's `aal2` over a classical transport; org Y narrows its enrolment transport to post-quantum on day 100; removed, then re-added on day 102: days 102 and 106; day 107, and the deadline | full, full; restricted, 107 |
| W155 | `q` unflagged, its `DefaultRole` `member`: an admin of org X an invitation made links `q` before slice 1: its org grant, migrated; it changes `q` on an untainted step-up | carries `org:X/q`; refused |
| W156 | An Entra ID provider of org X, its proof alone: a Windows Hello for Business token (`hwk`, `mfa`, `ngcmfa`) under `required_amr` `[["hwk"]]`; the same token under `ngcmfa`; a multi-factor certificate token (`hwk`, `mfa`, `rsa`) under `hwk`; the same token under `rsa` | full; restricted; full; restricted |
| W157 | Before slice 1, an admin of org X that an owner signed in through `p` invited, or promoted: its grant, migrated; it turns `p`'s flag on; it turns flagged `q` off; an account `q` alone protected | `org:X/p`; refused; allowed; still protected, each |
| W158 | Under the platform's `on_risk`, a session opened on the password alone, the thief's `oidc` link protecting: the owner's enrolment on the password alone, each time; the owner's factor removed on a fresh proof of a link the first enrolment left unproven; of one proven beside the factor | refused, each; refused; met |
| W159 | An account SSO-only through flagged `q` whose auto-linked link (`mail`) is unlinked before arming, no proof authorizing it: the account level; an enrolment on `q`'s fresh proof | trusts `org:X/q`; met |
| W160 | A super-admin's token that pins none, disabled by its first enrolment, re-enabled: its use; a token its owner disabled | allowed; refused |
| W161 | The first enrolment, made in one lineage: another lineage; the enrolling bearer; the caller's new root | revoked; revoked; full |
| W162 | W90's account built before slice 1, its sign-ins through `p` audited: an enrolment on Google's proof alone, flagged `p` protecting; Google unlinked on `p` and the factor; the account level; flagged `p` alone there | refused; met; untainted only; challenged |
| W163 | SHA-1 TOTP, org Y `aal2` from day 0; SHA-1 withdrawn on day 100; org Z (`aal2`) joined on day 102: day 102, org Y and org Z; org Z's deadline and day 109 | full, grace; 109, restricted |
| W164 | Org X's grace running for an account that fails it: password and TOTP; the account removes its TOTP on a step-up; then the password alone in org X. An account that never met org X, the password alone | full; met; restricted. Full |
| W165 | Before arming, password, a TOTP enrolled over a classical transport and codes, a session and its token open; the platform narrows enrolment to post-quantum: the TOTP and the codes; the session, the token; a sign-in with the TOTP, with a code; a post-quantum TOTP enrolled on the TOTP. After the hold date, an account with no other factor, the TOTP | held, held; full, allowed; full, full; met. Restricted |
| W166 | Slice 4 deployed, the platform's `on_risk`, no signal: the password alone in org L; slice 5 | challenged; full |
| W167 | `p` unflagged, slice 1 shipped and its migration not run yet: a lineage opened through `p` before slice 1 links Google: the Google link; `p`'s link, read once and stored | carries `org:X/p`; carries `org:X/p` |
| W168 | A pod armed from a committed ledger read: after two failed polls; after a third; after a successful read; a pod booted without the hatch, before any read. An apply record a majority has not acknowledged: a read; once acknowledged. The committed read failing and the primary's own entry answering: a claim not acknowledged; an acknowledged claim, its apply not finished; a finished apply; the pod known. Slice 2 deployed, a pod the hatch booted that has read nothing; slice 3 deployed, its step not applied, the same | serves; serves no authenticated request; serves, armed; serves no authenticated request. Not armed; armed. Not armed; armed; armed; unknown. Serves; serves no authenticated request |
| W169 | The fleet registry lists a live server without `mfa-v1`: `mfa-enforcement-armed`; the ledger and the arming. The registry unreadable; a live server with no capability field; a runner only; a live runner without `mfa-v1`; every live server and runner with it | refused before the claim; nothing claimed or armed. Refused, each; applied |
| W170 | The platform lifts `sign_in_config`'s maximum age; an owner's token, minted in a lineage opened through `p` and stepped up on its TOTP, turns flagged `q` off: the act; an account `q` alone protected | allowed; still protected |
| W171 | Org Y raised to `phishing_resistant`, an account that met its `aal2` with a TOTP in its grace there: a token without proof, before the raise and after it; its password and TOTP in org Y. Org Y's grace running for others, an account that meets it: a token without proof | refused, refused; full. Refused |
| W172 | Slice 1 rolling out, `mfa-records-armed` not applied: an enrolment; the administrator's reset, and the account then; a live server without `mfa-records-v1`: the step; once claimed, a binary from before slice 1 boots; an enrolment | refused; done, unprotected; refused before the claim; refused; met |
| W173 | A lineage and a token `p`'s controller opened through `p` before slice 1, no login row naming `p`: the lineage unlinks `p`, then the token is read; the owner unlinks `p` first: the token's stand-in; an admin it invites turns `p` on | `org:X/p`, refused, each order |
| W174 | W147 through the lazy first read: the Google link; an enrolment on Google's proof | carries `org:X/p`; refused |
| W175 | A link written before slice 1 with no session lineage, after its account, read before the migration: the link; on an account an administrator reset, the mailbox's Google alone; `recovery_pending` | `mail`; challenged; set |
| W176 | After an administrator's reset, a Google link the mailbox wrote while the account was unprotected, left unproven by the owner's first enrolment: Google alone; an enrolment on a fresh proof of it, once a sign-in proved it beside the reset's password; an enrolment on the rotated password | challenged; refused; met |
| W177 | W93's member of the GitHub-team gate, made admin by an untainted owner's invitation: its grant; it flags `q` | `org:X/github`; refused |
| W178 | Before slice 1, an owner signed in through `p` invited an admin, who invited another: the migration reaching the last admin first, or the middle one first: the last admin's grant; it flags `p` | `org:X/p`, refused, each order |
| W179 | A TOTP owner under the platform's `phishing_resistant`: demoted to member on day 3 and promoted again on day 12; demoted on day 3, org B lowering its own `phishing_resistant` requirement on day 4, promoted on day 12; removed on day 3 and re-added on day 12: day 12 | restricted, each |
| W180 | Org Y raised to `phishing_resistant`, its grace running: password and TOTP; the account removes its TOTP; then the password alone. An account on a SHA-1 TOTP in the same grace: password and it; SHA-1 named broken, its password and a code | full; met; restricted. Full; restricted |
| W181 | Org Y narrows its enrolment transport on day 0, requirements armed on day 20: day 20, and the deadline; day 27 | grace, 27; restricted |
| W182 | SHA-1 TOTP and codes, org Y member (`aal2`); SHA-1 withdrawn on day 100, promoted owner (`phishing_resistant`) on day 102: days 103 and 107. Inside a withdrawal's hold, org Y's policy saved again unchanged: password and TOTP | grace, restricted. Full |
| W183 | A TOTP member of org Y (`aal2`); org Y stops allowing TOTP on day 100: days 102 and 107 | full; restricted |
| W184 | Inside the holds: a SHA-1 TOTP enrolled while SHA-1's withdrawal holds; a TOTP over a classical transport while the platform's post-quantum narrowing holds; a post-quantum one; an ES256 key (`classical_256`), a class the platform does not accept | refused; refused; met; refused |
| W185 | A super-admin whose WebAuthn key met the platform's `phishing_resistant` org-role requirement, its grace running for others, removes the key, its TOTP still meeting `super_admin`: password and key in org L; the removal; then password and TOTP in org L | full; met; restricted |
| W186 | Slice 6 delivered, `mfa-records-armed` not applied, the operator flagging `oidc`: an untainted owner turns `p`'s flag on; an account SSO-only through `p`, and an `oidc`-only one: protected. Once a pod reads the apply record, `p` flagged: the same | refused; neither. Both |
| W187 | `mfa-enforcement-armed` before `mfa-records-armed`; `mfa-records-armed`; what its apply arms; `mfa-enforcement-armed` then | refused before the claim; applied; the records only; applied |
| W188 | After an administrator's reset: the bootstrap reconcile's declared password, after a reboot, proves the enrolment; a password the account changed on the reset's password, before enrolling: a sign-in; the enrolment | met; full, met |
| W189 | Before `mfa-records-armed`: the offline reset, and the account's status after it; the account then; a recovery-code batch | done as today's reset, its temporary password pending; unprotected; refused |
| W190 | W173 through the other removers: the owner signs out everywhere first; the link flow undoes its link first: the token's stand-in | `org:X/p`, each |
| W191 | W143 with the GitHub-team gate turned off before slice 1: the gate-made admin's org grant; an account `p` alone protected | `org:X/github`; still protected |
| W192 | A link to a provider deleted before slice 1, its row gone: the admin a lineage opened through it invites turns `p2`'s flag on | refused |
| W193 | `mfa-records-armed` claimed: a binary from before slice 1, with the hatch; without it. A password that binary writes, read by slice-1 code | booted dormant, override logged; refused. `mail` |
| W194 | Org Y names SHA-1 broken; its member's password and SHA-1 TOTP in org Y | refused; full |
| W195 | Before arming, org Y narrows its enrolment transport and the hold ends; then requirements arm: a member's session, its token; once its deadline passes, the same | full, allowed; restricted, refused |
| W196 | `mfa-records-armed` on a healthy registry; a server from before slice 1 joins after the claim: the re-read | applied; reports it |
| W197 | W180's account, its TOTP removed inside org Y's grace: the password alone; it enrols a TOTP again on its password; then password and the new TOTP | restricted; met; full |
| W198 | A password a binary from before slice 1 rewrote (the hatch, a rollback below slice 1): read by slice-1 code; the account level; `q`'s controller enrols the first factor through `q`. W64's account so rewritten: the account level; flagged `p` alone there | `mail`; untainted only; refused. Untainted only; challenged |
| W199 | The rehash and re-seal of ADR-190 (#4336) keep a password's provenance: after a key rotation's re-seal, the password and the account level; `q`'s controller enrols through `q`; after an administrator's reset and a re-seal at its first login, the enrolment; a mailed password re-sealed: `recovery_pending` | unchanged, untainted only; refused; met; still set |
| W200 | A stand-in is the stored read and what the record's own first read finds: a token a binary from before slice 1 minted through `p`, a primary added after its stand-in was first read; a slice-1 lineage through `p` an older binary refreshed: the token's stand-in; an admin it invites turns `p`'s flag on | `org:X/p`, refused, each |
| W201 | A member invited from a password session, promoted admin in place by an older binary on its session through `p` (its login row names `p`): it turns `p`'s flag on; its grant, read | refused; `org:X/p` and `mail` |
| W202 | `mfa-records-armed` claimed: a session the hatch pod opens on the password alone of an enrolled account; a token it mints; a session opened before slice 1 | restricted; refused; full |
| W203 | Before `mfa-step-up-armed`, the administrator's reset of an enrolled super-admin: through a stolen three-day-old bearer, the reset and the victim's factor; on a fresh proof of its held factor | refused, kept; met |
| W204 | An account whose primaries carry an anchor naming a provider no row holds: the account level | untainted only |
| W205 | A session opened before the administrator's reset; one opened before the offline reset | revoked; revoked |
| W206 | Past the records apply, the hatch's email reset of an account SSO-only through flagged `p` writes a password with no anchor field: the password alone, its anchors; an enrolment on it | challenged, `mail`; refused |
| W207 | A provider's flag lives in a record no binary before slice 6 writes: an older binary renames `p`: the flag, an account `p` alone protected; it edits `p`'s issuer: the same; that account's mailed reset | kept, protected; void, still protected; `mail` |
| W208 | The steps of slices 6, 7 and 8: slice 6's before `mfa-step-up-armed`; unread: `p`'s flag turned on, a WebAuthn key, a passkey; claimed: the floor; a slice-5 binary boots. A slice-6 binary, an account with only a WebAuthn key: the password alone | refused before the claim; refused, each; holds the three; refused. Restricted |
| W209 | A link that met the level, lost to a reuse revocation on day 1, re-linked on day 2 and lost again on day 3, for an account under org X's requirement and for a super-admin under the platform's: the deadline; day 8 | 8, restricted, each |
| W210 | A link that met org X, its only credential meeting it there, removed on day 5 by the account's own unlink; by a reuse revocation; by its own sign-out everywhere: day 5 and the deadline | restricted, 5; restricted, 12; restricted, 5 |
| W211 | An account that met org Y removes its TOTP; org Y raises to `phishing_resistant`; a TOTP enrolled again: password and it in org Y | restricted |
| W212 | An owner demoted on day 3, the level's own policy re-saving the member requirement on day 4, promoted on day 12: day 12. A super-admin whose own act failed both platform requirements, the org-role one then lowered: password and TOTP in org L, twice | restricted. Restricted |
| W213 | A binary of slices 1 to 5 writes after `mfa-idp-trust-armed`'s claim: its reset, read by slice-6 code, the password alone in org L, an enrolment on it; the same for a super-admin `p` protects; an account no flagged link protects whose password such a binary rewrote: an enrolment on it. Its sign-out everywhere through `p`: still protected; the mailbox's reset | `mail`, restricted, refused; refused; refused. Yes; `mail` |
| W214 | A re-bind binds only a field that names the hash it replaces: a field naming the old hash, re-sealed: anchors, the password alone, an enrolment on it; no field past the apply, re-sealed: anchors, an enrolment | `mail`, restricted, refused; `mail`, refused |
| W215 | A token a stolen password minted, disabled by the first enrolment, its `disabled_at` cleared by an older binary | refused |
| W216 | A binary from before slice 1 signs out everywhere, no slice-1 removal recorded: W67's account, protected, and its mailbox's reset; W90's account, the account level, and `p` alone | yes, `mail`; untainted only, challenged |
| W217 | Slice-1 code reads the password through its binding wherever it reads it: a link the hatch's session wrote, migrated: its anchors; it alone. An enrolment from the hatch's session on the mailbox's password | `mail`; restricted. Refused |
| W218 | A member promoted in place by an older binary on the owner's mailbox-opened session: its grant read conservatively; the member still protected; its mailbox reset | carries the owner's primaries as read; yes; `mail` |
| W219 | Decision 2: turning the deployment-level Google's flag on; GitHub's. An operator's flag on Google, `legacy` reopened: Google alone for an enrolled Google-only account | refused; refused. Challenged |
| W220 | An account SSO-only through flagged `p` enrols on `p`'s fresh proof. A password account a thief's `oidc` link protects: the thief's enrolment on the password; the owner's; after the administrator's reset, on the password it wrote. Another, unprotected until the thief links `oidc`: the thief's enrolment on the password and that link's fresh proof | met. Refused; refused; met. Met |
| W221 | An owner failing `phishing_resistant` meets it, is demoted to member and loses its factors to a reuse within one grace, then regains an `aal2` factor: day 9; promoted owner again on day 12. A member cleared on day 2 promoted owner on day 3: the deadline and day 8. Cleared by the level's own lowering, raised again: the deadline | full; grace. 10, grace. 10 |
| W222 | Before arming, through a stolen three-day-old bearer of a super-admin: granting the platform role; the administrator's reset of an unenrolled super-admin; its address change; its erasure. On a fresh proof of the held factor: the grant. A role an older binary set after the claim, read. Records not armed either, through such a bearer: the reset of an unenrolled super-admin; its address change; revoking its role; disabling it; re-enabling it; setting it pending; erasing another super-admin; re-enabling it once disabled, its handler having read it active: the request, then its status | refused, each. Met. Unset. Refused, each; refused, disabled |
| W223 | A token minted before the administrator's reset. A member failing `aal2` since day 0, promoted owner on day 9, an `aal2` factor regained on day 10: day 10; demoted then, promoted again on day 20: day 20. The platform no longer allows passkeys on day 100, a passkey meeting org Y: days 103 and 107 | refused. Restricted; restricted. Full, restricted |
| W224 | Taking away a flagged link that protects an account neither enrolled nor holding a passkey: the password thief's unlink; its sign-out everywhere; the owner's unlink on the link's fresh proof and the password. Enrolled, SSO-only through `p`, a mailed password beside it: `p`'s controller unlinks `p` through `p` alone | refused; refused; met. Refused |
| W225 | A password account's link to `p`, its entry written while `p` was unflagged, `p` flagged since: a binary from before slice 1 signs out everywhere; a slice-5 pod signs out everywhere on the mailbox's session, after the mailbox's reset there: protected, and the mailbox's reset, each | yes, `mail`, each |
| W226 | A Google-only account, enrolled, links `p`, unlinks Google, then links GitHub through `p` while the account level trusts `p`; GitHub proven beside the factor; a binary from before slice 1 signs out everywhere: the account level; `p` alone there | untainted only; challenged |
| W227 | `p` signing with a `legacy` key not reopened, then `p` whose user's method is a push: an account SSO-only through flagged `p` enrols on `p`'s fresh proof; the password thief of a password account `p` protects enrols on the password. An operator's flag on Google: a Google-only account protected; its mailbox's reset | met; refused, each time. No; untainted |
| W228 | A binary of slices 1 to 5 registers an account before `mfa-idp-trust-armed`'s claim, neither later step claimed, read after it: the password's anchors; the owner's enrolment on it | none; met |
| W229 | A platform role an older binary set after the claim, no annotation matching it: its `exec` price feed; a token that pins none; its administrator's reset of another account; its grant of the platform role | refused, each |
| W230 | W218's promoted member, after the owner's own sign-in on its password and factor: its grant; it turns `p`'s flag off: an account `p` protected; that account's mailbox reset | carries `mail`; still protected; `mail` |
| W231 | A slice-5 pod after `mfa-idp-trust-armed`'s claim: the mailbox resets an account a flagged link protects, then changes the password in that session; slice-6 code reads it: the password; it alone in org L | `mail`; restricted |
| W232 | A password account its own link to flagged `p` protects: the password thief links flagged `oidc` on the password; it enrols on the password. A thief's `oidc` link the owner's first enrolment, through the administrator's reset, left unproven, the owner's factor and codes then removed: protected; the thief's enrolment on that link's fresh proof | refused; refused. Yes; refused |
| W233 | A password account its link to flagged `p` protects: the password thief unlinks `p` on the password, then enrols on it; signs out everywhere, then enrols. The thief's replay of the lineage that wrote the link: links removed; protected; the thief's enrolment on the password; the owner's; the thief's `account_security` step-up on the password, then protected, then its enrolment on the password; after the administrator's reset, on the password it wrote. `p`'s flag turned off by an owner signing in through `q`: protected; the thief's enrolment on the password. The owner unlinks `p` on its fresh proof and the password, then: protected; its enrolment on the password | refused, refused; refused, refused. One; yes; refused; refused; met, no, refused; met. Yes; refused. Met; no; met |
| W234 | A slice-5 pod after `mfa-idp-trust-armed`'s claim enrols the password thief's TOTP on an account a flagged link protects: the enrolment; the TOTP held; its codes held; the thief's password and TOTP | met; no; no; restricted |
| W235 | A generic provider of org X at Google's issuer, one at GitHub's, then an org's GitHub-team gate: turning its flag on; a flag set anyway: an account SSO-only through it protected; its `amr` usable | refused; no; no, each time |
| W236 | `p` turned off by untainted proofs, then linked by a password account; a binary from before slice 1 signs out everywhere: protected; the mailbox's reset | no; untainted |
| W237 | An older binary sets the platform role on Y before `mfa-records-armed`'s claim and on Z after it, before the apply reaches Z: Y's role, read; Z's; Z grants the platform role | set; unset; refused |
| W238 | An account SSO-only through `p` holding a passkey enrolled through `p`: the account level read by a binary that knows passkeys; by a slice-7 binary | `org:X/p`; untainted only |
| W239 | Before `mfa-step-up-armed`, an unenrolled super-admin's three-day-old bearer links the attacker's `oidc` identity: the link; the attacker's sign-in through it; through it, the platform role granted, an enrolled super-admin's factor reset, an enrolment. An owner's own link written so, once a sign-in proved it beside the password: an enrolment on its fresh proof. Armed, inside the platform's grace, through the attacker's link: its Google linked, to enrol on Google's sign-in | written; full; refused, each. Met. Refused |
| W240 | `platform`'s maximum age lifted, a super-admin's token: a `platform` act; the platform role granted; an enrolled account's reset; a super-admin's address change; its role revoked; it disabled; re-enabled; set pending; erased | allowed; refused, each other |
| W241 | The ledger records `mfa-idp-trust-armed`'s apply: the sealing step's `PreApply` or `password-hashes --apply` run by a binary of slices 1 to 5; by one that knows every recorded step | refused; applied |
| W242 | Every creation path reserves the declared address: claiming it at registration, an invitation's acceptance or a first sign-in. An account a thief registered at it before the reservation, holding a passkey, a token and a link, promoted by the bootstrap's reconcile: its passkey; the thief's session; its token; its link; the declared password at the platform; the first enrolment on it. A passkey a thief enrolled on the leaked declared password, after the rotation's reconcile: it; the thief's session. A disabled administrator with no verifier recorded, which the next boot re-activates: the reconcile; its passkey; its status | refused. Removed; revoked; refused; removed; restricted; met. Removed; revoked. Written; removed; active |
| W243 | A token the first enrolment floored: its regeneration; re-enabled by a `credentials` step-up, then regenerated: the replacement in use | refused; allowed |
| W244 | A password account meets org X through flagged `p`'s link inside org X's grace; the thief's replay of the lineage that wrote the link removes it: the thief's password alone in org X, before and after. The same link removed by a binary from before slice 1 instead: the password alone in org X | challenged; restricted. Restricted |
| W245 | Org A: member `aal2`, owner `phishing_resistant`, both platform-set; a link meets `aal2`, its flag voided on day 0 and restored on day 1. Promoted owner on day 2, the flag voided again on day 3: the deadline; days 3, 6 and 7; the flag restored on day 8: days 8 and 9. Restored on day 8 and voided again that day, past the window: day 8. On day 2, voided then promoted, and promoted then voided: days 6 and 7, each | 9; grace, grace, restricted; grace, restricted. Grace. Grace, restricted, each |
| W246 | Org Z requires `phishing_resistant` and refuses every WebAuthn class: password and TOTP in org Z; at the account level. Org Z requires it before slices 7 and 8 are armed: the same. Org Z's `account_security` minimum `phishing_resistant` before them: an account-level step-up on a fresh TOTP. Org Z refusing `pq`: the platform withdrawing `interim` by a rise; instead, org Z's algorithms narrowed to ML-DSA-87: the account level. The platform allowing neither WebAuthn nor passkeys: the account level | restricted; full. Restricted; full. Met. Full; full. Full |
| W247 | A link that meets org X held a day per cycle, then lost with no request for six days (lost on days 1, 8, 23 and 38, regained on days 7, 22 and 37, used on days 1 to 7, 15 to 22, 30 to 37 and 45 to 51): its flag voided, each loss dated: the used days restricted, and the deadline on day 15; the link removed by the hatch instead, which keeps binding what the link met: the same | 15 to 21, 30 to 36 and 45 to 51, and 8; 1 to 6 and those, and 22 |
| W248 | Before slices 7 and 8: the platform raising the `super_admin` requirement to `phishing_resistant`; to `aal2`; the offline tool raising it to `phishing_resistant`. The primaries narrowed to links while a super-admin holds a password only; a password and org X's `q` link; a password and Google; its Google link then gone: the offline tool widening them to passwords and links; narrowing them to passkeys. Slice 7 armed, a super-admin meeting it with an `interim` key: the raise; once `interim` and `pq` are named broken, password and TOTP at the platform; its platform step-up lowering it; the offline tool lowering it; then password and TOTP at the platform. `interim` and `pq` withdrawn by a rise, inside its hold: the raise to `phishing_resistant`. Raised first: then `interim` withdrawn by a rise; `pq`; the algorithms narrowed to TOTP's | refused; met; refused. Refused; refused; narrowed; widened; refused. Met; restricted; refused; met; full. Refused. Met; withdrawn; refused; refused |
| W249 | Before `mfa-records-armed`, a token minted before the administrator's reset, once the reset's password is rotated; the account protected | allowed; no |
| W250 | SHA-1 withdrawn, its hold date passed before arming; org Y's transport narrowed once armed. An account failing org Y only by the transport rise, password and TOTP: inside the hold; after its hold date | full; restricted |
| W251 | An unenrolled account its own link to flagged `p` protects: the password thief's link to flagged `oidc` on the password alone; the owner's on the password and `p`'s fresh proof. The attacker's `oidc` identity reaching another such account through an auto-link. An auto-link on an account whose first enrolment a replay sent to the reset path | refused; written. Refused. Refused |
| W252 | An enrolled account; before `mfa-step-up-armed` a stale bearer links the attacker's `oidc` identity; armed, `oidc` flagged: the attacker through it alone in org Y; at the account level. The same account in org L, under the platform's `on_risk` with no signal: org L; the account level | challenged; challenged. Challenged; challenged |
| W253 | An unenrolled org owner its own link to flagged `p` protects, org X requiring nothing: the password thief turns `p`'s flag off, re-points `p`, deletes `p`, each on the password alone; the owner turns the flag off on the password and `p`'s fresh proof | refused, each; met |
| W254 | A flagged link a reuse revocation took while the account was enrolled; the owner's own held-factor step-ups end the kept protection and remove its factor and codes: protected; the owner's enrolment on its password | no; met |
| W255 | An unprotected account links flagged `p`, whose token asserts `pwd` only: the thief holding the account's password and the reused password at `p` enrols on both | refused |
| W256 | A binary from before slice 1 removes a password account's link to flagged `p`; then `p` is re-pointed to Google's issuer; for another account, `p` is deleted and its trust record lost: protected, and the mailbox's reset, each | yes, `mail`, each |
| W257 | Before `mfa-step-up-armed` a stale bearer links the attacker's Google and GitHub; armed, the attacker signs in through each beside the other, then enrols on Google's sign-in | refused |
| W258 | The owner's link to `p` and the password thief's to `oidc`, both written while neither provider was flagged, both flagged since: the thief's enrolment on the password and its own link's fresh proof | refused |
| W259 | A password account's link to flagged `oidc`, the client rotated at a boot; the JWKS location moved at a discovery instead: protected, and the password thief's enrolment on the password; `oidc` flagged again: the thief's; the owner's on `oidc`'s fresh proof and the password | yes, refused; refused; met, each time |
| W260 | The owner's own replay removes its link to flagged `p` inside org X's grace: the password in org X; from that restricted credential, another identity at `p` linked; the same identity linked again; once a sign-in proves it beside the password, `p` alone in org X. Another such account: the same identity linked again through a session an email reset then revoked | restricted; refused; written; full. Refused |
| W261 | `p` turned off by a super-admin's untainted proofs, ending the protection a password account's link to it gave; a binary from before slice 1 then signs out everywhere: protected after the flag-off; after the removal; the owner's enrolment on its password | no; no; met |
| W262 | The ledger records `mfa-passkey-armed`'s apply, a super-admin holds a passkey: a binary of slices 1 to 7 runs the offline reset; the offline policy tool; the ledger unreadable, the offline reset; a current binary's reset, then the passkey | refused; refused; refused; done, removed |
| W263 | An unenrolled account its own link to flagged `p` protects, org X requiring nothing: the password thief's recovery-code batch on the password alone; the owner's enrolment on the password and `p`'s fresh proof; its first batch | refused; met; issued |
| W264 | A declared super-admin its own link to flagged `oidc` protects: its mailbox's reset, then the next boot's reconcile: protected; the mailbox's reset again; an enrolment on that password; the declared password's enrolment | yes; `mail`; refused; met |
| W265 | An org admin, unprotected, whose mailbox reset its password, while `p` alone protects a member: it turns `p`'s flag off; re-points `p`; deletes `p`. An enrolled admin turns the flag off | refused, each. Refused |
| W266 | The password thief of an admin its own link to flagged `p` protects turns flagged `q` off, `q` protecting a member; the member then | refused; protected |
| W267 | The thief holding the account's password and the password reused at `p`, `p`'s token asserting `pwd` only: its unlink of the protecting link; its sign-out everywhere; as the org's owner, `p`'s flag off | refused, each |
| W268 | An account at the declared address with no verifier recorded, holding a passkey, its role set by an older binary after the claim, at an aligned restart: its passkey; its role, read | removed; set |
| W269 | A link to org X's provider `z`, never flagged, removed by a binary from before slice 1, then `z` deleted, its trust record never on: protected; the owner's enrolment on its password | no; met |
| W270 | Through the thief's lineage the administrator's reset revoked: a link written; a recovery-code batch | refused; refused |
| W271 | On a pod that has not read `mfa-records-armed`'s apply, an account a pod that read it let enrol asks a recovery-code batch | refused |
| W272 | W255's thief, `p` flagged with no `required_amr`; then `p`'s `required_amr` emptied by the thief as the org's owner: its enrolment on the password and `p`'s password-only proof | refused; refused |
| W273 | An enrolled account regenerates its recovery codes: the old batch; the new | gone; issued |
| W274 | The last record lacking `mfa-idp-trust-armed`'s capability left the registry nine minutes before its apply; eleven minutes before, by the clock of a writer five minutes fast: the step. That writer's last row; a row a writer stamped three minutes before the claim: read as written after the claim | refused; applied. No; yes |
| W275 | Before `mfa-records-armed`, a Google-only super-admin, its proofs meeting no maximum age until #4347: granting the platform role through Google; after its mailbox's reset, on that password | refused; met |
| W276 | A super-admin holding a passkey and a token, the offline tools under `--assume-applied`: a binary of slices 1 to 7 naming the steps it knows, a live server carrying `mfa-passkey-v1`; that binary naming `mfa-passkey-armed`, every live member of slices 1 to 7; a current binary while the ledger reads; while the fleet registry cannot be read; while it lists no live server; a current binary naming no step, the ledger unreadable: the reset, then the passkey and the token; the policy tool raising the `super_admin` requirement to `phishing_resistant`; lowering it to none | refused; refused; refused; refused; refused; done, removed, refused; refused; met |
| W277 | An enrolled declared administrator, an aligned boot having recorded the declared password's digest, the declared password leaked: its mailbox's reset, then the next boot: the leaker's sign-in; the operator's, with its TOTP. The operator's own change in a session, then a boot: the leaker's sign-in. A boot after the declared password's rotation: the TOTP; the enrolment on the new password | challenged; full. Challenged. Removed; met |
| W278 | An unprotected owner whose mailbox enrolled a factor (W86), `p` alone protecting a member: it turns `p`'s flag off; re-points `p`; deletes `p`, the member after each. A super-admin's `platform` step-up turns the flag off | refused, the member protected, each. Met |
| W279 | A declared administrator meeting org X through flagged `p`, inside org X's and the platform's grace: its mailbox's reset, then the next boot: the declared password in org X | restricted |
| W280 | A declared administrator born at the first boot once `mfa-records-armed` is read: its mailbox's reset; the enrolment on that password; the next boot's reconcile, then the declared password's enrolment. An existing one an aligned boot found holding no factor: the same | `mail`; refused; met. The same |
| W281 | The thief's lineage after the owner's sign-out everywhere; after the owner's password change in a session; after a reuse revocation of it: a request; a link written through it, each | revoked; refused, each |
| W282 | An enrolled super-admin at the address the bootstrap newly declares, no verifier recorded: the reconcile; its TOTP; the declared password at the platform; the enrolment on it. An enrolled declared administrator whose verifier an aligned boot sealed under key `k1`, then `k2` made current and the re-seal tool run: `k1` retirable; its recovery codes regenerated: `k1` retirable; `k1` retired, its mailbox's reset, then the next boot: its TOTP; its password and TOTP at the platform. `k1` lost before any re-seal, its mailbox's reset, then the next boot: its TOTP | written; removed; restricted; met. No; yes; kept; full. Removed |
| W283 | Before `mfa-records-armed`, a declared administrator holding no factor: its mailbox's reset, then the next boot's reconcile: protected; its mailbox's reset again | no; untainted |
| W284 | No password declared, an administrator born `pending_password_change` before `mfa-records-armed`: the boot's re-issue, logged. The step read: protected; the next boot's re-issue; after the forced rotation of the bootstrap's password, a sign-in at the platform; the enrolment on it. Another, its mailbox's reset once the step is read: the anchors; the enrolment on that password. A third, the offline reset once the step is read, then a boot: its re-issue; the offline reset's password; a boot whose committed read fails, the primary's own entry showing the step's finished apply: its re-issue | done, logged. Yes; none; full; met. `mail`; refused. None; still stored; none |
| W285 | Before `mfa-step-up-armed`, accounts change their passwords in a session, each on the current one's re-proof: one holding a password and a Google link; one holding only a password; one an administrator reset; one whose password was written with no re-proof, which no writer does today. A Google-only account sets a password without a current one's re-proof. Armed: an enrolment on each of the first three's changed passwords; on the fourth's, a link; an enrolment; after a sign-in beside its Google link, the enrolment | written, each; refused. Met, each; refused; refused; met |
| W286 | The declared administrator created before `mfa-records-armed`, and one a boot found holding no factor before it, the step then read with no boot since: protected; its mailbox's reset; the enrolment on that password; the declared password's enrolment | yes; `mail`; refused; met, each |
| W287 | `p` and `q`, a member's only sources, turned off by two requests of an enrolled org admin, each read before either writes: both read; the first write; the second; the member | met, met; done; refused; protected |
| W288 | The declared password rotated from A to B, then A declared again at a boot, before the operator enrolled on B and after: the reconcile; its log; the stored password; the B-era factor | refused, at error, B still stored, none; refused, at error, B still stored, kept |
| W289 | The enrolled declared administrator, its declared password unrotated, disabled by another super-admin; its role revoked instead: the next boot re-activates or re-grants it: its TOTP; its status; its role; the leaker's enrolment | kept; active; set; refused, each |
| W290 | Requirements armed, step-ups not, an unenrolled super-admin inside the platform's grace: through a stolen three-day-old bearer, the `super_admin` requirement lowered to none; another account exempted; then step-ups armed and the grace run out: the bearer at the platform. Another such super-admin, on a fresh proof of its password: the requirement lowered to none. Through such a bearer, org X requiring `phishing_resistant`: `platform`'s maximum age removed; `credentials`' shortened; ML-DSA-65 allowed; the algorithms narrowed to TOTP's, org X's requirement then unmeetable; `symmetric` named broken. On its fresh password: `symmetric` named broken; the offline tool reopening it; the class then | refused; refused; restricted. Met. Refused; met; refused; refused; refused. Met; done; accepted |
| W291 | Three passwords a current binary wrote; the re-seal run of a binary of slices 1 to 5 binds one again before `mfa-idp-trust-armed`'s claim and two after: each password, read | untainted, each |
| W292 | Once `mfa-records-armed` is read, a stolen three-day-old bearer of a super-admin resets an unenrolled account, which asks no `platform` step-up, while its owner enrols a TOTP between the reset's read and its commit: the reset; the TOTP | conflict, its retry reading the TOTP; kept |
| W293 | A declared password A leaked, rotated to B, the operator enrolled on B; the ring rotated from `k1` to `k2`, the re-seal tool run and the B-era codes regenerated: `k1` retirable; `k1` retired, A declared again: the reconcile; the stored password; the B-era factor; A's leaker's enrolment. The current verifier under a key the ring no longer holds, the replaced ones opening: A declared again | yes; refused; B; kept; refused. Refused |
| W294 | An enrolled declared administrator whose operator changed the password to B in a session, then declared B and restarted, its verifier naming A: the boot; the operator's TOTP; its enrolment on B; then B leaked, its mailbox's reset and the next boot: the reconcile; the new TOTP; B's leaker at the platform. A bare declared administrator its mailbox reset to the declared value, anchored `mail`: the next boot; the declared password's enrolment | a rotation, written; removed; met; written; kept; challenged. Written; met |
| W295 | Born before `mfa-records-armed`, its mailbox's reset before the step; the step applied, a pod's committed read failing and the primary's own entry answering: protected; the mailbox's enrolment on its password. A pod's marking whose read precedes the operator's enrolment and password change, its commit after: the marking; the operator's password and TOTP at the platform | yes; refused. Conflict, nothing written; full |
| W296 | With no password declared, an administrator that rotated the bootstrap's temporary password before `mfa-records-armed`, the step then read: protected; its sign-in at the platform; its enrolment on its password | yes; full; met |
| W297 | `p` turned off and `q` re-pointed by an enrolled org admin, `p` and `q` a member's only sources, each read before either writes: both read; the flag-off's write; the re-point's; the member | met, met; done; refused; protected |
| W298 | With no password declared, an administrator born pending before `mfa-records-armed` rotates its temporary password at its first login, then the step is read: its sign-in; its enrolment on its own password | full; met |
| W300 | `p` turned off and `q` deleted by an enrolled org admin, `p` and `q` a member's only sources, each read before either writes: the flag-off's read; the deletion; the flag-off's write; the member; its mailbox's reset. The deletion read first: its read; the flag-off; the deletion's write; the member | met; done; refused; protected; `mail`. Met; done; refused; protected |
| W301 | `p` turned off and `q` re-pointed in one request by an enrolled org admin, `p` and `q` a member's only sources, each read before either writes: the flag-off's read; the re-point; the flag-off's write; the member | met; done; refused; protected |
| W302 | A TOTP enrolled under `k1`, its first recovery-code batch issued; `k2` made current and the re-seal tool run: the seed's key; `k1` retirable; the owner regenerates its codes; `k1` retirable; `k1` retired: the password and the TOTP; the password and a new code | `k2`; no; done; yes; full; full |
| W303 | `mfa-records-armed` claimed, its apply interrupted before it reached the roles: the apply; a super-admin from before slice 1 resets another account; a boot reconciles the declared administrator, its role from before slice 1, a Google link kept: its write; the link; an older binary's grant after the claim whose audit row was lost: the role | applying; done; none; kept; unset |
| W304 | A TOTP a binary lacking `mfa-webauthn-armed` wrote, its writer's clock stamping it three, then seven, minutes before the step's claim | never held; held |
| W305 | A slice-3 binary — the boot race, the hatch — writes a TOTP before `mfa-step-up-armed`'s claim, then a password and a TOTP after it: the password's anchors; the later TOTP; the earlier one | `mail`; never held; held |
| W306 | Flagged `p`, asserting no `auth_time`, an account `p` alone protects: its first enrolment in a session its password opened, `p` re-proven there; in a session `p` opened, its password re-proven there | refused; met |
| W400 | No password declared, an administrator born `pending_password_change` before `mfa-records-armed`; the step applied and the offline reset run; a census, then a re-apply that dies between its claim's swap and its acknowledgement: the re-apply; a boot whose committed read fails: its re-issue; the offline reset's password; a pod booted then, its read falling back | applying; none; still stored; armed |
| W401 | `mfa-records-armed`'s `--apply`, then each `--resume`, under steady sign-ups, one a minute, by writers whose clocks run four minutes slow, every third an older binary's with no anchor field: the outcome; its attempt; every record migrated. Claimed and acknowledged, the apply interrupted, the last record lacking `mfa-records-v1` gone three minutes: the `--resume`; the claim not acknowledged: the `--resume` | applied; the first; yes. Applied; refused before its swap |
| W403 | A declared administrator rotated from A to B, enrolled on B, whose operator changes the password back to A in a session and declares A: the boot; its TOTP; A's leaker at the platform. An enrolled declared administrator whose operator changed the password to B in a session and declared B, disabled meanwhile, its verifier naming A: the boot; its TOTP; its status | refused, logged at error; kept; challenged. A rotation, written; removed; active |
| W404 | `mfa-records-armed` claimed, its apply interrupted: a super-admin from before slice 1 signs in, its login stamp moving `updated_at`: its role; its reset of another account. An older binary's grant after the claim, the apply then resumed to its end: the resume; that role | set; done. Applied; unset |
| W405 | An enrolled declared administrator holding a token pinned to its team; its mailbox's reset, then the next boot: the token's use; its re-enable; its regeneration; a new token's mint | refused; refused, 409; refused, 409; done |
| W500 | Flagged `p`, asserting no `auth_time`, an account `p` alone protects: its first enrolment in a session `p` opened three days ago, its bearer stolen, the password re-proven there; in a session `p` opened now, the password re-proven there | refused; met |
| W502 | `x`, a super-admin at `mfa-records-armed`'s claim, revoked by a super-admin through its `platform` step-up, then set again by an older binary; `y`, a super-admin at the claim no slice-1 writer touched, revoked then set again by an older binary: the revocation; `x`'s role; `y`'s role | done; unset; set |
| W503 | A WebAuthn second factor and a passkey sealed under `k1`; `k2` made current and the codes regenerated under it: `k1` retirable before the re-seal tool runs; after it; `k1` retired: the password and the WebAuthn key; the passkey | no; yes; full; full |
| W602 | A member's two sources, its links to flagged `p` and `q`; an enrolled org admin turns `q` off, read before the member unlinks `p` on that link's fresh proof, written after: the unlink; the flag-off's write; the member | done; refused; protected |
| W603 | Slice 1 deployed, `mfa-records-armed` not claimed: a super-admin from before slice 1, its role; its administrator's reset of another account; the declared administrator from before slice 1, its password aligned: its boot | set; done; nothing written |
| W701 | A super-admin from before slice 1; the records step's role snapshot unacknowledged by a majority: the apply; the role, a failover after it. Acknowledged: the apply; the role | refused before the claim; set. Applied; set |
| W702 | `mfa-records-armed` applied, the declared administrator enrolled, its TOTP, codes and verifier under `k1`, `k2` made current: a binary of slice P's report; the current binary's, before the re-seal tool; after it, the codes regenerated. A declared administrator holding none, its verifier alone under `k1`: the current report, before the re-seal; after it | refused; not retirable; retirable. Not retirable; retirable |
| W703 | The ledger recording `mfa-records-armed`'s census, not its apply, the fleet back on slice P, the bootstrap's verifier under `k1`: a binary of slice P's report. Slice 1 deployed and dormant, the ledger recording none of its steps, a live server's key check naming `mfa-records-v1`: the same report; `--apply` | refused. Refused; refused |
| W704 | A WebAuthn second factor and a passkey sealed under `k1`, `k1` retired before the re-seal tool ran: the passkey's sign-in; the password and the WebAuthn key | refused; restricted |
| W705 | `p` and `q` flagged, neither asserting `auth_time`, an account they alone protect: a first enrolment in a session `p`, `q` or the password opened, every credential re-proven there; the administrator's reset; the enrolment on its temporary password | refused, each; done; met |
| W706 | Sign-ups through the three minutes between `--census` and `--apply`, then through the apply: the outcome; its attempt; every record migrated. The last record lacking `mfa-records-v1` gone three minutes: the census; the `--apply` | applied; the first; yes. Censused; refused before the claim |
| W803 | Slice 1 dormant: `x`, a super-admin a slice-1 writer revoked through a `platform` step-up, set again by an older binary before the hook's snapshot: the revocation; `x`'s role; the claim; `x`'s role | done; unset; applied; unset |
| W806 | A member's sources, its sign-up link to flagged `q` and a TOTP; an enrolled org admin turns `q` off, read before the member removes its TOTP, written after: the removal; the flag-off's write; the member | done; refused; protected |
| W807 | The same, the second source a link to flagged `p` a session wrote, which the member's sign-out everywhere removes on `p`'s fresh proof: the sign-out; the link; the flag-off's write; the member | done; gone; refused; protected |
| W808 | The same, the second source a batch left with one code, which the member's sign-in consumes: the batch; the flag-off's write; the member | gone; refused; protected |
| W809 | The declared administrator, no password declared, enrolled, removes its TOTP then its batch: protected; its mailbox's reset, the password's anchors; after the next boot, the mailbox's sign-in at the platform; its enrolment | yes; `mail`; restricted; refused |
| W810 | Flagged `p` asserting no `auth_time`, an account `p` alone protects, in a session `p` opened now, the password re-proven there: the first enrolment's proofs; the unlink of `p`. Opened three days ago: the same | met; refused. Not met; refused |
| W900 | Before slice 1, the declared administrator's own session changed its password to B and the operator declared B; slice 1's first boot, aligned, records its verifier; `mfa-records-armed` then read: the boot; the sign-in on B; its enrolment | nothing written; full; met |
| W901 | Slice 1 rolling out, `mfa-records-armed` not claimed: a super-admin revokes z through its `platform` step-up, then an older binary of the rollout sets z again: the revocation; z's role; z's role once the step is applied | done; unset; unset |
| W1000 | A, which a verifier the bootstrap replaced verifies, stored with no act in flight — its owner set A again after a completed rotation, the declaration removed —, the step's marking designating it blind; A's leaker, signed in before the step's read, changes it to C in that lineage on A's re-proof: the change; C designated; C's sign-in at the platform; its enrolment | done; no; restricted; refused |
| W1001 | The declared administrator, no password declared, enrolled and linked to `oidc` in its session; its mailbox's reset while it is enrolled, anchored `mail`; its owner, through the link and its TOTP, removes the TOTP, then its batch through a code: the link; the removals; marked; the mailed password designated; its sign-in at the platform; its enrolment | done; done, done; yes; no; restricted; refused |
| W1002 | D declared, an aligned boot; the re-seal tool rewrites its hash before `mfa-records-armed` is read; the step read, its marking: D designated; the sign-in on D; its enrolment. Enrolled on D, a login rehash, then its own removal of its TOTP and its batch: the same | yes; full; met. Yes; full; met |
| W1003 | No password declared, the declared administrator on its own password before `mfa-records-armed`; the step applied, no pod's read yet; an older binary of the boot race writes its password, its field naming another hash; a slice-1 boot: marked; that password designated; its sign-in at the platform; its enrolment | yes; no; restricted; refused |
| W1004 | A thief holding an account's password signs in between the owner's first enrolment's read and its commit: its request; a token it mints; the enrolment; after the commit, the thief's session | full; minted; met; revoked |
| W1200 | The declared administrator of W900, marked when `mfa-records-armed` is read, and the one of W296, no password declared, marked on its own password: a super-admin sets each `pending_password_change`; its forced rotation to C: the status change; C designated; C's sign-in; its enrolment | done; yes; full; met, each |
| W1201 | A super-admin from before slice 1, `mfa-records-armed` applied, then censused and applied again: its role after the claim; the re-claim; its role | set; applied; set |
| W1202 | A super-admin from before slice 1; two runs of `mfa-records-armed`'s `--apply`, the second's hook, which read the entry before the first's claim, writing its snapshot after that claim: the first's claim; the role | applied; set |
| W1203 | A member's sources, its sign-up link to flagged `q` and a batch of three codes; an enrolled org admin turns `q` off, read before the member removes its batch on a code's step-up, written after: the removal; the flag-off's write; the member | done; refused; protected |
| W1300 | The declared administrator, no password declared, enrolled, linked to Google in its session; it removes its TOTP then its batch, marked; its mailbox's reset; a sign-in through the link: the sign-in; its request at the team; a token it mints there | restricted; restricted; refused |
| W1302 | An unprotected account; before the email reset commits, a thief holding the old password signs in: its request; a token it mints; after the reset, its session | full; minted; revoked |
| W1303 | Before an in-session password change commits, a thief holding the old password signs in: the change; the thief's request; a token it mints; after the change, its session | done; full; minted; revoked |
| W1305 | W1000's world, A designated blind: A's leaker's sign-in at the account level; a token it mints there | restricted; refused |
| W1306 | W1000's world, A's leaker signed in before the step's read: its first enrolment on A's re-proof after the marking | refused |
| W1407 | An enrolled member whose full session a thief stole, and a copy of the bearer the member removes from; it removes its only factor: the removal; the stolen session; the copy; the member's new root | done; revoked; revoked; full |
| W1408 | A member's administrator's reset; a holder of the temporary password signs in; the forced rotation: that lineage | revoked |
| W1411 | The declared administrator, no password declared, born before `mfa-records-armed`, linked to Google in its session; a sign-in through the link and a token minted there; the step read, its marking: that lineage's request at the platform; a token it mints there; the token from before | marked; restricted; refused; refused |
| W1500 | A thief holding an unenrolled account's password starts its first enrolment with a TOTP it chose; between the enrolment's read and its commit, the administrator's reset commits: the reset; the enrolment; the thief's factor; marked; the owner's forced rotation and enrolment | done; conflict, nothing written; absent; yes; met |
| W1506 | An in-session password change whose compare-and-set loses to a sign-in's rehash of the same password: the change; the owner's session; its sign-in again; a token it mints | refused, nothing written; full; full; minted |
| W1507 | Password, TOTP and codes, a lineage open in team TL; the account removes its TOTP, then its batch: that lineage after the TOTP's removal; after the batch's; the remover's new root | full; revoked; full |
| W1700 | An enrolled member signs in and a copy of that lineage's bearer is stolen; the member changes its password in that lineage, its proofs within the maximum age: the change; the stolen copy's request; a token it mints. The same unenrolled, before `mfa-step-up-armed` | done; revoked; refused. The same |
| W1707 | An enrolled member and a token its thief minted in a full session; the administrator's reset and the owner's forced rotation: the reset; the rotation; the token on a pod that has not read `mfa-records-armed`, which enforces no marking | done; done; refused |
| W1803 | The declared administrator, no password declared, a token a binary from before slice 1 minted and one slice-1 code minted through its password before the step; `mfa-records-armed` read, its marking: each token before the step; marked; the stand-in's token; the other | allowed, each; yes; refused; allowed |
| W1900 | W1000's world, A designated with no password declared; a super-admin sets the declared administrator `pending_password_change`; A's leaker's forced rotation to C: the status change; C designated; C's sign-in at the platform; its enrolment | done; no; restricted; refused |
| W1901 | The declared administrator on A before `mfa-records-armed`, B declared and the rotation complete; its owner sets A again in a session; A declared again; the step read, its marking: the boot; designated; A's leaker's sign-in at the platform; its enrolment | refused; no; restricted; refused |
| W1902 | An unprotected account, a session a thief opened on the old password; the email reset dies right after its commit: the thief's session | revoked |
| W1903 | An email reset dies right after its commit; the same link presented again: the first reset; the second | done; refused |
| W1904 | An enrolled member; the administrator's reset dies right after its commit: marked; the temporary password designated; its TOTP | yes; yes; removed |
| W1905 | An enrolled member; the offline reset dies right after its commit: marked; its TOTP | yes; removed |
| W1906 | An unenrolled member, a session a thief opened on the old password; the member's in-session password change dies right after its commit: the change; the thief's session | done; revoked |
| W1907 | An unenrolled member whose password a thief holds, the thief's session and a token it minted; the owner's first enrolment dies right after its commit: the enrolment; the thief's session; its token | met; revoked; refused |
| W1908 | Nothing armed; the declared administrator on a leaked password, a leaker's session and a token it minted; a new password declared, the reconcile dies right after its commit: the leaker's session; its token | revoked; refused |
| W1909 | An unprotected member, a session it had open; a super-admin sets it `pending_password_change`, which revokes no session (`auth_admin.go:86-91`); the forced rotation dies right after its commit: the status change; that session | done; revoked |
| W1910 | An enrolled member, another lineage open; it removes its only factor, the process dying right after the commit: that lineage | revoked |
| W1912 | An enrolled member and a token its thief minted in a full session; the administrator's reset dies right after its commit; the owner's forced rotation: the thief's token on a pod that has not read `mfa-records-armed`, which enforces no marking | refused |
| W1911 | A thief holding a copy of an unenrolled member's fresh lineage enrols its own TOTP from it; between the enrolment's read and its commit, the member signs out everywhere: the enrolment; the thief's factor; the thief's new root | conflict, nothing written; absent; none |
| W2000 | A thief holding a copy of an unenrolled member's fresh lineage holds its first enrolment's request past its checks; the member signs out everywhere from its own session; the request then reaches the enrolment's reads: the enrolment; the thief's factor; the thief's new root; the member's password sign-in | refused, nothing written; absent; none; full |
| W2001 | A thief holding an unenrolled member's password: its first enrolment's request passes its checks on a fresh proof of the password; the owner's email reset commits before the enrolment's reads: the enrolment; the thief's factor; the owner's sign-in on its reset's password; the thief's new root | refused; absent; full; none |
| W2002 | A thief holding a copy of a super-admin's fresh platform lineage resets an enrolled member; the super-admin signs out everywhere while the reset's request is held past its checks; then, in another run, between the reset's read and its commit: each reset; the member's TOTP after each | refused, nothing written; kept. Conflict, nothing written; kept |
| W2003 | A thief holding an unenrolled member's password signs in while the member's first enrolment commits, after the gate read the factors and before the sign-in's stamp; again with its generation read on the primary after the commit and its factors where a lagging secondary still holds the account without the enrolment: each sign-in; its session's next request | full, revoked; challenged, none opened |
| W2004 | A thief holding a copy of an enrolled member's fresh lineage mints a token, then another that lands after the member's sign-out everywhere read the account and before its raise: the second mint; each token after the sign-out | done; refused, refused |
| W2005 | An unenrolled member links GitHub in its session, then makes its first enrolment from that session; a copy of that session's retired refresh token presented after it: the links that reuse revocation removes; the GitHub link; the member's new root | none; kept; full |
| W2006 | A thief holding a copy of an enrolled member's fresh lineage holds a request writing its own TOTP past its checks; the member signs out everywhere: the write; the thief's factor | refused; absent |
| W2007 | A thief holding a copy of an enrolled member's fresh lineage holds a request removing the member's only TOTP past its checks; the member signs out everywhere: the removal; the member's TOTP; the thief's new root | refused; kept; none |
| W2008 | The declared password A leaked, its leaker signed in on A, designated, holding its first enrolment's request past its checks; the operator declares B and a boot rotates: the rotation; the enrolment; the leaker's factor; its new root; the operator's sign-in on B at the account level; its enrolment | done; refused; absent; none; restricted; done |
| W2009 | Each request held past its checks until the access token it carries expires, nothing else moving: an unenrolled member's first enrolment; an enrolled member's write of a second TOTP; its removal of its only TOTP; an account with no password unlinking one of its two providers; a super-admin's reset of an enrolled member: each act; what it would have written or removed | refused; absent. Refused; absent. Refused; kept. Refused; kept. Refused; kept |
| W2100 | The declared administrator on D, its mailbox's reset to X before `mfa-records-armed`; the step read, the pod's marking finds no password it may designate; a super-admin sets it `pending_password_change`, and the operator's forced rotation sets D; the next boot: the pod's designation; the boot's; the operator's enrolment on D | none; D; met |
| W2101 | Before `mfa-step-up-armed`, an account with no password signing in through Google and GitHub, nothing protecting it: it unlinks Google in a session GitHub opened and, between that unlink's read and its commit, GitHub in a session Google opened: the Google unlink; the GitHub one; Google kept; a sign-in through Google | conflict, nothing written; done; yes; full |
| W2102 | W1911's thief and member, the sign-out everywhere committing once the enrolment's step-up is judged, before its transaction: the enrolment; the thief's factor; the thief's new root | refused, nothing written; absent; none |
| W2103 | W1500's thief, the administrator's reset committing once the thief's enrolment's step-up is judged, before its transaction: the reset; the enrolment; the planted factor; marked; the thief's new root | done; refused, nothing written; absent; yes; none |
| W2104 | Once `mfa-records-armed` is read, a stolen three-day-old bearer of a super-admin resets an unenrolled account, which asks no `platform` step-up; its owner enrols a TOTP once the reset's admission is judged, before its transaction, the bearer still standing: the reset; the TOTP | conflict, nothing written; kept |
| W2105 | A thief holding a copy of an unenrolled member's fresh lineage enrols its own TOTP from it; between the enrolment's read and its commit, the member's client presents that lineage's refresh token again, a reuse: the enrolment; the thief's factor; the thief's new root | conflict, nothing written; absent; none |
| W2200 | A thief holding a copy of a super-admin's fresh platform lineage holds past its checks, the super-admin signing out everywhere meanwhile: a per-user exemption for its own account; the removal of the platform's `super_admin` requirement; lifting the `credentials` maximum age; naming `symmetric` broken; another super-admin's erasure; org X's deletion: each act; its effect | refused, nothing written, each |
| W2201 | The same through org X's owner's lineage: its own account promoted owner; its address invited as admin; `q`'s flag turned on; `p`'s flag turned off | refused, nothing written, each |
| W2202 | Held past its checks: a token's mint, its owner signing out everywhere, or enrolling first from another session; a token's regeneration, its owner signing out everywhere; a super-admin's grant of the platform role to the thief's account, its disable of another super-admin, its change of that one's address, the super-admin signing out everywhere: each act; its effect | refused, nothing written, each |
| W2203 | A thief's held first enrolment while an administrator erases the account: the enrolment; its factor. An administrator disables an enrolled member a thief holds a copy of and a token from: the copy's next request; the token. A thief's mint held past an administrator's erasure of the account, which no version guards: a token | refused; absent. Revoked; refused. None minted |
| W2204 | An attacker holding M's password and a TOTP it planted regenerates M's codes between the read and the commit of M's sign-out everywhere, then of an administrator's disable of M: each raise; the attacker's session. Then the administrator's reset of the disabled M: the reset; the planted TOTP; M's status | committed, revoked; committed, revoked; reset, removed, disabled |
| W2205 | The declared administrator on D before `mfa-records-armed`; its mailbox's thief resets it to X and signs in; a slice-P boot installs D, the thief signing in on X between its pass before and its write, and dies before its pass after; the next boot runs slice 1, D aligned: the thief's session; a token it mints; the mark | revoked; refused; cleared |
| W2206 | A member's session after its sign-out everywhere asks an `account_security` step-up with a fresh TOTP; a super-admin's, after its own, a `platform` one | neither met |
| W2207 | A thief holding a copy of an unenrolled member's session and a token from it; the member's first enrolment commits while a lagging secondary still holds the account as before: the thief's next request; the token | revoked; refused |
| W2208 | An enrolled member's bearer copied; the member steps up with a fresh TOTP: the copy's next request; its write of a TOTP; the member's next request | revoked; refused; full |
| W2209 | Each request of a super-admin held past its checks until its access token expires, its version not moving: granting the platform role to an account; revoking another super-admin's role; disabling it; moving its address; erasing it: each act; what it would have written | refused, nothing written, each |
| W2300 | A thief holding a copy of a super-admin's fresh platform lineage; the super-admin signs out everywhere while each request is held past its checks: the platform role granted to the thief's own account; another super-admin's role revoked; its disable; a disabled one re-enabled; its address moved to the thief's mailbox; its erasure. Then the sign-out between the grant's read and its commit: the grant. Then that super-admin's own email reset between an administrator's address change's read and its commit: the change | refused, nothing written, each. Conflict, nothing written. Conflict, nothing written |
| W2301 | A thief holding a copy of an unenrolled member's fresh lineage holds its first enrolment's request past its checks while the member signs that session out; then, in another run, the member signs that session out between the enrolment's read and its commit; then a thief's mint held while the member signs that session out, which no version guards: each enrolment; the thief's factor; the thief's new root; the token | refused; absent; none. Conflict; absent; none. None minted |
| W2302 | W261's account, its link to flagged `p` its only protection: a thief holding a copy of a super-admin's fresh lineage turns `p`'s flag off, the super-admin signing out everywhere between the request's checks and its write; then re-points `p`, the sign-out landing once its step-up is judged: each act; `p` flagged; the account protected | refused; yes; yes, each |
| W2401 | M's first enrolment while a thief holding a copy of M's lineage invites an account between its read and its commit; an administrator's reset of enrolled M, whose password a thief holds with a TOTP it planted, the thief's session inviting between the reset's read and its commit; a super-admin's disable of an account while a copy of its own lineage moves an ordinary account's address between the disable's read and its commit; then super-admin S's request held past its checks while super-admin B revokes S's role: the `super_admin` requirement's removal, a per-user exemption, org X's deletion, S's grant of the role, S's reset of a member; then S's role revoked between the read and the commit of S's grant, then of S's reset: each act; its effect | met, enrolled; committed, the TOTP removed; committed, disabled; refused, nothing written, each; conflict, nothing written, each |
| W2402 | An arbiter set whose secondary is down; a super-admin resets M, whose password a thief holds with a TOTP it planted: the answer, what it shows; its retry presenting the act's id; a failover to the secondary: the TOTP, the retry; the set whole, the reset again: its answer, what it shows, its retry, the TOTP | `credential_not_durable`, nothing; `credential_not_durable`; back, absent; done, the temporary password, done, removed |
| W2403 | An arbiter set whose secondary is down; a thief holds a copy of M's session and a token minted from it; M signs out everywhere: the answer; the copy; the log; the metric; after a failover to the secondary; after the operator's replay makes the logged removal again: the copy, the token. M revokes the stolen token alone: the answer; the token after the failover; after the replay | applied, not yet durable; revoked; one entry, M's sign-out everywhere; one; standing; revoked, refused. Applied, not yet durable; allowed; refused |
| W2404 | A thief holding a copy of an enrolled org admin's fresh lineage starts a forge connection's connect on its team; the admin signs out everywhere; the thief's browser completes the callback: the callback, a stored connection. The admin's own flow, completed while it stands. The thief's flow while the admin changes its password in its own session, which moves no standing stamp: the callback, a stored connection | refused, none. Written. Refused, none |
| W2405 | An attacker holds M's password, a TOTP it planted and its session's retired refresh token, whose first presentation revoked that lineage; a super-admin disables M, resets it and re-enables it into its forced rotation, the attacker presenting the token between each act's read and its commit: the disable, the reset, the TOTP, the re-enabling, the status; the same with the lineage ended by the disable alone; an unenrolled member's first enrolment while a thief presents again the retired token of the member's other, revoked lineage between the enrolment's read and its commit: the enrolment, its factor; a lineage signed out that wrote a link, its token presented: the links removed, the link, the standing stamp | each committed, the TOTP removed, `pending_password_change`, each run; met, enrolled; one, gone, moved |
| W2406 | A, a member of team TX, starts a forge connection's connect; B, an owner, demotes A before the callback, A's lineage still standing: the demotion; the callback; a stored connection. A's own flow, no role write: the callback | done; refused; none. Written |
| W2500 | W1004's thief, holding an unenrolled owner's password, signs in and invites an account into the owner's team between the owner's first enrolment's read and its commit: the invitation; the enrolment; the thief's session after the commit | done; met; revoked |
| W2501 | A thief holding a copy of a team owner's fresh lineage starts a forge connection's flow; the owner signs out everywhere before the flow's callback: the flow started; the connection. The owner's own flow, no raise: the connection | yes; none written. Written |
| W2600 | Owner A of team TL mints a token pinned to TL; a thief holds it: the token's invitation, admitted while it stood, held past its checks while A revokes the token; the same while A signs out everywhere; A's browser session that minted it signed out, then the token's invitation; A's password changed in another session, then the token's invitation; A revoking the token inside the standing helper's transaction, after its reads: the invitation, the seat | admitted, refused, no seat; admitted, refused, no seat; allowed, written; allowed, written; refused, no seat |
| W2601 | W149's account, its links to Google and GitHub written by one lineage: that lineage's retired token presented, then presented again: what each removes, the stamp; the owner's first enrolment while the token is presented again between its read and its commit: the enrolment, its factor | GitHub's link, Google's kept; nothing, unmoved; met, enrolled |
| W2602 | A thief holding a copy of super-admin S's fresh lineage removes the `super_admin` requirement, S signing out everywhere after the helper's reads and before its commit; S's exemption of a member, super-admin B revoking S's role there; A's own invitation during a forge flow it started, then the callback: each write; its effect | refused, the requirement set; refused, not exempt; written, the callback written |
| W2603 | The residual (Consequences): W2403's set, M signs out everywhere and a failover to the secondary follows: the thief's copy; its invitation of the thief's own account as admin of M's team; M's own sign-in in that window; after the operator's replay: the copy, the thief's seat, a sign-in M makes after the replay | standing; done; standing; revoked, admin, standing |
| W2604 | W2402's set: a super-admin's reset of M answered `credential_not_durable` with its id; that id presented for M's erasure; the reset's own retry; the set whole: the same two | `idempotency_key_mismatch`; `credential_not_durable`; `idempotency_key_mismatch`, done |
| W2605 | A starts a forge connection's connect on team TX; a super-admin sets A `pending_password_change` before the callback: the status change; the callback; a stored connection. A's own flow, no status change: the callback | done; refused; none. Written |
| W2606 | A thief holding a copy of org admin A's fresh lineage starts a forge connection's connect on team TX; A steps up before the callback, its own client moving to the new lineage: the callback, a stored connection. A's own flow, then its own step-up before the callback: the callback. A's own flow, no step-up: the callback | refused, none. Refused. Written |
| W2700 | A thief holding a stolen three-day-old bearer of super-admin S; unenrolled member V, which asks no platform step-up; super-admin B grants V the platform role: S's reset of V, the grant between its admission and its transaction; V's password; V's status. The reset with the grant before its admission. S's address change of V, the grant inside its transaction; V's address. S's disable of V, the grant inside its transaction; V's status | conflict; unchanged; active. Refused. Conflict; unchanged. Conflict; active |
| W2800 | An attacker holds M's password, a TOTP it planted and its own session's refresh token; a super-admin disables M, resets it and sets it `pending_password_change`, the attacker presenting that token at the sign-out route between each act's read and its commit, once with its lineage signed out by itself before, once ended by the disable alone: the disable; the reset; the planted TOTP; the status change; M's status. An unenrolled member signs out a session whose copy a thief holds, opens another and enrols while the thief presents the copy's token at the sign-out route: the stamp one presentation moves; the enrolment; its factor. A disabled account disabled again: the answer; its stamp and generation | done; done; removed; done; `pending_password_change` (both runs). 0; enrolled; held. Done; unmoved |
| W2801 | An arbiter set, its secondary down: owner A of TL removes the thief's account X, seated as admin, and withdraws the invitation of the thief's account Y: the answers; on the primary: X's seat, Y's invitation; the log; a failover to the secondary: X's seat, Y's acceptance, Y's seat; the set whole and the operator's replay made: X's seat, Y's seat | applied, not yet durable (both); none, withdrawn; the removal, the withdrawal; seated, accepted, seated; none, seated |
| W2803 | A super-admin resets M; an arbiter set, its secondary down: M's forced rotation to P1, answered `credential_not_durable` with its id; the set whole: the id presented with P2; with P1; M's password | `idempotency_key_mismatch`; done; P1 |
| W2804 | Org L's owner A holds a token pinned to TL; a super-admin resets member V of TL, A's token rewriting V's org role between the reset's admission and its transaction: the reset; V's status. The super-admin's address change of V, the same inside its transaction: the change; V's address. Super-admin B grants V the platform role after the reset's admission: the reset | done; `pending_password_change`. Done; the new address. Conflict |
| W2903 | W2402's set: a super-admin's reset of member M answered `credential_not_durable` with its id; that id presented for the same super-admin's reset of member N | `idempotency_key_mismatch` |
| W3000 | Org L's owner A holds a token pinned to TL; V, a member of TL and of TY in org Y, starts three forge connections' connects on TY, A's token rewriting V's role in L during each: the callbacks. Org Y's owner B rewrites V's role in Y during V's next flow on TY: its callback | written, each. Refused |
| W3001 | Owner A of TL mints a token pinned to TL whose plaintext a thief holds; A disables it, then revokes it: A's re-enabling of it; its next request. A revokes the revoked token again, then disables it: its row each time. A second token disabled twice: its row after the second | refused (409); refused. Unmoved, unmoved. Unmoved |
| W3002 | A super-admin resets member V, whose password a thief holds, the thief signing a session of V in and out between the reset's admission and its transaction: the reset; V's status. The super-admin's address change of V, the same inside its transaction: the change; V's address | done; `pending_password_change`. Done; the new address |
| W3003 | A primary-secondary-arbiter set; a set of three data-bearing members: each boot | warns, boots; boots |
| W3004 | The platform policy lifts the `credentials` maximum age for automation; owner A of TX mints a token pinned to TX, which starts a forge connection's connect on TX; A signs its browser session out before the callback: the callback; the token's gated write. The token starts another; a super-admin sets A `pending_password_change` before its callback: the callback | written; written. Refused |

Each reversal of a rule below turns the rows it names red:

| Reversal | Red rows |
|---|---|
| a token is refused whenever its owner holds no held factor | W130, W150, W249, W1803 |
| a level that sets a category minimum refuses what it refuses | W134 |
| an exemption lifts the platform's super_admin requirement | W135 |
| an org's own on_risk setting applies | W136 |
| a session that skipped the held factor under on_risk lands anywhere | W136 |
| the first enrolment leaves the account's other lineages open | W137, W161, W215, W243, W1004, W1907, W2003, W2005, W2202, W2207, W2500 |
| otp stands for a second factor | W138 |
| required_amr's sets are all required together | W138 |
| an issuer family's own amr values count for every issuer | W78, W153 |
| an amr value outside the allow-list counts | W78, W138, W153 |
| a sign-in that upgrades only a team grant records no anchor | W139 |
| a narrowed algorithm or transport stops counting at once | W140, W250 |
| enrolment ignores the levels that set a step-up category's minimum | W116 |
| a level counts a factor whatever its algorithm and enrolment transport | W117, W131, W140, W195, W250 |
| the levels' requirements merge into the strongest, judged under the org's trust | W39, W119 |
| a required_amr naming first-factor methods alone stands for the second factor | W78, W106, W138, W145, W153, W156, W158 |
| pods arm a slice only once its step is applied, not from its apply record | W103, W303, W404 |
| a pod booted with --skip-migration-floor serves before a ledger read succeeds | W120, W168 |
| the administrator's factor reset ships with slice 3 | W121 |
| a key or secret edited by id through /api/me lands on the account level | W122 |
| a super-admin's step-in switch signs an admin role | W123 |
| a token that pins none is minted at the account level | W124 |
| any owner re-enables a token that pins none | W124 |
| the first enrolment issues no recovery-code batch | W66, W100, W232, W234, W254, W263, W282, W302, W809, W1001, W1002, W1300 |
| a recovery code proven in a step-up stays usable | W114 |
| a held passkey is no held factor beside a mailed primary | W113 |
| an account whose only protection is a passkey no longer held signs in on its password alone | W112 |
| a flag turned on before mfa-step-up-armed asks only the chokepoint | W109 |
| an act no step-up met ends a protection on its session's proofs | W110, W125, W144, W239, W252, W257, W285 |
| an administrator's disable ends the protection its removed links gave | W111 |
| a member of an org changes its providers | W85, W102, W123, W192 |
| the purge of a deleted org ends a protection on the deletion's proofs | W87 |
| a later step-up restores what a removal no proof authorized took from the account level | W90 |
| an account that holds a passkey and no factor owes a primary credential's proof | W94, W112 |
| the account's acts on its own factors ask nothing before step-ups are armed | W96, W109, W222, W203, W239, W275, W290 |
| a token removes a factor or issues recovery codes | W96, W240 |
| enrolment refuses a class any org of the account refuses | W97, W116, W117, W134 |
| Rule 11's restriction waits for requirements to be armed | W98 |
| the account level takes the platform's maximum age only where no org sets one | W99 |
| an account-level step-up counts classes by its orgs' refusals | W60, W116, W134, W136 |
| a mailed password that replaced a mailed one counts for that one's anchors | W40 |
| a multi-factor primary completes on an account none of whose factors is held | W100 |
| recovery_pending reads the password only | W101, W175 |
| the super-admin requirement does not bind at the account level | W101, W2008 |
| a read of the super-admin flag keeps the request's org landing | W102, W123 |
| mfa-step-up-armed applies before mfa-enforcement-armed | W103 |
| the boot floor rises when a step is applied, not when it is claimed | W103 |
| a personal key written through /api/me lands on the account level | W104, W122 |
| a token's regeneration lands on the request's own team | W105 |
| a required_amr of mfa alone stands for the second factor | W106 |
| a required_amr naming a mailbox method stands for the second factor | W106 |
| a discovery that reads another JWKS location keeps the flag | W107 |
| a boot compares the issuer, client and JWKS location only | W107 |
| a role a provider's sign-in upgrades carries no anchor | W108, W139 |
| Rule 3 judges an org act by its proofs, not the actor's grant | W89, W93, W127, W143, W157, W191, W218, W230 |
| a removal no proof authorized widens the account level | W90 |
| a primary written in a session widens the account level | W91, W147, W162, W174 |
| a boot that voids a flag ends the protection it gave unjudged | W92, W207, W259 |
| a super-admin branch inside a handler keeps the request's org landing | W71 |
| arming requirements also arms step-ups | W76, W110, W159, W290, W2101 |
| a boot under another issuer or client keeps the flag | W77, W92, W107, W207 |
| an amr counts whatever the signature class | W11, W78 |
| enrolment checks the category's minimum level | W79, W116, W134 |
| a held passkey neither arms nor answers the challenge | W80, W94, W112, W113 |
| a code stands beside a second factor the level refuses | W81, W131, W140, W250 |
| the account level takes the platform's category fields only | W82, W116 |
| enrolment ignores the account's orgs' class refusals | W82, W117 |
| the link flow's undo ends a protection unjudged | W83 |
| an email reset keeps the open sessions | W67, W84, W137, W161, W205, W242, W260, W281, W1004, W1302, W1303, W1507, W1407, W1408, W1700, W1906, W1907, W1908, W1909, W1910, W1902, W2000, W2002, W2006, W2007, W2003, W2102, W2103, W2200, W2201, W2202, W2203, W2204, W2205, W2206, W2207, W2208, W2300, W2301, W2302, W2403, W2404, W2500, W2602, W2603, W2606, W2800 |
| the GitHub-team gate's grants carry no anchor | W85, W93, W177 |
| a provider's proof is aal2 whatever its amr | W88 |
| a provider's deletion ends the protection it gave unjudged | W70, W89 |
| a role change sheds the changed grant's anchors | W69, W93, W108, W139, W127, W142, W143 |
| a grant provisioned through an org's provider carries no anchor | W69 |
| a mailed reset drops the password it replaced from the account level | W64, W91, W198, W213, W231 |
| any untainted act on a linked account ends a sticky protection | W65, W66 |
| a tainted act that leaves another source of protection marks nothing | W66 |
| a reuse revocation's removal ends a protection unjudged | W67, W233, W251 |
| a link that carries mail protects the account | W68 |
| re-anchoring replaces anchors instead of removing | W02, W07, W18, W91, W226 |
| a link sheds its own provider's anchor | W07, W16, W68, W90, W91, W113, W144, W146, W162, W170, W226 |
| the account level trusts mail and mailed primaries | W05, W26, W40, W206, W213, W214, W217 |
| an email reset always records mail | W06, W08, W42, W68, W69, W86, W213, W227, W236, W275, W278, W283, W2100 |
| an email reset never records mail | W05, W12, W14, W18, W19, W21, W26, W28, W29, W40, W41, W42, W43, W47, W49, W65, W66, W67, W70, W83, W87, W89, W92, W93, W110, W111, W127, W143, W199, W207, W213, W216, W218, W225, W230, W256, W264, W280, W284, W286, W294, W300, W809, W1001 |
| an org trusts its provider only under the flag | W04, W16, W18, W20, W23, W32, W39, W42, W70, W71, W104, W122 |
| a multi-factor primary skips the held factor anywhere | W33, W64, W90, W91, W129, W144, W198, W216, W226 |
| a step-up proof need not count anywhere | W27, W46, W71, W102, W123, W124, W147, W174, W198, W199, W213, W214, W217 |
| a step-up counts proofs of the provider it changes | W25, W40, W224, W233 |
| an auto-link records no mail | W15, W16, W63, W68, W101, W159 |
| a first factor on any primary credential | W27, W147, W174, W198, W199, W213, W214, W217 |
| a token meets a category with a maximum age | W22, W62, W102, W110 |
| a refresh judges the scope the lineage last held | W35 |
| incomparable candidates: the first wins | W20 |
| a re-anchoring lands on a replaced credential | W21 |
| an email OTP pairs with a mail proof | W36 |
| recovery codes alone stand for the second factor | W37, W55, W81, W131, W140, W150, W180, W250 |
| an account holding no held factor is locked out | W19, W38, W48, W52, W98, W112, W152, W165, W208, W234, W704 |
| a held credential's withdrawn class counts nowhere | W38, W50, W54 |
| a platform-set org-role requirement judged under the org's trust | W39, W119 |
| protection ends however it is lost | W42, W43, W47, W65, W66, W67, W70, W83, W87, W89, W92, W93, W110, W111, W127, W143, W157, W170, W191, W207, W213, W214, W216, W217, W218, W225, W230, W233, W256, W259 |
| an unlink counts proofs of the provider it removes | W40, W224, W233 |
| re-pointing a provider keeps its flag | W11, W44 |
| a role grant carries no anchor | W45, W69, W89, W93, W108, W139, W126, W141, W142, W146, W155, W157, W173, W177, W178, W200, W201 |
| a platform step-up counts proofs at the account level | W46, W71, W102, W123, W124 |
| a mailed primary completes alone on a protected account | W05, W40, W206 |
| an account with no held factor keeps its open sessions | W48, W98, W100, W112 |
| the mailbox is not held where the org allows the email OTP | W51 |
| the offline reset writes no temporary password | W49 |
| editing mfa_policies carries no category | W62 |
| a recovery code stands beside any recorded second factor | W55, W81, W131, W140, W150, W180, W250 |
| a step-up ignores the category's minimum level | W59, W88, W105, W116 |
| the account level imports an org's class refusals | W60, W81 |
| requirements and step-ups apply before their steps are armed | W61, W76, W110, W125, W126, W141, W144, W159, W167, W239, W252, W257, W275, W284, W285, W290, W298, W296, W809, W900, W1000, W1001, W1002, W1200, W1300, W1411, W1908, W1803, W2101 |
| a provider proof without auth_time meets any maximum age | W56, W275 |
| a token signs out everywhere | W57 |
| sign out everywhere removes session-written links with no step-up | W57 |
| a step-up leaves the links on the replaced lineage | W58 |
| a reuse of a lineage a step-up retired removes its links | W58 |
| a withdrawn passkey is never held | W50 |
| a proof the session already holds re-anchors | W63 |
| a lineage a mailed primary opened turns full at its next request | W47 |
| a session opened before slice 1 writes untainted | W125, W141, W167, W173, W190, W192, W200 |
| the migration records no anchor on an org grant | W127, W142, W143, W148, W155, W157, W178, W191 |
| a write made before its category is armed records no proof | W125, W126, W141, W146, W167, W173, W200 |
| a write made through a token records no proof | W126, W141, W146, W173, W200 |
| a link a session wrote before slice 1 records its own provider only | W128 |
| an administrator disable widens the account level | W129 |
| the migration ignores the granter of a grant written before slice 1 | W157, W178 |
| an unconfirmed link is multi-factor outside Rule 11's skip | W158 |
| a removal no proof authorized keeps what a left-out mail primary carries | W159 |
| a pinless token the first enrolment disabled stays refused once re-enabled | W160 |
| a disabled token passes Use | W160 |
| the first enrolment revokes the lineage that enrols | W161, W2005 |
| a link a session wrote before slice 1 counts at the account level for every anchor it records | W147, W162 |
| a class named broken binds at once for every account | W150 |
| the deployment-level Google or GitHub connector is flagged | W219, W235 |
| a first enrolment on an account a flagged link protects needs no proof of that link | W145, W158, W162, W220, W227, W232, W233, W251, W255, W258, W259, W272, W306, W500, W705, W810 |
| a deadline the level's own lowering cleared is taken back | W221 |
| a stronger minimum set within one grace of a clearing takes back the old date | W221, W245 |
| a date taken back restores the minimum remembered with it | W221 |
| a sign-out everywhere that removes a needed link is no own act | W210 |
| the administrator's reset of an unenrolled super-admin asks no platform step-up | W222, W2700 |
| granting the platform role asks no platform step-up before arming | W222, W239, W240, W275, W2202, W2300, W2209, W2401 |
| the administrator's address change of a super-admin asks no platform step-up | W222, W240, W2202, W2300, W2209 |
| a platform role set without its annotation reads as set | W222, W229, W237, W268, W303, W404, W502, W803, W901 |
| a deadline stops remembering minimums once its date has passed | W223 |
| a deadline set again within one grace of its clearing takes a fresh date | W209, W245, W247 |
| the own act from a level the account met only marks what it lost | W211 |
| unlinking a link the account needed is no own act | W210 |
| a policy edit that lowers nothing clears a deadline | W212 |
| a lowering clears the deadline while another requirement of the level still fails | W212 |
| a later slice's step claims before mfa-step-up-armed | W208 |
| a flag is turned on before slice 6's step is read | W208 |
| a WebAuthn key enrols before slice 7's step is read | W208 |
| a passkey registers before slice 8's step is read | W208 |
| a binary reads a factor of a kind it does not know as absent | W208 |
| an armed server never re-reads the registry | W196 |
| the administrator's reset before mfa-records-armed removes factors and protects | W172, W249 |
| a pod booted without the hatch is known from its floor read | W168 |
| from slice 3 on, an unknown pod serves while slice 3's step is not applied | W168 |
| a level below the platform names a class broken | W194 |
| the at-once restriction sets the level's deadline to now | W73, W150, W180, W197 |
| a level's own policy edit clears another level's deadline | W179 |
| an enrolment accepts a class the platform does not accept | W184 |
| after the claim, the registry is not read again | W196 |
| a level binds an account that meets it only from its deadline | W171, W244 |
| a level restricts an account failing it before its deadline | W34, W46, W71, W123, W136, W150, W164, W171, W180, W195, W197, W244, W251, W260, W290 |
| a withdrawal cuts a running grace | W72 |
| a raise gives an account already failing its level a fresh deadline | W74, W75, W95, W118, W132, W179, W212, W223 |
| an email OTP never counts, even where the org allows it | W01, W36, W51 |
| a provider proof without auth_time proves no first enrolment | W03, W25, W56, W85, W90, W91, W93, W127, W128, W129, W143, W144, W162, W219, W177, W191, W216, W226, W2601 |
| an org's provider counts for the platform | W07, W09, W27, W39, W46, W71, W101, W102, W119, W123, W124, W147, W174, W198, W199, W248 |
| a flagged provider without required_amr stands for the second factor | W10 |
| a lineage that skipped the held factor under on_risk owes it after proving it | W136 |
| a category minimum its setting level cannot meet binds the account level | W151, W246 |
| a factor stays held past the platform narrowing's hold date | W152, W165 |
| a token the first enrolment disabled stays refused once re-enabled | W137, W243 |
| the migration ignores the account's audited sign-ins | W147, W174 |
| a team grant an SSO sign-in wrote records every provider of its org | W148 |
| a push stands for the second factor | W153 |
| a lone possession value stands where no user verification is documented | W78, W138, W153 |
| a set may not add pwd, pin or a biometric beside its method | W78, W106, W138, W145, W153, W158 |
| setting a provider's issuer family is an ordinary step-up | W153 |
| a legacy lineage's anchors are read again at each write | W141, W173, W190 |
| the migration reads Membership.Source alone | W142, W143, W155, W157, W178, W191 |
| an unlink or sign-out that met no step-up widens the account level | W144 |
| a token minted before the first enrolment stands | W137, W215, W243, W1907, W2207 |
| a link another lineage wrote before the first enrolment skips the new factor | W145, W158, W232 |
| a token's write records its latest challenge only | W146 |
| a removal of every link of an account without a password keeps none | W144, W149, W2601 |
| the migration's org grant records no provider the account links | W155 |
| a deadline is kept per requirement or scope, not per setting level | W75, W118, W132, W211 |
| one deadline per account, across setting levels | W75, W118, W179 |
| a deadline outlives the account meeting its level | W133, W221, W245, W247 |
| a departure or a demotion clears the level's deadline | W95, W118, W132, W179 |
| a failure the account's own act causes gets the grace | W164, W180, W185, W197, W211, W212 |
| an account that loses to a class named broken what it met at its level gets the grace | W150, W180 |
| a rise's hold runs only once requirements are armed | W54, W98, W165 |
| a held factor counts for a requirement given after the rise | W163 |
| a rise's hold counts only at the level that made it | W73, W133, W152, W163, W223 |
| a recovery code stands for nothing beside a factor under a hold | W140 |
| a rise's hold never ends | W38, W52, W54, W73, W98, W112, W140, W154, W181, W182, W183, W195, W223, W250 |
| Entra ID's hwk stands only beside a knowledge factor | W106, W156 |
| Okta's pop or phr stands alone | W153 |
| a link not yet proven beside a held factor is no risk signal | W145 |
| a primary that does not count at the account level is no risk signal under on_risk | W30, W64 |
| the platform sets on_risk before the adaptive signals ship | W166 |
| a record written before slice 1 and not yet migrated reads as untainted | W167, W173, W174, W175, W190, W192, W217 |
| a pod whose last successful ledger read is older than three periods still serves | W168 |
| an arm step claims while a live server lacks its capability | W103, W169, W172, W274, W401, W706 |
| a token's act is authorized by its latest challenge only | W170 |
| during a level's grace the level binds nothing, not even what the account meets | W150, W171, W180, W197, W244, W260, W279 |
| a rise's hold date is followed by a fresh grace | W154, W183, W195, W223, W250 |
| a deadline clears once the account meets a weaker requirement of its level | W179, W185, W212, W223 |
| losing by its own act, inside a grace, what the account met there waits for the deadline | W180, W197 |
| a hold date that passed before arming is the deadline | W181, W195 |
| a requirement met before a rise is the requirement object in force then | W182 |
| a failure a hold date ends waits for another running grace | W73, W182 |
| a method no longer allowed excludes it at once, with no hold | W183, W223 |
| an enrolment ignores a rise inside its hold | W184 |
| a step claims when the fleet registry is unreadable, empty, or a record lacks a capability field | W169 |
| a required_amr set names two methods of the allow-list | W153 |
| an unknown pod refuses authenticated requests before slice 3 is deployed | W168 |
| slice 1 protects an account before its step mfa-records-armed | W172 |
| each record carrying no anchor field is computed at its own first read | W173, W190 |
| a removal leaves the records that read what it removes uncomputed | W173, W190 |
| the lazy first read of a link a session wrote records no account-level cap | W174 |
| a link written before slice 1 after its account, outside a session, reads as a sign-up link | W175 |
| after an administrator's reset any primary proves the next enrolment | W176, W295, W1000, W1306, W1900, W1901 |
| after an administrator's reset any primary signs in alone | W176, W1305, W1001 |
| an invitation an existing account accepts sheds its changed grant's anchors | W177 |
| the grant migration makes one pass over the granters | W178 |
| a flagged link protects an account before mfa-records-armed | W186 |
| an owner turns a provider's flag on before mfa-records-armed | W186 |
| mfa-enforcement-armed claims before mfa-records-armed | W187 |
| a password whose anchor field names another hash keeps those anchors | W193, W198, W206, W213, W214, W217, W231, W305, W1003 |
| the offline reset protects an account before mfa-records-armed | W189 |
| a recovery-code batch is issued before mfa-records-armed | W271 |
| the bootstrap reconcile's password is not the reset's | W188, W242, W264, W277, W280, W282, W288, W293, W294, W403, W2008 |
| a password changed on the reset's password's proof is not the reset's | W188, W285 |
| sign out everywhere removes a primary before computing the account's records | W190 |
| the link flow's undo removes a primary before computing the account's records | W190 |
| the migration reads only whether the org runs the GitHub-team gate now | W191 |
| a link to a provider no row holds records no anchor | W192 |
| a provider's flag lives on the row an older binary replaces whole | W207 |
| past the records apply, a password with no anchor field reads untainted | W206, W214 |
| a password the hash binding reads as mail is left out of the account level | W198 |
| the hash binding applies only to a sign-in's read of the password | W198, W231 |
| a rehash or a re-seal leaves the anchor field naming the old hash | W199, W291, W1002 |
| a stand-in is the account's first read only | W200 |
| a role a pre-slice-1 binary rewrote in place keeps the anchors of the role it replaced | W201, W218, W230 |
| a field-less session or token written after mfa-records-armed's claim holds the stand-in | W202 |
| the administrator's reset asks nothing before mfa-step-up-armed | W222, W203, W239, W240, W2002, W2009, W2401, W2700 |
| the administrator's and the offline reset leave the account's sessions open | W205, W2103 |
| the account level trusts an anchor naming a provider no row holds | W204 |
| a record a binary lacking slice 6's step wrote or removed reads as genuine | W213, W225, W231, W305 |
| a re-bind binds a field that names another hash, or none | W214 |
| the first enrolment's disable is the token's disabled_at, which any enable clears | W215, W243 |
| a removal no slice-1 remover recorded ends what it removed unjudged | W213, W216, W225, W226, W244, W256 |
| the migration reads a password's field without its binding | W217 |
| a step-up proves the password from its field without its binding | W213 |
| an in-session password write carries no writer stamp | W231 |
| taking a protecting flagged link away owes no proof of it | W224, W233, W253, W267, W810 |
| a gone link was a source only if its entry said so when written | W225, W261 |
| a record entry keeps what a re-anchored link counted for before | W226 |
| the first enrolment owes the proof only of a flagged link whose amr is usable | W227, W255, W267, W272 |
| an operator's flag on the deployment-level Google connector protects | W227, W235 |
| a stamp counts against a write made before the step's claim | W228 |
| the super-admin branches read the platform role without its annotation | W229, W237, W303, W404, W502, W803, W901 |
| a mismatched grant carries only its actors' primaries as read now | W201, W230 |
| the first enrolment owes the proof of one protecting flagged link, not every one | W258, W705 |
| an unproven link's proof is the first enrolment's multi-factor proof where its amr is usable | W232, W255, W267, W272 |
| a kept protection a flagged link gave lets the first enrolment through on a primary | W233, W251, W259 |
| the step-up that ends a kept flagged protection also lifts the first enrolment's reset path | W233 |
| a factor a binary lacking a claimed step wrote after the claim is held | W234, W304, W305 |
| decision 2 voids the Google and GitHub connectors by name only, not by issuer | W235 |
| a gone link was a source when its provider was ever flagged | W236, W261 |
| the records apply annotates a role an older binary set after the claim | W237, W268, W303, W404 |
| a primary of a kind the binary does not know counts as written | W238 |
| a primary an act that met no step-up wrote meets every step-up and proves a first enrolment | W125, W239, W257, W285 |
| a token grants the platform role, resets or re-addresses once platform's age is lifted | W240 |
| the sealing step, the re-seal tool and its report act while the ledger records an entry of a step their binary does not know | W241, W702, W703 |
| an account claims the declared bootstrap address | W242 |
| regenerating a token the floor refuses gives a live replacement | W243 |
| a removal no proof authorized stops binding what the removed credential met | W210, W244, W247, W260, W279 |
| what a stronger minimum's deadline finds failed at or below the old minimum restricts at once | W245 |
| what fails at or below the remembered minimum keeps the stronger minimum's grace | W245 |
| the account level imports a requirement its setting level cannot meet | W246 |
| a minimum level counts though no armed method can meet it | W246, W248 |
| the take-back window runs from the evaluation, not the failure's start | W247 |
| the platform policy accepts a super_admin requirement nothing armed meets | W248 |
| no offline tool lowers the platform policy | W248, W276 |
| the administrator's reset disables tokens before mfa-records-armed | W249 |
| any hold that ended before arming hands every hold-end failure the grace | W250 |
| a link on an account flagged links protect is written without the first enrolment's proofs | W232, W251 |
| an actor's flag-off, re-point or deletion takes its own protecting link unproven | W253, W267 |
| a link an act that met no step-up wrote is multi-factor before it is proven | W252 |
| a link an unmet act wrote is proven beside another such link | W257 |
| the reset-path guard binds an account its owner's held-factor acts unprotected | W254 |
| the first enrolment's link proof is owed multi-factor only where the token meets required_amr | W255, W267, W272 |
| a gone link's source status reads the provider's issuer now | W256 |
| a gone link whose provider's trust record is gone was no source | W256 |
| the first enrolment's link proof refuses a push its issuer family documents | W227 |
| a gone link's source status ignores an end of the protection since its entry | W261 |
| the reset of a super-admin asks its step-up only once records are armed | W222 |
| the offline tools run while the ledger records a step they do not know | W262 |
| the bootstrap's promoting reconcile keeps the account's sessions, tokens and links | W242, W279, W405, W1908 |
| the bootstrap's promoting reconcile keeps the account's factors and passkeys | W242, W268, W277, W282, W288, W293, W294, W403 |
| revoking the platform role asks no platform step-up before arming | W222, W240, W2300, W2209 |
| disabling a super-admin asks no platform step-up before arming | W222, W240, W2202, W2300, W2209 |
| the guards count a class a rise withdrew as one a level accepts | W246, W248 |
| a voided flag's reset path outlives the flag on again over the same link | W259 |
| the restricted credential never links again an identity a removal no proof authorized took | W260 |
| the restricted credential links any identity at a provider a removal no proof authorized took | W260 |
| an org's GitHub-team gate is flagged | W235 |
| the hatch's unrecorded removal stops binding what the removed credential met | W244, W247 |
| the first enrolment's usable amr reads required_amr and the family, not the signature class alone | W272 |
| a recovery-code batch is issued on an account neither enrolled nor holding a passkey | W263 |
| the bootstrap's reconcile leaves the account unprotected until it enrols | W264 |
| a primary's proof alone takes a source from another account by a flag-off, re-point or deletion | W265, W266, W278 |
| the removal guard accepts any fresh proof of the link, not the first enrolment's | W267, W810 |
| the bootstrap decides a grant on the raw platform role, not its annotation | W268 |
| a gone link whose provider's trust record was never on was a source | W269 |
| a revoked session's step-up is met | W2206 |
| a reconcile that installs the same declared password over a drift removes the factors | W28, W277, W282, W294, W405 |
| an org admin's act leaves another account unprotected when the actor is enrolled | W265, W278 |
| the bootstrap's link removal stops binding what the removed links met | W279 |
| a declared administrator no reconcile wrote is its mailbox's until it enrols | W280, W294, W1003, W2100 |
| a sign-out everywhere leaves the account's sessions open | W281, W1911, W2000, W2002, W2006, W2007, W2102, W2200, W2201, W2202, W2204, W2206, W2300, W2302, W2403, W2404, W2501, W2602 |
| a reuse revocation leaves the reused lineage open | W281, W2208, W2301, W2606, W2800 |
| a reconcile that installs the declared password keeps the account's sessions, tokens and links | W242, W268, W277, W280, W279, W282, W286, W288, W293, W294, W403, W405, W1003, W1908, W2008, W2205 |
| a recovery-code regeneration keeps the old batch | W273, W282, W293, W302, W503, W702 |
| an auto-link is written on an account whose first enrolment owes proofs it cannot give | W251 |
| a revoked session links an identity again | W260 |
| a link an act that met no step-up wrote is no risk signal | W252 |
| the guards ignore a level's accepted algorithms | W246, W248, W290 |
| the guards ignore the methods a level allows | W246 |
| a withdrawal or a narrowing leaves a super_admin requirement nothing armed can meet | W248 |
| an at-or-below failure moves the level's date back | W245 |
| an at-or-below failure's restriction outlives meeting that minimum again | W245 |
| re-enabling a super-admin or setting it pending asks no platform step-up before arming | W222, W240, W2300 |
| a step is armed inside the clock-skew bound after a record lacking its capability left | W274, W401, W706 |
| an offline tool has no way past a ledger that cannot be read | W276 |
| --assume-applied accepts a step its binary does not know | W276 |
| the bootstrap protects its account before mfa-records-armed | W283, W1000, W1901 |
| an aligned boot that finds no verifier records none | W28, W277, W282 |
| a reconcile with no verifier recorded keeps the factors, as over a drift | W242, W268, W282 |
| a reconcile that installs another declared password keeps the factors | W242, W277, W288, W293, W294, W403 |
| a primary an act that met no step-up wrote meets the ordinary step-ups | W239, W285 |
| a password written before mfa-step-up-armed on an unproven one's re-proof meets the step-ups | W285 |
| a password a session changed before mfa-step-up-armed on a proven one's re-proof meets no step-up | W285 |
| a drift against a verifier no ring key opens keeps the factors | W282 |
| a narrowing of the primaries leaves a super-admin no allowed primary it holds | W248 |
| the primaries guard counts a primary a super-admin holds that does not count at the platform | W248 |
| the offline policy tool cannot widen the allowed primary credentials | W248 |
| the offline policy tool narrows the allowed primary credentials | W248 |
| a session writes a password without the current one's re-proof | W285 |
| --assume-applied runs while the ledger reads | W276 |
| --assume-applied runs while a live member holds a capability its binary lacks | W276 |
| --assume-applied runs while the fleet registry cannot be read | W276 |
| under --assume-applied the offline reset acts on the steps named | W276 |
| under --assume-applied the policy tool raises a requirement | W276 |
| a pod arms from an apply record a majority has not acknowledged | W168 |
| a step is armed once one clock-skew bound has passed after the last lacking record left | W274 |
| a status change is decided from the row: a request setting the status read asks nothing | W222, W240 |
| a provider's deletion takes its trust record, which then reads as on | W269 |
| the administrator's erasure of a super-admin asks no platform step-up | W222, W240, W2200, W2300, W2209 |
| the declared administrator is marked at the next boot only, not at the read of mfa-records-armed | W284, W286, W296, W1000, W1305, W1306, W1002, W1200, W1411, W1900, W1901, W1803 |
| a flag-off's write checks no protection-source version of the accounts it judged | W287, W300, W301, W602, W806, W807, W808, W1203 |
| a declared password the bootstrap installed before and replaced is installed again, as a rotation | W288, W293, W403, W1901 |
| a re-grant or re-activation under the same declared password removes the factors | W289 |
| a boot re-issues a pending administrator's temporary password once mfa-records-armed is read | W284, W400 |
| the re-seal tool leaves the bootstrap's verifier under the key it was sealed with | W282, W293, W702 |
| a relaxing edit of mfa_policies asks nothing more than the chokepoint before mfa-step-up-armed | W290 |
| a per-user exemption asks nothing more than the chokepoint before mfa-step-up-armed | W290 |
| a read that falls back to the primary's own entry makes the pod known | W168 |
| a read that falls back to the primary's own entry arms a step on its claim | W168 |
| --assume-applied runs while the fleet registry lists no live server | W276 |
| a re-bind takes the rewriter's arm steps and time | W291 |
| a row stamped before the claim reads as written before it, whatever the clock-skew bound | W274, W304 |
| the re-seal tool carries the current verifier only, not the replaced ones | W293 |
| the rollback refusal reads the replaced verifiers only when the current one opens | W293 |
| an aligned boot keeps a verifier that names another declared password | W294 |
| a pod that arms from a fallback read leaves the declared administrator unmarked | W295 |
| a re-point's write checks no protection-source version of the accounts it judged | W297 |
| a boot reads as aligned a stored password that verifies the declared one but carries an anchor | W294 |
| the step's marking commits without its version check, over an account that enrolled after its read | W295 |
| with no password declared, the marking designates the bootstrap's password only | W298, W296, W809, W1000, W1001, W1003, W1200, W1300, W2100 |
| a boot whose read falls back re-issues once the primary's own entry shows a claim a majority acknowledged | W284, W400 |
| only a lowered requirement relaxes the policy: a maximum age removed or an algorithm allowed asks nothing | W290 |
| a narrowing that leaves a requirement nothing armed can meet counts as tightening | W290 |
| naming a class broken asks nothing more than the chokepoint before mfa-step-up-armed | W290 |
| the offline policy tool cannot reopen a class named broken | W290 |
| a provider's deletion neither checks nor bumps the protection-source versions | W300 |
| the one-shot re-point bumps no protection-source version | W301 |
| the re-seal tool carries the verifiers only, not the TOTP seeds and WebAuthn records | W282, W293, W302, W503, W702 |
| a key leaves the ring while an unconsumed recovery-code batch is peppered under it | W282, W302 |
| a role the records apply has not reached reads as unset | W303, W404 |
| an unannotated role keys on the detached, best-effort audit row, not the claim's snapshot | W303, W502 |
| a writer's arm steps are read for slices 6 to 8 only | W305 |
| a flagged link's re-proof that asserts no authentication time proves a first enrolment | W306, W500, W705, W810 |
| a read that falls back to the primary's own entry arms a step on a finished apply only | W168, W400 |
| a read that falls back arms no step on its claim's acknowledgement | W168 |
| a read that falls back arms no step on the apply-done event its history keeps | W400 |
| mfa-records-armed's census and Apply count every account, registrations included | W401, W706 |
| the census's cutoff is its own time, with no clock-skew bound | W401, W706 |
| the records apply migrates only the accounts its census counted | W401, W706 |
| a --resume of an acknowledged claim watches the registry again for twice the skew bound | W401 |
| a --resume of a claim no majority acknowledged skips the skew watch | W401 |
| a writing reconcile records the new verifier before it moves the current one among the replaced, which then leaves none current | W293, W294 |
| an aligned boot records a stale verifier before it judges, never a rotation | W294, W403 |
| an aligned boot declaring a password a replaced verifier verifies is judged, not refused | W403, W1901 |
| an unannotated role keys on the row's updated_at, which every write moves, its login stamp included | W23, W87, W102, W160, W222, W203, W240, W248, W303, W404, W502, W705 |
| the hook writes the role snapshot again after the claim, at a resume or a re-apply | W404 |
| the bootstrap disables the declared administrator's tokens behind a floor its owner lifts | W405 |
| a provider's opening proof that asserts no authentication time proves a first enrolment whatever the session's age | W500, W810 |
| the claim's snapshot decides a role a slice-1 writer annotated, before or after the claim, and an older binary rewrote | W502, W803, W901 |
| the re-seal tool carries the TOTP seeds only, not the WebAuthn and passkey credential records | W503 |
| a key leaves the ring while a WebAuthn or passkey credential record is sealed under it | W503 |
| a boot's marking designates a stored password a verifier the bootstrap replaced verifies | W1901 |
| an account's own unlink bumps no protection-source version | W602 |
| before mfa-records-armed's claim, a role no slice-1 writer annotated reads as unset | W275, W603, W701, W901 |
| the records step claims though no majority acknowledged its hook's role snapshot | W701 |
| the sealing step, the re-seal tool and its report read the ledger's applies, not its censuses | W703 |
| the sealing step, the re-seal tool and its report ignore the live servers' key-check capabilities | W703 |
| a key leaves the ring while a bootstrap verifier, current or replaced, is sealed under it | W702 |
| a passkey whose record no live ring key opens still signs in | W704 |
| --apply's live census and each resume count against their own cutoff, not the recorded census's | W706 |
| the census waits out the skew watch as the pre-claim hook does | W706 |
| a sign-in presenting a password a replaced verifier verifies proves the enrolment | W1305 |
| the enrolment's re-proof of a password a replaced verifier verifies proves it | W1306 |
| the forced rotation of a password a replaced verifier verifies passes its designation on | W1900 |
| an account's own factor or passkey removal bumps no protection-source version | W806, W1203 |
| an account's own sign-out everywhere that removes a link bumps no protection-source version | W807 |
| the consumption of an account's last recovery code bumps no protection-source version | W808 |
| an own removal that leaves the declared administrator holding none leaves it unmarked until the next boot | W809, W1001, W1300 |
| taking away a protecting flagged link that asserts no authentication time accepts the opening proof only the first enrolment accepts | W810 |
| the records step's census fingerprints every account id, not those its recorded cutoff counts | W706 |
| the marking designates only a password a bootstrap wrote, not the stored password an aligned boot verifies against the declared one | W277, W286 |
| a reconcile that grants the role or re-activates the account on an aligned password keeps the factors when it opens no verifier | W242, W268 |
| an older binary's rewrite before the claim drops a slice-1 annotation of the platform role, the flag and then the snapshot deciding | W803, W901 |
| a password change's re-proof of a password a replaced verifier verifies passes the designation on to the password it writes | W1000 |
| with no password declared, a marking designates the stored password whatever anchor it carries | W1001, W1003 |
| a boot's marking designates the stored password whatever anchor it carries | W1003 |
| a marking judges the stored password's annotation as written, not as slice-1 code reads it | W1003 |
| a lineage a sign-in the marking restricts opens is evaluated, and meets step-ups, as any other | W1305 |
| the marking designates the bootstrap's write by its identity alone, which no rehash or re-seal binds again, never verifying the declared plaintext | W1002, W1003, W2100 |
| the forced rotation passes on only the designation of a password an administrator's reset or the bootstrap wrote | W1200 |
| a re-claim of mfa-records-armed records no snapshot in its apply record, its hook having written none | W1201 |
| a racing hook replaces the one snapshot record the claim's apply record names | W1202 |
| an account's own removal of its recovery-code batch bumps no protection-source version | W1203 |
| an own batch removal that leaves the declared administrator holding none leaves it unmarked until the next boot | W809, W1001, W1300 |
| an own removal that leaves the account holding no factor, code or passkey ends no other lineage | W1507, W1407, W1910 |
| an in-session password change leaves the account's other sessions open | W281, W1303, W1700, W1906 |
| a marking restricts only the sign-ins made after it: a lineage it finds, opened through no designated password, keeps its power | W1411, W1803 |
| a credential act commits without bumping the account's version, so a concurrent credential act that read the account before it commits over it | W292, W295, W1500, W2104, W2101, W2300 |
| an email reset's raise is written after its transaction, so a process that dies after the commit leaves a thief's session open | W1902 |
| the administrator's reset writes its marking after its transaction, so a process that dies after the commit leaves the account unmarked, its factors removed | W1904 |
| an email reset consumes its link after its transaction, so a process that dies after the commit leaves the link to reset again | W1903 |
| a stand-in proof passes a marking as the designated password's | W1803 |
| the administrator's and the offline reset disable no token, the marking alone refusing them | W1912, W1707 |
| the administrator's reset writes its token floor after its transaction, so a process that dies after the commit leaves a thief's token standing on a pod that has not read mfa-records-armed, which enforces no marking | W1912 |
| the offline reset writes its marking after its transaction, so a process that dies after the commit leaves the account unmarked, its factors removed | W1905 |
| an in-session password change writes its raise after its transaction, so a process that dies after the commit leaves a thief's session open | W1906 |
| the first enrolment writes its raise and its token floor after its transaction, so a process that dies after the commit leaves a thief's session and token standing beside the new factor | W1907 |
| a writing reconcile writes its raise and its token revocation after its transaction, so a process that dies after the commit leaves a leaker's session and token standing | W1908 |
| the forced rotation writes its raise after its transaction, so a process that dies after the commit leaves a session opened on the temporary password standing | W1909 |
| an own removal that leaves the account holding none writes its raise after its transaction, so a process that dies after the commit leaves every other lineage open | W1910 |
| an in-session password change spares the lineage that asked for it, so a stolen copy of its bearer outlives the change | W1700 |
| the first enrolment re-stamps its caller's bearer instead of opening a new root, so a stolen copy of that bearer outlives it | W161, W2005 |
| an own removal that leaves the account holding none re-stamps its caller's bearer instead of opening a new root, so a stolen copy of that bearer outlives it | W1407 |
| a sign-out everywhere raises the generation without writing the account's standing stamp, so an act whose transaction it overlaps commits after it | W1911, W2002, W2300, W2602 |
| the first enrolment commits on the standing its request's middleware read, an access token that expired while the request was held included | W2000, W2009, W2102, W2103, W2203, W2301 |
| an in-session write (a factor, a batch, a link, a password) commits on the standing its request's middleware read, an access token that expired while the request was held included | W2006, W2009 |
| an own removal commits on the standing its request's middleware read, an access token that expired while the request was held included | W2007, W2009 |
| an act on another account commits on its target's version alone, so an actor's raise never conflicts with it | W2002, W2401 |
| a sign-in stamps its root with the generation it reads after the gate read the factors, so an act that commits between them leaves it a session at the new generation | W2003 |
| a sign-in's gate reads the factors through the URI's read preference, so a lagging secondary hides an enrolment whose raise the primary's generation read already sees | W2003 |
| a sign-out everywhere revokes the tokens before its raise and runs no pass after it, so a token minted between them survives | W2004 |
| a sign-out everywhere revokes no personal access token | W2004, W2600 |
| the caller's new root keeps its old lineage's id, so a reuse revocation of the old lineage ends the new root | W2005 |
| the caller's new root leaves the links its old lineage wrote on that lineage, so a stolen copy of its retired refresh token removes them | W2005 |
| the administrator's reset commits on the standing its actor's request's middleware read, an access token that expired while the request was held included | W2002, W2009 |
| an unlink commits on the standing its request's middleware read, an access token that expired while the request was held included | W2009 |
| a reuse revocation of a lineage writes no standing stamp, so an act that lineage made, its transaction overlapping the revocation, commits after it and opens the thief's new root | W2105, W2405 |
| an act reads the account's version after its admission was judged, so a raise or an act that commits between them is missed and it commits on checks that no longer hold | W2104 |
| an unlink that changes no protection takes neither the claim nor the account's version, so two unlinks sent at once each decide on what the other removes | W2101 |
| a boot that finds the account marked with no password designated designates none, even the declared password it finds aligned | W2100 |
| a per-user exemption commits on the standing its request's middleware read, its actor signed out everywhere meanwhile | W2200 |
| a platform policy edit (a requirement removed, a maximum age lifted, a class named broken) commits on the standing its request's middleware read | W2200, W2602 |
| a provider's widening (its flag turned on, its issuer family set) commits on the standing its request's middleware read | W2201 |
| a provider's flag-off, re-point or deletion commits on the standing its request's middleware read | W2201, W2302 |
| a role change or an invitation commits on the standing its request's middleware read, its granter signed out everywhere meanwhile | W2201, W2600 |
| an administrator's erasure commits on the standing its request's middleware read | W2200, W2300, W2209 |
| an org's deletion commits on the standing its request's middleware read | W2200 |
| a token's mint, regeneration or re-enabling commits on the standing its request's middleware read, its caller's lineage ended meanwhile | W2202, W2203, W2301 |
| granting or revoking the platform role commits on the standing its actor's request's middleware read | W2202, W2300, W2209 |
| an administrator's status change commits on the standing its actor's request's middleware read | W2202, W2300, W2209 |
| an administrator's address change commits on the standing its actor's request's middleware read | W2202, W2300, W2209 |
| an act's transaction reads its caller's lineage and generation again, not its account's status, so an erasure committed meanwhile refuses nothing | W2203 |
| an administrator's disable sets the status alone: no raise, no stamp, no token floor | W2203, W2204 |
| a raise outside an act (a sign-out everywhere, an administrator's disable) commits only on the version it read, so a session that loops acts on the account starves it | W2204 |
| the administrator's reset of a disabled account sets it pending_password_change, re-enabling it before the administrator does | W2204 |
| a slice-1 boot that finds slice P's grant-revocation-pending marker set and the declared password aligned ends nothing | W2205 |
| CheckStanding and identityFromPAT read the account, the lineage and the token through the URI's read preference | W2207 |
| a step-up opens a new lineage and leaves the one it replaces standing, every copy of its bearer with it | W2208, W2606 |
| a step-up bumps the account's credential version (section 8's current text), so a session that steps up in a loop starves the owner's acts; W1004's enrolment conflicts | W1004, W2500 |
| a token's mint bumps the account's credential version (section 8's current text), so a session that mints in a loop starves the owner's acts; W1004's enrolment conflicts | W1004 |
| an act of the administrator on another account but the reset commits on its target's version alone, so its actor's raise never conflicts with it | W2300, W2401 |
| an act of the administrator on another account but the reset commits over an act of its target that committed since its read | W2300 |
| signing a session out leaves its lineage standing for an act a copy of it holds | W2301, W2800 |
| signing a session out writes no standing stamp, so an act a copy of that lineage holds, its transaction overlapping it, commits after it | W2301 |
| round 31's text: the standing helper, and every act on another account, commit only on the actor's credential version its standing check read and write it back bumped, so a session that loops gated writes starves the account's acts and the administrator's acts on it | W2401, W2500 |
| the standing helper reads the actor's standing again but not the platform role its admission judged, so a held platform act commits after the actor's role was revoked | W2401, W2602 |
| an act's retry answers done once the primary holds its id, a majority acknowledging it or not | W2402, W2604 |
| an answer that does not know its act committed shows the one-time secret its first answer alone may show | W2402 |
| an access removal no majority acknowledged is answered done and logged nowhere, so a failover's rollback of it is made again by nobody | W2403, W2603, W2801 |
| a flow's pending state records its starter's user alone, so the callback's write reads no lineage and lands after its starter signed out everywhere | W2404, W2606 |
| an act on its own account commits on its credential version alone, so a raise that lands during its transaction, and moves no version, never conflicts with it | W1911, W2105, W2301 |
| granting or revoking the platform role writes no standing stamp of its grantee, so an act of the grantee's whose transaction it overlaps commits on the authority it took | W2401, W2406, W2602, W3000 |
| a presentation of a retired refresh token whose lineage no longer stands is a reuse revocation again, writing the standing stamp each time, so a stale token presented in a loop makes every act of its account that a presentation overlaps conflict | W2405, W2601 |
| an act of the administrator on another account reads its actor's standing again but not its platform role, so a grant or a reset held while another super-admin revokes that role commits | W2401 |
| a presentation of a retired refresh token whose lineage no longer stands removes nothing, the links that lineage wrote, a stolen session's links, included | W2405 |
| a flow's callback reads its starter's standing again but not the standing stamp its state recorded, so a role write since the flow started leaves its write standing | W2406, W2605, W3000, W3004 |
| a flow's public callback writes the stored credential on its state alone, reading no standing of the lineage that started it, as handleForgeOAuthCallback does today | W2404, W2606 |
| the standing helper reads a personal access token's standing as a session's -- its minter's lineage and the account's generation --, not its row and the floors, so a revoked token's held write lands and a standing token's write is refused once its minter signs out or its owner changes its password | W2600, W3004 |
| a presentation of a retired refresh token counts the oldest link an account without a password keeps as one it would remove, so every repeat writes the standing stamp and conflicts with every act it overlaps | W2601 |
| the standing helper writes its actor's row with the value it read, which changes no document and conflicts with nothing, so a raise or a role revocation that commits during its transaction leaves its write standing | W2602 |
| the standing helper writes its actor's row by moving the standing stamp, so its actor's own gated write refuses the callback of a flow it started | W2401, W2500, W2602 |
| an administrator's status change other than a disable writes no standing stamp, so a flow its target started before it completes after it, its target pending a password change that mints no credential | W2605, W3004 |
| a flow's state follows its starter's own client through a step-up, which an implementation that records the lineage cannot do, so the model's own flow survives a step-up a recorded lineage refuses | W2606 |
| a flow's callback follows the lineage its state recorded to the one a step-up replaced it with, so a thief's copy's flow rides its owner's step-up that cut the copy | W2606 |
| a retry answers by its id alone, whatever account, actor, kind or input it presents, so an id another act drew answers done for an act never made | W2604 |
| the act history is keyed by the account and the id, so an id one account's act drew, presented for another account's act, finds no record and makes that act again | W2903 |
| an act of the administrator on another account commits on its target's credential version alone, which a role write never moves, so a grant of the platform role after its admission leaves its address change committing without the platform step-up | W2700 |
| the administrator's reset commits on its target's credential version alone, not its platform role and status, so a grant of the platform role after its admission leaves it committing without the platform step-up | W2700, W2804 |
| the administrator's disable, a raise on no version, does not read its target's platform role again in its transaction, so a grant after its admission leaves it disabling a super-admin without the platform step-up | W2700 |
| the standing helper writes no row of the personal access token that makes its write, so the token's revocation committing inside its transaction leaves its write standing | W2600 |
| an access removal no majority acknowledged is logged but counted by no metric, so no alert names the window a failover would open | W2403 |
| a disable of a disabled account raises its generation and writes its standing stamp again, so a loop of them moves what a flow's callback compares and ends nothing | W2800 |
| a sign-out presenting a token whose lineage no longer stands revokes it again and writes the standing stamp, so a stale token presented in a loop at the public, unthrottled sign-out route makes every act of its account, and the takeback's reset and re-enabling, conflict | W2800 |
| a retry finding its act done answers done whatever password it presents, the digest leaving every password out, so a client that drew another password under the same key is told its password is set | W2803 |
| the administrator's reset restarts on any write of its target's standing stamp, so its target's own raises -- a thief holding its password signing in and out -- restart it | W3002 |
| an act of the administrator on another account restarts on any write of its target's standing stamp, so its target's own raises -- a thief holding its password signing in and out -- restart its address, status and role changes and its erasure | W3002 |
| a role writer moves its grantee's account-wide standing stamp, which every flow the grantee starts compares, so an administrator's token of one team or org rewriting the grantee's role there refuses every flow it starts in every other | W3000 |
| a revocation of a disabled token writes nothing, section 8's 'a revocation ... of a token already ... disabled', so a re-enabling lifts what its owner revoked and a thief holding its plaintext uses it again | W3001 |
| a revocation of a revoked token, or a disabling of a disabled one, writes the token's row again, an ended object written | W3001 |
| section 8's literal text: a record whose act wrote a password answers done only once the password the retry presents verifies, so the administrator's reset, whose temporary password the server draws and no retry presents, is never answered done | W2402, W2604 |
| the server boots on a replica set that counts an arbiter without the warning the record names | W3003 |
| a flow a personal access token starts compares its owner's standing stamp, which a session signed out moves, so its owner's browser sign-out refuses the automation's flow the token outlives | W3004 |
