# ADR-190 — A password hash is sealed under the secrets key ring, and rehashed at login

- **Status**: Accepted
- **Date**: 2026-12-15
- **Deciders**: jo (the question and the direction), Claude (the design), Codex gpt-6-astra (the adversarial review of the plan; findings F2, F12, F18 and F23 shaped this record)
- **Amended by**: [ADR-191](191-a-session-carries-its-assurance-and-every-session-mint-passes-the-second-factor-gate.md) — from ADR-191's slice 1 ([#4335](https://github.com/iterion-cloud/iterion/issues/4335)) on, the re-seal tool's records, report and refusals, and the bootstrap rule's mechanism: the account's credential-change claim and the passes that end what the account minted before and after the write (`claimCredentialChange`, `GrantUnderRevocation`, `endMinted`, the grant-revocation-pending marker) give way to one transaction on the account's credential version (ADR-191 §8), decision 3's bootstrap paragraph then describing slice P's mechanism only, the claim taken beside the version until `mfa-records-armed`'s apply record is read, so this record's writers that take it serialise with ADR-191's slice-1 acts during the rollout
- **Amends**: [ADR-181](181-exact-runs-are-born-behind-a-compiled-capability-and-the-v8-cut-is-the-drain.md) — a step may refuse before the runner records its apply: the optional `PreApply` hook runs after the live census matched and before the ledger swap, and a refusal leaves the entry as it stood
- **Relates to**: [ADR-156](156-bearer-token-hashing-doctrine.md) (what a stored secret may be hashed with) · [ADR-157](157-authentication-events-join-the-audit-log.md) (a refused sign-in names its reason) · [ADR-191](191-a-session-carries-its-assurance-and-every-session-mint-passes-the-second-factor-gate.md) (the second factor this hardening accompanies)
- **Serves**: [#4336](https://github.com/iterion-cloud/iterion/issues/4336) · [#4334](https://github.com/iterion-cloud/iterion/issues/4334)

## Context

A password is stored as an Argon2id PHC string: 64 MiB, two passes, one lane, a 128-bit salt and
a 256-bit tag ([password.go](../../pkg/auth/password.go)).

**Quantum attacks are not the threat.** Argon2id rests on BLAKE2b, a symmetric primitive that
neither Shor's algorithm nor the NSA advisory of 2026-12-01 reaches. Grover's algorithm speeds
an exhaustive search only quadratically. Each evaluation would also need 64 MiB of coherent
quantum memory, and Grover does not spread across machines.

**The threat is classical: a database dump allows guessing weak passwords offline, on GPUs.**
Four facts made it worse than it needs to be:

1. **No secret outside the database.** The dump alone is enough to start guessing.
2. **Fixed parameters.** They are constants, below RFC 9106's second recommendation (m = 64 MiB,
   t = 3, p = 4), with no configuration and no way to raise them for existing accounts.
3. **No bound on concurrent hashes.** Every hash allocates its full memory, including the dummy
   hash burned for an unknown account. Raising the parameters without a bound would turn the
   login route into a memory exhaustion lever.
4. **Verification trusts the stored parameters.** A stored hash names its own memory cost, and
   verification allocates it, whatever it says.

## Decision

1. **The PHC string is sealed.** It is sealed with AES-256-GCM under the `secrets` key ring, the
   same ring as BYOK keys. The stored value is `$iterion-sealed$v=1$<kid>$<base64>`, and the
   additional data names the account (`iterion/password-hash/v1:<userID>`): a sealed hash copied
   onto another account does not open.

   Sealing the hash, rather than peppering the password with an HMAC, keeps rotation possible
   without the password:
   - A hash opens under the key its id names, or else under any key of the ring, each attempt
     gated by GCM and the account's additional data.
   - Once armed, a hash opened under a key other than the current one is re-sealed at its
     next login.
   - A single `ITERION_SECRETS_KEY` is the ring entry `default`.
   - `iterion migrate password-hashes` opens every sealed hash and reports it under the key
     that actually opened it, whatever key its id names. With `--apply` it re-seals, by
     compare-and-set, every hash opened by a key other than the current one or naming another,
     and, once the step has started, seals the unsealed ones. A hash no ring key opens is
     reported, makes the run exit non-zero, and is never written. A retired key leaves the ring
     only once the tool reports no hash under it.
   - **The ring the tools use must be the servers' ring.** Each server records, every minute,
     a check value for each key id it holds: HMAC-SHA-384 of a fixed label under that key, never
     the key itself, in `secrets_key_checks`. The step's apply and the tool's `--apply` refuse,
     naming the key and the servers, unless every server seen in the last five minutes holds
     their current key with the same check value. They also refuse when no live server has
     recorded anything.
   - A rotation takes two restarts: add the new key to every server's ring, then make it
     current.
   - **A key id names one key forever.** The first check value recorded for an id is pinned,
     insert-only, and restored with the backups. A server whose ring holds another key under a
     pinned id refuses to boot, naming the id: a Secret mistyped under an id already pinned
     crash-loops instead of sealing under the wrong key. The tools and the step refuse such a
     ring too, and a refused ring pins nothing. A new id is pinned to the first key a server
     boots with under it, whatever that key is: the pins tell keys apart, never which one the
     operator meant. A pin is never deleted: a key mistyped under an id stays that id's key,
     since it opens whatever was sealed under it, and the intended key takes another id. An id
     is cheap; a deleted pin lets a pod still holding the old key seal what no ring opens
     afterwards.
   - A boot reads the pins first, on the primary with a majority read bounded to two seconds,
     and only when that read does not answer (a newly elected primary whose majority is down)
     with a local one. That fallback is the one case where a pin a later failover rolls back can
     be read; a missed pin falls through to the write. A ring whose
     ids are all pinned is compared and nothing is written, so restarting an unchanged fleet
     needs no majority for anything, on a newly elected primary included. Only a new id is
     pinned, in one transaction that must be acknowledged by a majority within 30 seconds,
     retried with backoff on a conflict; past that the boot fails naming the missing majority,
     never hangs. Every database operation of the key agreement is bounded the same way and
     names its failure; the liveness records are written without waiting for a majority. The
     pins need MongoDB as a replica set. A commit that times out is aborted within the same
     bound, so a refused new pin answers within twice it. Each bound has an operator override
     (`ITERION_SECRETS_KEY_PIN_WRITE_TIMEOUT`, `ITERION_SECRETS_KEY_AGREEMENT_TIMEOUT`,
     `ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT`), and every fallback from a majority read to a local
     one is logged at warn with its cause.
   - Every process that seals compares every id of its ring with the pins at boot and refuses
     on a divergence: the servers, and the runner pods that seal OAuth records. Pool runner
     pods hold no ring.
   - A genuinely new key, a replacement for a lost one included, always takes a new id through
     the ring (`ITERION_SECRETS_KEYS` with `ITERION_SECRETS_KEY_ID`), never a new bare
     `ITERION_SECRETS_KEY`, which is the id `default` again. A lost key's pin stays: found
     again, the key goes back under its own id and opens its hashes.
2. **The parameters are configuration**: `auth.password_hash` and `ITERION_PASSWORD_ARGON2_*`.
   - The default is RFC 9106's second recommendation; the operator tunes it toward a budget of
     about half a second per hash on the server's hardware.
   - A value below the recommendation is accepted with a warning, not refused.
   - Verification refuses a stored hash whose memory cost exceeds the hashing budget.
3. **A successful login rewrites the stored value when it is behind.**
   - On cost: it rehashes only when the stored cost is below the configured one under a total
     order (memory × passes, then lanes, then memory, then passes), so two costs are always
     ordered, replicas that disagree never rewrite each other's hashes in turn, and a hash is
     never rewritten down. Key and salt lengths are no cost. Lowering the configured cost
     leaves the hashes at the higher cost as they are, distinguishable by timing for good.
   - On key or seal: once armed, an unsealed hash, or one under another key, is re-sealed at
     its own cost, with no new Argon2 computation.
   - One rule bounds every rewrite, the bootstrap's included: a sealed hash is never replaced by
     an unsealed one (an unarmed server leaves it as it is), and a rewrite seals under the
     current key only while every live server holds that key, read at the write (after a cost
     rehash, just before the key is chosen) and bounded to one second; otherwise a cost rehash
     is sealed under the key that opened the stored hash, and a seal-only rewrite waits.
   - The address the declared bootstrap email names is refused on every account-creation path
     (open sign-up, invitation, first single sign-on, an org's first single sign-on), as an
     address change already refuses it. Every reconcile of the bootstrap administrator that
     installs a password, grants the super-admin flag or re-activates the account runs under the
     account's credential-change claim and ends every session, personal access token, single
     sign-on link and pending invitation a session created, before the write and again after
     every attempt at it, the re-issue of a temporary password included: a leaked declared
     password, rotated, leaves its holder nothing on that account. The write itself marks the
     account as owing that second pass, with an id of that grant, and only the grant's own pass
     that succeeded clears it, by compare-and-set on that id; a boot
     that finds the mark set runs the revocation again, and a boot that fails says to sign the
     account out everywhere. The claim bounds every pass, retries included. Signing out
     everywhere and an administrator's disable end the same four. A single sign-on that mints a
     session reads the session generation first and the link again after, so a sign-in in flight
     during the reconcile cannot outlive it. A refused registration of the declared address
     answers as any taken address. When the declared address names no account and a password is
     declared, the boot creates the administrator; the address being reserved, nobody else could
     have.
   - The lock is decided once, right after the password matches and before any path-specific
     work or answer, by a precondition-only write that requires, atomically, that the account is
     not locked at that instant. A refused write answers as locked, after the same work as a
     wrong password: a right password on an account a burst locked meanwhile is told apart by
     nothing. Every later write keeps the same precondition as a backstop. One residual remains:
     when another writer rewrites the same password between the read and the claim (another
     replica's sign-in of the real user, the re-seal tool, the step's apply) and a lock lands after
     the re-read, the right password costs one more hash than a wrong one; an attacker cannot
     cause that rewrite alone.
   - The lock refuses every password proof, a temporary password's rotation included. Every
     write that installs a new password clears it: the email reset, the administrator's reset,
     the bootstrap's creation and re-issue, a declared password written because the stored one
     differs, a password change. Nothing else does: a reseal, a rehash or a boot that finds the
     declared password already in place leaves the lock as it is, so restarting pods never buys
     guesses. A per-account lock lets whoever knows the address keep password sign-in locked, a
     pending account's rotation included; the email reset, a new declared password with a
     restart, and single sign-on are the ways around it.
   - A rehash that cannot run, because the budget is busy or the seal fails, never fails the
     login: the login is stamped without it, and the next one retries.
   - The new value travels in the same patch that stamps the login, under the same
     compare-and-set on the verified hash. It revokes no session, sends no mail, and is not a
     password change.
   - A concurrent login of the same account sees that compare-and-set refuse. It re-reads the
     account, verifies the same password against the new value, and retries once. A genuine
     password change or an administrator's reset still refuses it, because the password no longer
     verifies. An in-session password change whose verified hash moved the same way re-verifies
     the current password against the new value before it proceeds.
4. **Hashing is bounded by a memory budget.**
   - A weighted semaphore charges each hash what Argon2 allocates, max(m, 8·p) KiB:
     verification, rehash, the refusal work below, registration, reset and bootstrap.
   - A request that cannot acquire its share within the configured wait (at least a
     millisecond) is answered 503 with `Retry-After`. A hash is never computed with lower
     parameters.
   - The default budget is four times max(m, 64 MiB). An explicit budget below 64 MiB is
     refused at boot: every hash written before this release needs 64 MiB.
5. **Every refusal does the same work.** The previous release burned a dummy hash at the same
   cost as every stored hash. Now stored hashes carry two costs, the previous release's and the
   configured one, so a fixed dummy would tell an existing account from an unknown one, and a
   locked one from an unlocked one.
   - Every password refusal computes one hash at each of the two costs. The verification of the
     stored hash stands in for the one that matches its cost.
   - This holds for an unknown, locked, disabled or erased account, a wrong password, an empty,
     unreadable or key-unavailable hash, and every password-proof route.
   - Under a full budget, every one of them answers 503 alike.
   - Equality is exact for those two costs only. A hash at a third cost, which any cost change
     creates until its account signs in again, is verified at its own cost plus the previous
     release's, and is distinguishable by timing (+57 % measured). Cost changes are rare and
     upward.
   - A wrong password counts toward the lockout the moment the comparison fails, before the
     remaining work, on a context the request's cancellation does not end, and atomically
     (concurrent failures all count). A wrong password answered busy is audited as a bad
     password, with `hashing_busy` as detail. The per-email rate limit keys on the normalized
     address.
6. **Sealing is rolled out in two phases.** The release ships the code dormant. Once the
   migration step `password-hash-sealing` is applied, the deployment seals.
   - **Phase 1, dormant.** A binary of this release reads both formats but writes only the
     unsealed PHC string, with the configured parameters; the login rehash raises parameters
     only. During the rolling update and after a rollback to the previous release, every pod
     reads every hash.
   - **Phase 2, armed.** The operator applies the step with `iterion migrate epoch` once every
     server runs this release, and the step seals the existing hashes. It needs the capability
     of the same name, so the boot floor then refuses an older binary. Each server reads the
     step's ledger entry at boot and polls it (`auth.password_hash.arm_poll`, 30 seconds by
     default, at least one second). It arms for good once the entry records an apply, the fact
     the boot floor contracts on, read as a majority of the replica set acknowledged it: a
     claim a failover can still roll back arms nothing. The ledger writes every census, claim
     and apply with a majority write bounded to 30 seconds and refuses, naming the missing
     majority, on a degraded set (this amends ADR-181's runner). The majority read is bounded
     to two seconds; when it does not answer (a new primary whose majority is down) the server
     reads its local entry and arms there only on a fact a majority already acknowledged: the
     claim acknowledgement the runner records once its claim swap returned, a finished apply,
     or an `apply-done` event in the entry's history. An interrupted or re-claimed entry that
     reads `applying` therefore keeps an armed fleet armed. A later census of the step does not
     disarm it.
   - Every SSO link records the account generation its writer saw. Ending an account's
     sessions raises a link floor in the same write as the generation, and a link written
     below the floor no longer opens a session: an in-flight sign-in that read the account
     before the raise cannot leave a link that outlives it. Reconnecting with that identity
     re-stamps the link of the same account at the current generation, as a new link.
   - The arming seam is the state the sealing watcher returns: armed, unarmed or "unknown",
     with the time of its last successful read. The watcher keeps reading the ledger once
     armed. It reports a server that has not read the ledger since its boot as "unknown",
     and so again a server whose last successful read is older than three poll periods; a
     read that fails is logged and disarms nothing. Each consumer decides what
     "unknown" means. Password sealing serves unarmed with its poll running, since unsealed
     writes are readable by every binary, and an armed server stays armed. The second-factor
     enforcement of ADR-191 (#4335) makes the opposite choice on the same seam.
   - The previous release stops being a rollback target from the step's first `--apply` claim,
     not only once the step is applied. An interrupted apply finishes with `--resume`.
   - The census counts and fingerprints the ids of the accounts written before a cutoff it
     takes on the store's clock, and records that cutoff with the census. The apply's live
     census, the apply and every resume count and fingerprint against the recorded cutoff,
     never a new one, so neither a login nor a sign-up between census and apply moves them.
     The apply still seals every unsealed hash whatever the account's age, and verify counts
     them all.
   - The step's key-ring agreement runs in its `PreApply`, before the runner records the apply:
     a refused apply leaves the step censused, records no apply and arms nothing. A `PreApply`
     runs after the live census matched and before the claim's swap, on an `--apply` and again
     on every `--resume` (this amends ADR-181's runner). One that refuses writes nothing any
     reader names; one that succeeds may write, and may answer an opaque snapshot id. The
     claim's compare-and-set records that id on the entry only while the entry holds none
     (`Entry.ClaimSnapshot`), and on the `apply-start` event: a lost claim records nothing, and
     neither a re-claim after a re-census nor a resume replaces it.
   - The step's `PreApply`, the tool's `--apply` and its report refuse, naming the cause, while
     the ledger records an entry of a step their binary does not know, or while a live
     server's key-check record names a capability their binary lacks: every key-check record
     carries its server's compiled capability set. A binary that cannot see a record kind
     never reports none of it, since a key is retired on that report (ADR-191 (#4335)).
   - Agreement: each server records, under its host name and a boot nonce, the check value of
     every key id it holds and its current id, stamped by the database clock (`$$NOW`); a record
     dated in the future is ignored. A live server holding another key under a non-current id is
     logged at warn and blocks no arming: a pinned id names one key, and only the current key
     seals. A sign-in re-seals only while every live server holds the current key, the same,
     as current.
   - At arming a server re-seals the declared administrator's hash only when that hash
     verifies the password the server holds; a mismatch is left to the next boot, logged at
     warn, so a pod that booted on a declared password since rotated never reinstalls it.
   - **The window between the two.** A hash written unsealed before a pod sees the step still
     verifies. Each such verification is logged at warn and counted
     (`iterion_password_hash_unsealed_after_arming_total`), and the login rehash seals it.
7. **Losing the key ring now loses password verification too.** Replacing the key, instead of
   rotating it, loses every password. The replacement takes a new id (decision 1): a server
   refuses to boot on a new key under a pinned id, the bare key's `default` included, and its
   error names the ring form. A key whose Secret was lost is often still in the environment of a
   running server or runner: the procedure reads it back from one, checks it against the pin,
   and restarts nothing before that.
   - A database dump taken before the step still holds unsealed hashes.
   - A restore keeps the pinned key ids and drops `secrets_key_checks` before any server starts.
     `--nsExclude` cannot be combined with the oplog replay the backup relies on, so the drop is
     a separate step.
   - A key that may still be in a running pod is read back with the tool, through the server's
     own ring parser, into a private file (`iterion migrate password-hashes --export-key <id>`),
     never onto a terminal or a command line.
   - Recovery has two paths. The bootstrap administrator's declared password is re-sealed under
     the current key at boot. Every other account recovers through the email password reset,
     whose new hash is sealed under the current key.
   - A login refused because the key is unavailable is logged and audited under its own reason,
     distinct from a wrong password.

## Options considered

- **An HMAC pepper applied before Argon2id.** Rejected: a pepper cannot be rotated without the
  password, so retiring a pepper key would force every account through a reset.
- **Writing sealed hashes as soon as the release is deployed.** Rejected: during the rolling
  update, and after a rollback, a pod of the previous release reads a sealed hash as corrupt and
  refuses the login.
- **Refusing an unsealed hash once the step is applied.** Rejected:
  - it would lock out the accounts written unsealed in the window before every pod armed;
  - it guards only against a direct database write, and whoever can write the database can
    already insert a session row;
  - an unsealed hash after arming is logged, counted and sealed at the next login: it is
    visible, not silent.
- **Raising the parameters without a budget.** Rejected: an unauthenticated route would allocate
  memory on demand.

## Consequences

- **A database dump alone is no longer enough to guess passwords**: the key ring is needed too.
- **The key ring has to be backed up with the database**, and losing it now affects every
  password as well as BYOK keys. [cloud-admin](../cloud-admin.md) §2 names the recovery.
- **Rollout is sequenced**: deploy everywhere first, then apply the step. Before the step, the
  previous release stays a valid rollback target. Once the step is applied, the deployment no
  longer rolls back past this release.
- **Sealing has a ceiling.** AES-256-GCM with random 96-bit nonces is used for at most 2^32
  seals per key. Accounts plus re-seals stay far below that, and a key rotation restarts the
  count.

## Witnesses

- **Format.** A sealed hash copied to another account does not verify. A hash whose named key
  left the ring opens under another ring key and is re-sealed once armed. A hash no ring key
  opens is refused as key-unavailable, not as a wrong password.
- **Equal work.** An Argon2 call counter shows every refusal path performing exactly one hash
  at each of the two costs, and every one of them answering busy under a full budget.
- **Budget.** The default budget is never below 64 MiB, an explicit one below it is refused,
  and a stored hash is charged max(m, 8·p).
- **Rehash.** A legacy hash becomes a sealed hash with the configured parameters at the next
  login; the account's sessions are untouched and no mail is sent.
- **Concurrency.** Two service instances on one store: concurrent logins both succeed and exactly
  one rewrites. A genuine password change or an administrator's reset between verification and
  stamp is still refused.
- **Saturation.** A saturated hashing budget answers 503 with `Retry-After`; a verified login
  whose rehash cannot run still signs in.
- **Phases.** Before arming, a written hash is a plain PHC string that the previous release's
  verifier parses. Arming happens at boot or at the first poll that reads an apply record,
  never on a read error, and a census after the apply does not revert it.
- **Migration step and re-seal tool.** Census, apply, verify and re-seal run against Mongo. A
  row changed between census and apply, or during a re-seal, is not overwritten.
- **Wiring.** A cloud authentication stack built without the key ring fails a test.
