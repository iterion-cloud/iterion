# Iterion cloud — operator guide

This guide covers everything you need to **run** an iterion cloud
deployment for a team or an organisation: bootstrapping the first
super-admin, configuring SSO, managing tenants, and rotating the
secrets that gate the multitenant data plane.

For the user-facing flows (login, BYOK, OAuth-forfait), see
[cloud-user.md](cloud-user.md).

## 1. Architecture in one paragraph

`iterion server` (HTTP) and `iterion runner` (workflow executor) are
two binaries built from the same image. The server persists run
metadata + events in **MongoDB**, artifact bytes in **S3**, and
publishes work onto a **NATS JetStream** subject the runner pool
drains. Auth, multitenancy, BYOK and OAuth-forfait sit entirely on
the server side: every request is gated by a JWT that carries the
caller's active `org_id` + `team_id` (the store layer partitions on
that team id under a `tenant_id` field), and the server seals tenant-
scoped credentials per-run before the runner unseals + injects them
into the engine ctx.

## 2. Required secrets at boot

A server in cloud mode refuses to start without two values:

| Env var | Purpose | How to generate |
|---|---|---|
| `ITERION_JWT_SECRET` | HS256 signing key for access JWTs (≥32 bytes) | `openssl rand -base64 48` |
| `ITERION_SECRETS_KEY` | AES-256-GCM master key for sealing BYOK + OAuth blobs (exactly 32 bytes) | `openssl rand -base64 32` |

The server seals BYOK and OAuth blobs with `ITERION_SECRETS_KEY`, and
seals each per-run bundle under a fresh per-run key that travels in the
run message instead. Runner pods load their config with the sealer
optional ([cmd/iterion/runner.go](../cmd/iterion/runner.go)) and need no
key to open a current bundle, but their mid-run re-reads of at-rest
records want the server's key: with none, the 5-minute file-secret
refresh fails every tick and the git-credential and OAuth refreshers
never start.

The same key ring seals the account password hashes: a sealed Argon2id
hash is stored as `$iterion-sealed$v=1$<key id>$…`, sealed under the
current key and bound to its account, so a dump of the `users` collection
alone gives nothing to guess passwords against offline. A single
`ITERION_SECRETS_KEY` is the ring entry `default`. Sealing arrives in an
expand/contract sequence:

1. **Deploy the release everywhere.** It reads sealed and unsealed hashes
   and keeps writing unsealed ones, so a rollback to the previous release
   stays possible.
2. **Apply the migration**, by name — the epoch holds other steps an
   operator runs on their own schedule (`bot-sources-dsl-v8`):
   `iterion migrate epoch --census --step password-hash-sealing`, then
   `--apply --step password-hash-sealing` (`--resume --step
   password-hash-sealing` continues an interrupted apply), with the
   server's key ring in the environment. The census runs every census
   item of the epoch whatever `--step` names — the v8 items read the whole
   run store too, so time it on a restored dump before planning the
   window. Once the claim is acknowledged every server arms and its
   sign-ins seal hashes meanwhile: a resume applies whatever is left, while
   a new census followed by a new apply is refused (the store moved since
   the census). `iterion migrate password-hashes --apply`, which seals what
   is left once the step has an apply recorded, is the way out of an
   interrupted apply too; `--resume` then records the step applied. The `password-hash-sealing` step
   seals every existing hash. The census counts the accounts created more
   than five minutes before it (on the database's clock, recorded with
   it), and the apply and a resume count as of that same instant: an
   account signing up between `--census` and `--apply` refuses neither,
   and is sealed with the others. From its first `--apply` claim — not only
   once it is applied — the boot floor of servers and runner pods refuses
   any binary without the step's capability: the previous release stops
   being a rollback target.
3. **Every server pod arms sealing** within one poll of the migration
   ledger (`ITERION_PASSWORD_HASH_ARM_POLL`, YAML
   `auth.password_hash.arm_poll`, default `30s`, at least `1s`; a pod that
   boots once the ledger records an apply arms at boot, one that boots
   before says so once at warn) and writes sealed hashes from then on. A
   hash written unsealed between the migration and the arming of its pod
   is still verified and counted by
   `iterion_password_hash_unsealed_after_arming_total`; the account's next
   sign-in seals it (logged at warn with the user id where the seal is
   written). Those hashes make `iterion migrate epoch --verify --step
   password-hash-sealing` exit 1
   after the apply: run `iterion migrate password-hashes --apply`, which
   seals them once the step has an apply recorded, or let sign-ins seal
   them.

Both writers refuse a key ring that is not the servers': every server
process records at boot, and every minute after, the check value of each
key of its ring (an HMAC-SHA-384 of a fixed label under the key — never
the key) and the id of its current key, in `secrets_key_checks`, one
document per process (`_id` = host name and a nonce drawn at boot, `host`
the host name), `seen_at` stamped by the database's clock; a graceful
shutdown removes it. `iterion migrate epoch --apply --step
password-hash-sealing`
and `iterion migrate password-hashes --apply` compare every key of their
ring with every server recorded in the last five minutes (a record dated in
the database's future is invalid and ignored), and refuse — naming the key
and the servers that differ — when a live server does not hold their
current key, holds another key under its id, or seals under another current
key; when a live server holds a key id their ring lacks, or another key
under an id their ring holds; or when no server recorded at all. The step
checks before the ledger records anything of its apply, so a refused apply
neither starts the boot floor's contract nor arms a server. The report
(`iterion migrate password-hashes` without `--apply`) writes nothing and is
never refused by this agreement; the key pins below refuse it too. Run them with the servers' own `ITERION_SECRETS_KEY` /
`ITERION_SECRETS_KEYS` / `ITERION_SECRETS_KEY_ID`, servers up. **Before
`--apply`, check that every server pod appears in the report's live-servers
table**: a pod of a release older than the sealing step writes no record, so
the agreement cannot see it — and it would keep writing hashes under a ring
no one compared. The report and every tool of this binary also refuse a
store a newer binary migrated (a ledger step it does not know, a live server
recording a capability it lacks): run the newer release's tool. Liveness is
the record's age: the tools open the database only, not the queue the
fleet registry lives on, so they cannot cross-check it. A server killed
without a graceful shutdown leaves its record until it ages out of the
window; to drop it at once:
`db.secrets_key_checks.deleteOne({_id: "<host>/<nonce>"})`.

**Bounds on a slow or degraded replica set.** The writes a majority must
acknowledge, and the key agreement's reads, wait at most 30 s by default,
then refuse, naming the override that raises the bound (each a duration,
greater than zero):

| Variable | Bounds |
|---|---|
| `ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT` | every write of the migration ledger (`iterion migrate epoch`, the arming's reads stay bounded on their own) |
| `ITERION_SECRETS_KEY_PIN_WRITE_TIMEOUT` | the transaction that pins a new key id, at boot and in the tools |
| `ITERION_SECRETS_KEY_AGREEMENT_TIMEOUT` | every other database operation of the key agreement: the records, the pin reads, the index |

Set them on the servers, the runner pods and wherever the tools run.

**A key id names one key forever.** The first check value seen for a key
id is pinned in `secrets_key_pins` — insert-only, never aged out, never
updated, restored with the backups. A server **refuses to boot** when its
ring holds another key under a pinned id (`keyagreement: the secrets key
ring holds another key under an id already pinned to a key: key id
"<id>"`), and a refused ring pins nothing; a ring that matches every pin
then pins its ids not pinned yet. A Secret mistyped under an id already
pinned therefore crash-loops instead of sealing hashes no other server
opens, whether or not another server is live to compare with. A **new** id
is pinned to the first key a server boots with under it, whatever that key
is: the pins tell keys apart, never which one the operator meant — with a
Secret shared by the fleet, a mistyped new key is adopted by every server,
and the correct key is the one refused later. The arming, the sign-in's
re-seal, every new password's seal, the sealing step and both modes of
`iterion migrate password-hashes` compare the ring with the pins the same
way and refuse a mismatch. The recovery from a refused boot is the key that
id was pinned to, back under it. A genuinely new key — a replacement for a
lost one included — always takes a **new id** through the ring
(`ITERION_SECRETS_KEYS` with `ITERION_SECRETS_KEY_ID`), never a new bare
`ITERION_SECRETS_KEY`, which is the id `default` again: never reuse an id,
not even after its key is retired. A lost key's pin stays: found again, the
key goes back under its own id, alongside the current one, and opens its
hashes.

**A pin is never deleted.** A mistyped key that got pinned — a new id
whose first key was the typo, even one the fleet already seals under as
current — is recovered by keeping it, never by deleting its pin (pods still
on the typo would keep sealing under it while the pin is gone, and those
hashes would become unopenable):

1. **Keep the mistyped key under its id**, in every server's ring: it opens
   whatever it sealed.
2. **Add the intended key under a new id to the ring as it stands** — every
   key the servers hold now, the mistyped one and `default` included, plus
   the new entry —
   `ITERION_SECRETS_KEYS="<every id=key the servers hold now>,<new id>=<intended key>"`,
   `ITERION_SECRETS_KEY_ID` unchanged (the current id stays current), on
   every server; restart. Dropping any key here loses every hash it sealed.
   Then switch the current key (§8 step 2): `ITERION_SECRETS_KEY_ID=<new id>`,
   restart; then `iterion migrate password-hashes --apply` seals again under
   the new id what the older keys sealed.
3. **Retire the old ids — the mistyped one included — as §8 step 3 says**:
   an id leaves the ring only once the report exits 0 and counts no hash
   under it, every live server records the new id as current (none holds
   the old one as current), and the other at-rest records sealed under it
   (BYOK, OAuth: [secrets-reference.md](secrets-reference.md#rotating-the-at-rest-key--the-ring))
   have been rewritten. Its pin stays, and the id is never used again.

A mistyped bare `ITERION_SECRETS_KEY` is the id `default`. Which key its pin
holds is told by the boot refusal, or without booting by the report run with
a candidate key (below, "Checking a key against its pin"): if the right key
matches the pin (the typo came later), put the right key back; if the typo
is pinned, take the ring form above, the mistyped key kept as `default`.

**Checking a key against its pin**, without booting a server:
`iterion migrate password-hashes` (report mode, writes nothing) refuses a
ring holding another key under a pinned id and names the id. Run it inside
a running server pod (it validates the server's whole cloud
configuration), with the pod's own key variables replaced so only the
candidate is checked (given both forms, the ring wins, as on a server). The
candidate goes in on **stdin**, from a file — never on the command line,
where it would land in the exec request's URI, the API server's audit log,
the shell history and the pod's process list; the shell's builtins (`read`,
`unset`, `export`) keep it out of every process's arguments:

```sh
kubectl -n <namespace> exec -i <server pod> -- sh -c 'IFS= read -r k; case "$k" in ""|*[!A-Za-z0-9+/=]*) echo "candidate-key.txt holds no base64 key" >&2; exit 2;; esac; unset ITERION_SECRETS_KEY ITERION_SECRETS_KEYS ITERION_SECRETS_KEY_ID; export ITERION_SECRETS_KEYS="<id>=$k" ITERION_SECRETS_KEY_ID="<id>"; exec iterion migrate password-hashes' < candidate-key.txt
```

A file whose first line is not a base64 key — an error message, the export
refusing the terminal `-it` gave it — is refused before anything runs: `candidate-key.txt holds no base64 key`. The report's first
line names the ring it used (`key ring used: <id>
(current <id>)`). An error naming `key id "<id>"` is a mismatch. A report is a match only when
it does not list `<id>` as `not pinned — nothing compared`: under an id no
server has booted with, there is nothing to compare against.

A server compares its own ring with the other live records too. It arms
sealing only once every live server holds its current key, the same (equal
check value); until then its writes stay unsealed, the bootstrap admin's
included (logged at error, checked again at every poll). Two servers that
differ on a key that is not this server's current one do not hold back its
arming: that divergence is logged at error once, and again each time what
differs changes. Every rewrite of
a stored hash follows one rule:

- a sealed hash is never replaced by an unsealed one — a pod not yet armed
  leaves a sealed hash as it is, at whatever cost;
- a hash is sealed under the current key only while every live server
  holds that key, the same, and current — read from the live records at
  the moment of that write. Otherwise a hash rewritten at the configured cost (§2's cost
  paragraph) is sealed under the key that opened the stored one — or left
  as it is when no key is known to have opened it — and a hash behind only
  on its key is left as it is.

The bootstrap admin's reconciliation (§3) follows the same rule. A pod
that boots unarmed leaves a stored hash it can open as it is (a sealed one
stays sealed); it writes the admin's password, unsealed, only when it must
install one — none stored, another one stored, or a stored hash no key of
its ring opens (a key replaced outright: the hash still sealed under the
key the new pods lack). Once the pod arms, it checks again: with a
declared password, a stored hash that holds it and is behind on its seal or
cost is rewritten, sealed under the current key; one that does not hold
this pod's declared password, or does not open, is left as it is, said at
warn — the pod may hold a declaration the operator rotated away since it
booted — and the next boot reconciles it. Without a declared password, the
stored hash is sealed as it is, at its own cost. Nothing else: arming
installs no password, re-issues no temporary password (the one issued at
boot keeps working), leaves the admin's status, super-admin flag and
lockout as they are. A sign-in seals a hash again under the current key only after
reading the live servers' agreement at that moment — a pod of a fleet a
rollout is replacing never seals under the key the new fleet lacks.

Archives taken before the step still hold unsealed hashes, which can be
guessed offline, and restoring one needs the step applied again. A restore
drops `secrets_key_checks` before any server starts, and keeps
`secrets_key_pins` as restored ([cloud-backup.md](cloud-backup.md)). For
the v8 cut's drained window: the step applies only while servers run (it
needs live servers agreeing on the ring, and with none up it refuses), so
before draining, `iterion migrate epoch --verify --step
password-hash-sealing` must exit 0 (nothing left to seal), and inside the
window the v8 steps are applied by name, `--apply --step <id>` per step
([migration-runner.md](agents/ops/migration-runner.md#the-boot-floor)).

Losing the key that sealed a hash makes that password impossible to
verify: the sign-in is refused (audit reason `password_key_unavailable`,
the user id logged at error, never the hash). **First, before changing or
restarting anything**: a server pod still running holds the key in its
environment, and so does a runner pod of the main runner deployment — a
pool runner pod holds no key ring. Export the key of the id to check — `default` for a
bare `ITERION_SECRETS_KEY` — into a file only you can read, never onto the
terminal or a command line; the pod's own binary reads its ring exactly as
the server does, whatever spelling the Secret uses:

```sh
(umask 077; kubectl -n <namespace> exec <pod> -- iterion migrate password-hashes --export-key <id> > candidate-key.txt)
```

`--export-key` refuses a terminal as its output, but through `kubectl
exec` without `-t` its output is a pipe, never your terminal: there the
redirect is the only protection, so never run the line without it. With
`-it` the tool sees a terminal and refuses, and its refusal lands in the
file (the check below then answers `candidate-key.txt holds no base64
key`).
Check it against its pin (below, "Checking a key against its pin"), put it
back into the Secret, and restart nothing before that: a restart destroys
the last copy. Only when no running pod holds it is the key lost. The replacement key takes a
**new id** through the ring — `ITERION_SECRETS_KEYS="<new id>=<key>"` with
`ITERION_SECRETS_KEY_ID=<new id>` — never a new bare `ITERION_SECRETS_KEY`:
that is the id `default`, pinned to the lost key, and every server would
refuse to boot (the error names the ring form). The recovery is then the
declared bootstrap admin password — `ITERION_BOOTSTRAP_ADMIN_PASSWORD` **and**
`ITERION_BOOTSTRAP_ADMIN_EMAIL`, both set (§3,
[cloud-admin-guide.md §1.1](cloud-admin-guide.md#11-bootstrap-the-super-admin)),
which the next boot writes again — unsealed on a pod not yet armed, sealed
under the new id once it arms; an address another account held before is
refused, so declare one no account ever held — then a password reset by email for every
other account — a reset stores the new password under the current key. The
lost key's pin stays: if the key is found again, it goes back into the ring
under its own id, alongside the new one, and opens its hashes. Replacing
the key instead of rotating it (§8) is the same loss. A hash whose named key is gone but that another ring key opens
still verifies, and is re-sealed under the current key at its account's
next sign-in.

The `ITERION_JWT_SECRET` is server-only. Rotating it invalidates every
issued access token (users get a fresh one via the next refresh
within 30 days; refresh tokens stored in Mongo are unaffected and can
be force-revoked by clearing the `sessions` collection).

`ITERION_REFRESH_REUSE_GRACE` (a Go duration, YAML
`auth.refresh_reuse_grace`, default `30s`) is the refresh-token reuse
grace window. A refresh rotates the token it is presented and hands out
its successor; the rotated token presented again within the window
receives that same successor instead of reading as reuse — what two
browser tabs, a desktop retrying an answer it lost, or two concurrent
refreshes of one token present. Outside the window, a rotated token
presented again is reuse: its lineage — every session rotated from the
same login, the legitimate holder's and a thief's alike — is revoked, and
the account's other logins keep theirs. The window is measured on the
database's clock (`$$NOW` stamps the rotation, and the presentation is
compared with the same clock, read from the primary whatever read
preference `ITERION_MONGO_URI` names), so the replicas' clocks do not move
it. `0` disables the window (every retired token presented again is
reuse). Keep it at the default or above: it covers the shipped clients'
retries of an answer they lost — the studio presents the token again 2, 7
and 17 s after its first attempt failed, the desktop at once, within its
30-second retry deadline — and a window shorter than those turns them into
reuse. A later presentation can still fall past it: when the desktop's own
retry also loses its answer after the server handed the successor out, its
next presentation comes from its background loop 15 s or more later, can
come more than 30 s after the rotation, and then reads as reuse, which
signs that device out. A value at or above `ITERION_REFRESH_TTL` is
refused at boot, and one above 5 minutes is logged as a warning. The price of the window: a stolen refresh token
replayed within it receives the same successor the legitimate holder
received — both then hold the same lineage, and the first rotated token
either of them presents outside its window revokes that lineage.

`ITERION_AUTH_MAX_ACCOUNT_CREDENTIALS` (an integer, default `0`, read as 14)
caps the second factors and SSO links one account holds together. A TOTP
enrollment or an SSO connection past the cap is refused with 409
`credential_limit_reached`, except a restricted session's relink of the
identity a removal took, while the account holds at most the cap, and the
enrollment of a restricted session that may only enroll, while it holds at
most one past it or has no second factor or recovery codes yet; an account
already above it keeps every credential it holds. Every request of a session that owes a step-up runs an
offer search whose cost grows with the cube of the account's distinct
credentials; at 14, each of the step-up issue, the verify commit, the mailed
code's send and a sign-in stayed under 250 ms of wall time on a loaded
machine. A negative value is refused at boot, and one above 14 is logged as a
warning.

The Argon2id cost of account passwords is configurable:
`ITERION_PASSWORD_ARGON2_MEMORY_KIB` (YAML
`auth.password_hash.memory_kib`, default `65536`, 64 MiB),
`ITERION_PASSWORD_ARGON2_TIME` (`auth.password_hash.time`, default `3`)
and `ITERION_PASSWORD_ARGON2_THREADS` (`auth.password_hash.threads`,
default `4`) — RFC 9106's second recommendation. A cost below it is
accepted and logged as a warning at boot; memory above 4 GiB per hash or
more than 64 passes is refused. A stored hash under a lower cost (less
memory or fewer passes) is rewritten under the configured one at its
account's next sign-in; one under a higher cost is kept. Every refused
password — an unknown, locked, disabled or password-less account, an
unreadable hash, a wrong password — does the same work: one hash at the
configured cost and one at the cost of the releases before it (64 MiB, 2
passes, 1 lane), so neither the timing nor a busy answer tells the cases
apart. A wrong password answered busy after its comparison failed still
counts toward the account's lockout, as soon as the comparison failed —
a busy budget or a client hanging up afterwards does not skip the count,
and concurrent wrong guesses all count. A locked account refuses every
password proof, the right one included, for the lockout's duration; every
write that installs a new password clears the lockout — an email password
reset, an administrator's reset (its temporary password is usable at
once), the bootstrap admin's declared password when a boot installs it (a
new value, or one the stored hash does not hold) and its re-issued temporary
one, a password change. Accepted: whoever knows an account's address can
lock it again by guessing; the escapes are the email password reset, the
bootstrap admin's new declared password and a restart (§3), and an SSO
sign-in, which no password lockout gates. One gap is left: a hash stored at a
third cost — written before any cost change, other than both the
configured and the legacy cost — is verified at that cost, so its wrong
passwords take measurably longer or shorter than the others (+57 %
measured) until its account's next sign-in rewrites it. A hash is
rewritten at the configured cost unless its cost is strictly higher in one
total order — memory × passes, then lanes, then memory, then passes — so
every cost change is eventually rewritten at sign-in (lanes-only and
crossed ones included), two replicas configured differently never rewrite
each other's hashes back and forth, and a stronger hash is never rewritten
down. Keep cost changes rare. Lowering the cost leaves a permanent timing
gap: the hashes written at the higher cost are never rewritten down, so a
wrong password on those accounts keeps taking measurably longer than on
the accounts at the configured cost, for as long as their hashes stand. Every hash, verification and refusal of a server process shares one
memory budget, `ITERION_PASSWORD_HASH_BUDGET_KIB`
(`auth.password_hash.budget_kib`, default four hashes of the configured
memory or of 64 MiB, whichever is larger; below `65536` it is refused at
boot, since a 64 MiB hash written by an earlier release would no longer
fit): a stored hash asking for more memory than the budget is refused as
unreadable, and a request that does not get its share within
`ITERION_PASSWORD_HASH_WAIT` (`auth.password_hash.wait`, a Go duration,
default `3s`, at least `1ms`) is answered `503` `password_hashing_busy`
with a `Retry-After` (sign-in, registration, password change, reset and
forced rotation, the email change's password proof, the administrator's
password reset). Under saturation the server's heap holds about its
baseline plus twice the budget (the budget in use, and as much again for
the hashes the garbage collector has not reclaimed yet): size the pod's
memory limit for that. The figure holds under the pod's `GOMEMLIMIT`, which
the server derives at 90 % of its cgroup ceiling; with
`ITERION_MEMLIMIT=off`, or no ceiling to derive from, the collector runs
later and the peak can exceed baseline + 2 × budget by about half.

A successor counts as handed out once the refresh that writes it has
checked it and claimed it (`delivered_at`), the last step before it
answers; no refresh deletes a session it wrote. A rotation whose successor
was handed to nobody — never written, or written and never claimed,
whatever step failed after the rotation — leaves the retired token its
lineage's only credential: the token's next presentation writes or claims
that successor, if it comes within five minutes of the rotation (the
window instead, when that is longer) and before the token expires — an
outage that strikes after a rotation costs no session when the client
presents its token again within those five minutes, and signs that one
device out when it comes back later. A refresh is bounded at 20 seconds as
a whole and each of its session-store steps at 5 seconds: a store slower
than that answers the refresh with a `5xx`, without rotating the token
when the failure precedes the rotation, and leaving the rotation to the
token's next presentation within those five minutes when it follows it; a
claim whose answer is lost is a successor handed out, redelivered within
the window only. A refusal that revokes waits for its revocation's record,
at most 5 seconds — reuse detection's, or the retirement of the presented
session of an account that is disabled or pending a password change; the
pass over the other sessions runs after the answer.

A sign-out ends the lineage of the token it presents and never re-opens
its window; one whose session read or revocation record fails answers
`500` and leaves the cookies, for the client to present the token again. A
sign-out may name the session it means (`?lineage=`,
[REST API](cloud-rest-api.md)): a token of another session then signs
nothing out.

Every revocation — a sign-out, reuse detection, "sign out everywhere", a
password change, a password reset (by email or by an administrator), the
rotation an administrator forces, an administrator's disable — first
records itself in `session_revocations`: a revoked lineage, or the
account's session generation raised. That record is the revocation's
commit point, the one write it waits for and answers from: from then on
every session it covers is refused at its next refresh, and every access
token minted for one of them at its next request (below). A pass then
marks the covered sessions that are still live as revoked; it runs after
the answer, retried, and its cost follows the live sessions, not the
account's refresh history — a pass that fails, or that a restart cuts,
changes no answer, and the next revocation of the same lineage or account
runs it again. The records are kept for good (one small row per
signed-out lineage and per account signed out everywhere, never reaped): a
record is what covers a session its pass did not reach, for as long as
that session lives — and every successor is checked against the records
before it is delivered and again once it is claimed, so a refresh racing
the revocation cannot outlive it; a restore of `sessions` brings
`session_revocations` with it.

A password change, a password reset (by email or by an administrator) and
the rotation an administrator forces run one at a time per account (a
second waits up to 20 seconds for the first, then answers `409`
`credential_change_busy`), end every session of the account before the new
credential lands, and again once it landed: a sign-in reads the account's
session generation before it records itself under the password it
verified, and a password replaced since refuses it, so a sign-in with the
old password that raced the change is covered too. A failure before the
new password is committed answers `500` and leaves the password — and an
emailed reset's link — as it was; the sessions may already have ended,
since a record can land even when its answer is lost. Once the new
password is committed, a failure answers `409` `password_changed_sign_in`:
the password is changed, the link spent, the account's earlier sessions
ended, and the user signs in with the new password — and so does a change
an administrator's disable lands under: the change opens its session only
for an account still active once its last revocation is recorded, so a
re-enable later revives no session opened while the account was disabled.
A commit whose answer is lost (a request cut, a connection dropped) may
have landed: the revocation that follows a commit runs anyway, the request
answers `500`, and an emailed reset's link stays spent. An account an administrator sets pending a
password change refreshes nothing and mints nothing; a password sign-in is
sent to the forced change, and an SSO sign-in is refused until the
password is changed — by the emailed reset for an account that signs in
through SSO only. An administrator's disable lands the status first, then
ends every session, revokes every personal access token of the account and
removes every SSO identity a signed-in session connected from the account
settings; a revocation that fails there answers `500` with the account
disabled, and the console's retry revokes. "Sign out everywhere" does the
same two things too — revokes every personal access token of the account
and removes every SSO identity a signed-in session connected — the
compromise response, and the one way to end a credential minted from a
session before its revocation; a step that fails after the record answers
`503` `signout_cleanup_failed`, and the user signs in again and repeats the
request — every step is idempotent
([cloud-user §7](cloud-user.md)). The SSO identity the account was created
with, or first signed in with through SSO, stays; and the removal never
leaves an account without a sign-in method it had: an account with no
password whose every remaining identity was session-written keeps its
oldest one, so the cleanup cannot lock
its owner out of an account that signs in through SSO only (an
administrator sees the kept identity in the account's file, and the
account owner disconnects it once a password is set). Disconnecting the LAST sign-in
method of an account with no password is refused outright (`409`
`last_sign_in_method`): another provider or a password comes first. So is
disconnecting, on an account with no password, the last identity it
signed up or signed in with through SSO, whatever session-connected
identities it also holds (`409` `last_sso_identity`): a session-connected
identity may be an intruder's, and the account would keep only those — set
a password first. An identity an end voided (it signs in no more once the
account has a password) is connected again from the settings: the link is
written again under the connecting session. A
password change and a reset keep the
tokens and the identities, so a CI token survives a password change; a
reuse detection removes the SSO identities the reused lineage connected;
a sign-out keeps them.

An access token names the session it was minted for, and stands only
while that session does. Every request it authenticates first asks its
standing (`auth.Service.CheckStanding`), where the request's identity is
established and before any route runs: the token is refused (`401`) once
its session is signed out, reuse-revoked, ended by "sign out everywhere",
a password change or an admin disable, or deleted, and once its account is
disabled, erased or pending a password change; an access token that names
no session is refused outright. A read of that standing that fails
answers an explicit `5xx`. It costs three store reads per request — the
account, the session's revocation records and the session's rows — read
once although the identity middleware runs twice on most routes (around
the router, then in the route's own wrap: the second pass reuses what the
first established for the same bearer). A route behind a derivation check
(below) reads the three once more: six per request. A
session whose refresh is mid-rotation (its row retired, its successor not
written yet) still stands, for as long as that refresh can still complete
it. On top of that, the routes that mint a credential, grant or exercise
platform authority, or change or remove a credential check what the
credential presented to them may do (`auth.Service.CheckDerivation`):

- the team and org switches, and the creation of a personal access token
  (asked again once the token exists);
- the WebSocket ticket — at its mint and again at its redemption;
- the SSO link from the account settings — at its start and in its
  callback, before and again after the link is written;
- the removal of an SSO identity, the revocation of a personal access
  token, the in-app password change and "sign out everywhere";
- how an org's accounts sign in: its SSO providers and its verified email
  domains (create, update, delete, verify);
- every platform-admin route (`/api/admin/…`, the plugin routes — enable,
  disable, install, uninstall, and a marketplace plugin's install and
  uninstall, and the marketplace moderation of a public or instance-wide
  entry), which reads the super-admin flag from the account as it stands,
  not from the token: an administrator's demotion takes effect there at
  once;
- the platform acts outside the admin prefix: placing an existing account
  in an organisation (`PUT /api/orgs/{id}/members/{user_id}`), writing or
  deleting the instance-wide (`global`) memory space, and revoking another
  account's personal access token;
- the desktop SSO exchange, which hands out no session revoked since the
  IdP callback;
- the mint of a team-scoped token that outlives the credential it is
  minted from and is bound to nothing of it: a webhook token (the create
  and the rotate), a config share-link token (the create and the rotate),
  and a team invitation token (the team-scoped and the org-scoped mint).
  None of them authenticates as the account, but each opens a door that
  stays open after the minter's session is gone, so the mint is gated.

The super-admin claim itself is re-derived in the same standing check: a
token that claims the flag keeps it only while the account still is a
super-admin, so a demotion takes the platform authority away at once,
everywhere: the admin routes, and the super-admin's reach over every
team's and org's routes (`auth_authz`'s escape hatches), and every route
above that reads the flag. A read of the account that fails answers an
explicit `5xx` — the request is never judged on an unchecked claim. The
token of a demoted super-admin keeps the ordinary access of its account;
the token of a revoked one is refused, like any other.

There, it refuses the access token of a session signed out or
reuse-revoked, of an account signed out everywhere, whose password
changed, disabled or pending a password change; it refuses a personal access token
revoked, expired or gone, and any personal access token asking for a
credential of its own account — a switch, another token, an SSO link, a
temporary password — or for a team token that would outlive it — a webhook,
share-link or invitation token (`403`: a token is pinned to its team and
its own expiry); and what a route mints for the same use never outlives the
presented credential — a switched access token expires when the presented
one does, and a WebSocket ticket opens no WebSocket past it.
The team and org state a live session's access token creates — a
membership or a role, a team secret, an API key, a forge or OAuth
connection, a webhook's non-token settings — outlives that session, listed
and revocable in the team's, the org's or the account's settings; the
access token of a revoked session creates none of it, refused before any
route runs. The tokens of that state are gated:
the webhook and share-link tokens and the invitation are gated above, and
so is the webhook token a repo-bot provisioning mints through the
orchestrator. The mint travels with the chokepoint's verdict in the
request's context: the gate stamps it once its ask grants, and the three
mint primitives (a webhook token, a share-link token, an invitation)
refuse a mint whose context carries none — so the class is closed at the
primitive, whatever calls it. The provisioning's webhook token asks at the
mint rather than at the route: the orchestrator asks the chokepoint on the
line that reserves a NEW hook identity and mints under the verdict it
grants, so a repo's first enable (and the re-reservation a retired
integration makes) answers the refusal while a reconcile, a settings-only
update and the approval of such an update reuse the sealed secret, mint
nothing and are not refused. The class is every caller of the three mint
primitives, not a list of route names, and the guards read the demand in
each primitive's own body plus every caller of one
(`TestEveryTeamTokenMintPrimitiveDemandsTheVerdict`,
`TestEveryMintPrimitiveCallerLivesInTheGuardsGraph`). The door that
outlives the session is opened by a standing session only. A WebSocket opened before the
revocation is asked again: every envelope that changes a run (cancel,
pause, answer, queue a message or cancel a queued one, bump a loop, raise a
budget) checks the standing of the credential the socket was opened with —
its account, its session, a personal access token's row (whose expiry and
revocation both close the socket at the next tick), the access token's own
expiry left out — AND re-derives the scope the upgrade resolved once: the run's team,
the caller's standing there, the super-admin reach — read from the account
as it stands now. A refused credential answers an error and closes the
socket (close code `1008`, a reason starting `credential_refused`); a
lost scope — a
membership removed, a demotion — answers `forbidden` on that envelope and
leaves the socket's reads alone; a read that does not complete refuses
that envelope (`standing_unavailable`, `scope_unavailable`) and keeps the
socket. A run socket that only reads stops at
its absolute lifetime — 2 hours, `ITERION_RUN_WS_MAX_LIFETIME` — and its
client opens another, presenting a credential again (close code `1000`, a
reason starting `lifetime_reached`). The post-mortem shell and the Browser-Live CDP
bridge ask the same question every 30 seconds while they are open
(`ITERION_RUN_SHELL_WATCH_PERIOD`, `ITERION_RUN_BROWSER_STANDING_PERIOD`):
the standing of the credential AND the scope the upgrade resolved, read
from the account as it stands now. A refused credential closes either
surface (close code `1008`, a reason starting `credential_refused`); a
scope the
caller no longer holds — a membership removed, a demotion, a run whose
team is gone — closes it too (close code `1008`, a reason starting
`scope_lost`): every such reason is its token followed by the cause,
never the bare token, and neither surface has an envelope to refuse, so a
lost scope closes it, the shell saying so on an error frame before the
close. A standing read that does not complete is no verdict: it keeps the
surface open. The bridge counts its incomplete reads and closes after
three consecutive ones (close code `1008`, a reason starting
`standing_unavailable`)
instead of driving the run's Chromium on a credential nobody could
re-check; the shell counts nothing and has no envelope to refuse — it
stays open until its idle or lifetime cap ends it. The duration knobs honour a stated
override, and one they cannot parse or stand behind a non-positive value
is named in the boot log — never silently replaced
([environment variables](environment-variables.md)). A session written before
lineages were recorded is its own root, and a retired one presented again
names no family: its reuse revokes the whole account, as reuse detection
did before.

`sessions` stores no refresh token: the successor is re-derived from the
presented token under a key derived from `ITERION_JWT_SECRET`, so rotating
that secret also ends the window for the tokens rotated just before. The
desktop SSO ticket store (`desktop_sso_tickets`) rests no credential either
([#2635](https://github.com/iterion-cloud/iterion/issues/2635)): the IdP
callback DEFERS a desktop login — the ticket stores the account, the lineage
the session will be born under and the landing team, keyed by the ticket's
SHA-256, never the ticket — and the session, its refresh token included, is
minted when the desktop redeems the ticket. No refresh token exists while a
ticket waits, so none rests in the collection, in the oplog, or in a backup
([cloud-backup.md](cloud-backup.md)), and an unredeemed ticket leaves no
live session behind — there is none to revoke at its expiry. A REFUSED
desktop sign-in (an account pending a password change, an IdP error) never
leaves the desktop waiting out its timeout either: the callback redirects
the refusal's `sso_error` code to the desktop's own loopback listener
(validated at the flow's start, `safeDesktopRedirect`), so the app reports
the reason at once. A document
written before this shape (the ticket in plaintext as `_id`, a whole login
with its refresh token as `result`) answers no redemption — its `_id` is no
hash a redemption computes — and the TTL index reaps it.

Upgrading from a release without session lineages (before #1668) is a
rollout constraint: pods of both releases serve the same `sessions` while
a rolling update overlaps them (the chart's default, `server.strategy`
RollingUpdate with `maxSurge: 100%`). For the sessions an old pod touches
during the overlap, guarantees above do not hold:

- a refresh served by an old pod writes a successor outside any lineage,
  so a reuse a new pod detects later revokes the lineage without that
  successor, which stays live — it and every successor rotated from it,
  each refresh extending it by `ITERION_REFRESH_TTL` — for as long as it
  keeps being refreshed, until its account is signed out everywhere;
- a sign-out served by an old pod moves the retired token's `revoked_at`
  and keeps its rotation record, so a new pod still completes that
  token's successor afterwards;
- "sign out everywhere", a password change or a reset served by an old
  pod revokes the sessions it finds and records nothing, so it reaches
  neither a successor a new pod writes afterwards nor a refresh of a new
  pod racing it;
- after a "sign out everywhere" served by a new pod, a session an old pod
  writes is born under generation zero, refused at its first refresh on a
  new pod;
- a credential an old pod mints skips the derivation checks above — a
  personal access token presented there still switches team and mints
  another token, a revoked session's access token still mints one — an old
  pod's platform-admin and credential-removal routes check nothing but the
  token, and a "sign out everywhere" an old pod serves revokes no personal
  access token and removes no SSO identity;
- an access token an old pod mints names no session: a new pod refuses it
  on every request (`401`), so a user signed in on an old pod signs in
  again once a new pod serves them;
- an SSO identity an old pod links records no session, and neither does one
  linked before this release: "sign out everywhere" and a disable keep it,
  like the identity an account was created with. Review the identities
  connected to the accounts used during the overlap (the account's file in
  the console lists them): only the ACCOUNT OWNER can remove one — Account
  → Connected SSO, with a live session — except an account's last sign-in
  method, which the server refuses to remove until another provider or a
  password is in place; there is no admin route that removes another
  account's identity. For an identity nobody can account for, disable the
  account and reset its password: the owner then signs in with the
  temporary password and disconnects the identity, and an account with a
  password loses every session-written identity at the next "sign out
  everywhere".

A rollback to a release before #1668 runs the old code over the new rows:
they keep working as plain sessions, and every guarantee of this section
that rests on the records ends with it. Upgrade with
`server.strategy: {type: Recreate, rollingUpdate: null}` — Helm merges the
chart's default `rollingUpdate` block into a `type: Recreate` given alone,
and Kubernetes refuses a Recreate strategy that carries one — so no old
pod serves once a new one does, at the cost of the rollout's downtime; or
accept those effects for the overlap and sign the accounts used during it
out everywhere afterwards: those with a `sessions` row the overlap wrote
without a `lineage`
(`db.sessions.distinct("user_id", {lineage: {$exists: false}, issued_at: {$gte: <overlap start>}})`),
and those an old pod revoked during it — on a small deployment, every
account.

## 3. Bootstrap the first super-admin

Set `ITERION_BOOTSTRAP_ADMIN_EMAIL=ops@example.com` on a fresh
deployment. On the first boot of an empty `users` collection the
server creates a pending account. Boot logs the event and account id only.
Once the pods finish starting, run `iterion admin mfa reset --email <address>`
at a protected interactive terminal. Change the temporary password on first
sign-in. A restart before the records step may supersede it. See the
[recovery procedure](cloud-admin-guide.md#11-bootstrap-the-super-admin).
Unset `ITERION_BOOTSTRAP_ADMIN_EMAIL` on the next deploy if appropriate.

**Declared admin — the recovery path.** With
`ITERION_BOOTSTRAP_ADMIN_PASSWORD` set **as well as**
`ITERION_BOOTSTRAP_ADMIN_EMAIL`, the account is declarative: created
active with that password and reconciled to it at every boot — its
password rewritten when it drifted or no longer opens (a lost key, §2),
its lockout cleared only when a boot installs the password — a boot that
finds the declared password already in place leaves a lock standing (says
so at warn), so pod starts give a guesser no fresh attempts; the way out of
a lock is a new declared password and a restart
([cloud-admin-guide.md §1.1](cloud-admin-guide.md#11-bootstrap-the-super-admin)).
An account under the declared email is created at boot when none exists —
on any deployment, since the address is reserved (below); without a
declared password, only on an empty users collection, and otherwise the
boot warns "declare ITERION_BOOTSTRAP_ADMIN_PASSWORD to create it".
An address another account held before — it is in that account's address
history (an admin whose address moved while undeclared, an account that
left it) — is not created: the boot logs a warning naming that account and
goes on, and the deployment has no declared admin under that address. While
it is declared, the address is reserved, so moving the account back is
refused (409). Either declare another address, or: remove
`ITERION_BOOTSTRAP_ADMIN_EMAIL`, restart, move the account back to the
address from the console, declare it again and restart — that account is
then the declared admin, under the declared password.
Keep **both** set on this path: the password alone is ignored, and the
boot says so at warn
(`ITERION_BOOTSTRAP_ADMIN_PASSWORD is set without ITERION_BOOTSTRAP_ADMIN_EMAIL`).

No account can be created under the declared address: open signup, an
invitation, an SSO or an org-SSO first sign-in refuse it (409, audited as
`declared_address`) — only the declaration creates that account. And a
reconcile that installs the declared password, grants the super-admin flag
or re-activates the account — at boot, or when a pod arms sealing — runs
under the account's credential-change claim and ends everything the account
minted, before its write and again after it: every session, every personal
access token, every SSO link (session-written or SSO-written), said at
warn. An account that held the address before it was declared, or an
intruder who used a leaked declared password, keeps nothing of the account
itself once the operator rotates the declared password and restarts. What
the intruder did with the super-admin's rights is another matter, found in
the audit log (§9) over the exposure window: `auth.login.succeeded` for the
account (its IPs and user agents), `user.updated` (`super_admin_changed`:
another account promoted), `user.password_reset`, `user.email_changed`,
`user.erased`, `pat.created`, `member.added` / `member.role_changed`,
`org_member.added` / `org_member.role_changed`, `invitation.created`,
`org_sso.created` / `org_sso.updated`, `secret.created` / `byok.created`.

## 4. Helm chart — `charts/iterion`

```bash
helm install iterion ./charts/iterion \
  -f ./charts/iterion/values-prod.yaml \
  --set secrets.auth.create=false \
  --set secrets.auth.existingSecret=iterion-auth
```

Production rolls the auth bundle out-of-band (sealed-secrets,
external-secrets, manual `kubectl apply` of a Secret with the same
env-var names). The chart's `secrets.auth.create=true` path bakes
values into the release record — convenient for kind/dev, never
appropriate for prod.

The auth Secret expected by `secrets.auth.existingSecret` must hold:

```yaml
stringData:
  ITERION_JWT_SECRET: "..."
  ITERION_SECRETS_KEY: "..."
  ITERION_BOOTSTRAP_ADMIN_EMAIL: "ops@example.com"  # optional
  # Per-provider secrets — only needed when the matching OIDC is
  # enabled in the chart's config.auth.oidc block:
  ITERION_OIDC_GOOGLE_CLIENT_SECRET: "..."
  ITERION_OIDC_GITHUB_CLIENT_SECRET: "..."
  ITERION_OIDC_GENERIC_CLIENT_SECRET: "..."
```

Public OIDC info (issuer URL, client IDs, scopes, public URL) lives
in the **ConfigMap** through `config.auth` in `values.yaml` — no
need to land it in the Secret.

### Why a moving tag shows up in the browser first

Pin `image.digest` rather than `image.tag` — the reference, the trade-off and
the `--set image.tag` no-op it creates are in
[cloud-deployment.md](cloud-deployment.md#pinning-the-image). What that page does
not say is how the hazard *presents*, and it presents in the studio before it
presents anywhere else.

The SPA's assets are content-hashed per build. With several builds in one
ReplicaSet — an HPA scale-up pulls whatever the moving tag means at that pod's
start time — the browser takes `index.html` from one replica and asks for chunk
hashes only that build carries. The misses land on another replica. Nothing in
the API misbehaves; the studio simply does not boot. Sampling ONE asset URL
repeatedly is what identifies it (see the troubleshooting table); reading the
manifest is not, because each replica's manifest is self-consistent.

Two consequences:

- **`kubectl rollout restart` is not a repair** under a GitOps controller with
  self-heal. It writes an annotation the controller reverts, restoring a
  template that still matches the running ReplicaSet — so no pod is recreated,
  nothing changes, and `rollout status` still reports success. Deploy by
  changing the digest in git.
- **Re-resolve the digest immediately before writing it.** The publisher can
  build the same commit more than once; a digest resolved from a tag five
  minutes earlier is already a guess.

### Serving under several hostnames

A deployment reachable under more than one name has one browser origin's worth
of cookies, `sessionStorage`, CSP and WebSocket-origin allowance *per name* —
four silently divergent copies. `config.auth.canonicalRedirect: true`
(`ITERION_CANONICAL_REDIRECT=1`) sends browser **document navigations** arriving
on any other host to `ITERION_PUBLIC_URL`, with a 302.

It never redirects anything under `/api/`, and never a non-navigation. Inbound
webhooks keep answering on whichever host the forge was configured with, as do
the CLI, the SDK and the health probes — which is the point: consolidating the
browser must not break the integrations that were handed the other name.

Off by default. `ITERION_PUBLIC_URL` is also set on deployments legitimately
reached by another name — a port-forward to localhost, an in-cluster Service
DNS, a preview host — and redirecting those moves the operator off the instance
they asked for. Turning it on without a `ITERION_PUBLIC_URL` carrying both a
scheme and a host is refused at startup, in every mode.

`ITERION_PUBLIC_URL` must be a **bare origin** while this is on. A path prefix
is meaningful elsewhere in that value — the OIDC redirect URI is built as
`${PUBLIC_URL}/api/auth/oidc/<name>/callback` — but the redirect targets the
origin alone, so a navigation would land on the right host at the wrong path.
That pairing is refused at startup rather than half-honoured.

**Check the proxy before flipping it.** The comparison needs the host the
*client* addressed, which it takes from `X-Forwarded-Host`, falling back to
`Host`. A proxy that rewrites `Host` to an internal Service name *and* omits
`X-Forwarded-Host` leaves neither, so every navigation is redirected to a
target whose host can never match — an unbounded loop taking the whole browser
surface down. ingress-nginx satisfies this by default (it preserves the client
`Host` and sets `X-Forwarded-Host`); a chart or mesh that sets
`nginx.ingress.kubernetes.io/upstream-vhost`, or an equivalent rewrite, does
not. Verify on the deployment, not on the class of proxy.

### Legal pages (`config.legal.*`)

A public deployment owes its visitors a legal notice, a privacy policy,
terms of use and an accessibility statement. Their content is
**deployment configuration**, never part of the image or the database
([ADR-160](adr/160-legal-content-is-deployment-configuration.md)): the same
bundle serves every operator, so the publisher, the DPO and the hosting
provider are yours to declare, through the same GitOps commit as
`config.auth.publicUrl` or `config.smtp.from`.

```yaml
config:
  legal:
    contactEmail: contact@example.org          # mailto: on every page
    accessibilityStatus: non_compliant         # non_compliant | partially_compliant | compliant
    accessibilityDate: "2026-11-03"            # optional, YYYY-MM-DD
    accessibilityRate: ""                      # percent from a full audit; must match the status
    documents:                                 # markdown, keyed by slug
      mentions-legales: |
        # Éditeur
        …
      confidentialite: |
        …
      accessibilite: |
        …
      cgu: ""                                  # empty = not published, no link
```

The chart renders the non-empty documents into a `<release>-legal`
ConfigMap mounted read-only at `/etc/iterion/legal` and sets
`ITERION_LEGAL_DOCUMENTS_DIR`; a text change rolls the server pod
(`checksum/legal`). `config.legal.existingConfigMap` mounts a ConfigMap you
manage elsewhere instead (keys `<slug>.md`; setting inline `documents` beside
it is refused at render). The chart cannot see that ConfigMap's content, so
a change to it reaches the server only through a rollout you trigger — a
checksum of your own in `server.podAnnotations`, or `kubectl rollout
restart`; until then a pod that restarts serves the new text beside pods
that serve the old. The server reads the directory once at startup and
refuses to start on a file that names no document (`mentions_legales.md`)
or an empty one, rather than publish half a surface; a cloud server that
publishes no document at all starts with a WARN in its log.

The contact is a bare address (`contact@example.org`, not
`Iterion <contact@example.org>`): it is published as a `mailto:` link. The
accessibility rate must match the status as the RGAA statement model reads
it — `compliant` = 100, `partially_compliant` = 50 to under 100 (and then
required), `non_compliant` = under 50 or no full audit; the server refuses
a contradiction at startup.

What the deployment serves: `GET /api/legal/{slug}` (public, rate-limited
per IP in its own bucket)
for `mentions-legales`, `confidentialite`, `cgu`, `accessibilite`; the
studio page `/legal/<slug>` (`lang="fr"`, markdown rendered, raw HTML
escaped); links to the **configured** documents only — product home footer
with the « Accessibilité : <état> » mention, sign-in card, sidebar (or the
foot of the `config_editor` and restricted shells), public catalogue, plan
du site — and a `mailto:` contact. A document you did not
configure is a 404 and no link, never an empty page.

Templates to fill with your DPO (the fields of the official models, and
the recourse to the Défenseur des droits for the accessibility statement):
[docs/legal-templates/](legal-templates/README.md). Publish the statement
as `non_compliant` until a full RGAA audit gives a rate.

## 5. SSO providers

| Provider | Required values | Notes |
|---|---|---|
| Email + password | nothing — built-in | Argon2id (cost configurable, §2), each hash sealed under the secrets key ring. See [second factors](cloud-admin-guide.md#delivery-and-activation-of-second-factors) |
| Google | `clientId` + `clientSecret`, redirect URI `${PUBLIC_URL}/api/auth/oidc/google/callback` | Standard Google Cloud OAuth client, type "Web application" |
| GitHub | `clientId` + `clientSecret`, callback URL `${PUBLIC_URL}/api/auth/oidc/github/callback` | OAuth App (NOT GitHub App), scopes `read:user user:email` |
| Generic OIDC | `issuerUrl` + `clientId` + `clientSecret` + `displayName`, `scopes` defaulting to `openid email profile` | Discovery-based; works with Keycloak, Auth0, Azure AD, Okta, … |

First-time login behaviour depends on `ITERION_SIGNUP_MODE`:

- `invite_only` (default): a first SSO login by an unknown user is
  refused — the OIDC paths read no invitation token — and the callback
  redirects to `/login?sso_error=login_failed`; a GitHub login whose
  teams match a configured allow-list is admitted whatever the mode.
  Whatever the mode, an SSO login of an account an administrator set
  pending a password change is refused with
  `/login?sso_error=password_change_required`, and the login page names
  the exits.
  Invitations gate `POST /api/auth/register`, where the token must
  match the email.
- `open`: the server auto-provisions a personal team and lets them
  in.

Recommended for most deployments: `invite_only` + a super-admin
inviting initial team owners.

## 6. Tenant management

Teams = tenants. Every Run, Event, Interaction and run-scoped
credential bundle is partitioned by `tenant_id` at the Mongo
level (compound indexes on `(tenant_id, status, created_at)` and
`(tenant_id, owner_id, created_at)` on `runs`; `(tenant_id, run_id, seq)`
on `events`). Tenant scoping is enforced via context: the server
auth middleware stamps `tenant_id` into the request ctx after JWT
decode, and `pkg/store/mongo` augments every query with that filter
unless the ctx is privileged (super-admin, runner bootstrap, the
`migrate` tool).

### Organisations & quotas

The full org admin runbook (create org, set quotas, suspend/read-only,
invite members, watch usage, mint PATs, triage the DLQ) lives in
[Iterion Cloud admin guide](cloud-admin-guide.md). The exact denial reasons +
HTTP semantics + Prometheus metrics every quota emits are in
[quotas-and-limits.md](quotas-and-limits.md).

Also wired and admin-readable:

- **Audit log** — `/api/admin/audit` (platform) +
  `/api/teams/{id}/audit` (tenant), 400-day retention. Action token
  list and filter params in
  [Iterion Cloud admin guide §1.5](cloud-admin-guide.md#15-audit-log).
- **Personal access tokens** — `/api/me/tokens` (mint / list / revoke /
  regenerate / disable / enable / purge);
  platform ceiling via `ITERION_PAT_MAX_TTL` (90 days unless set, `none`
  for none, an invalid value refuses startup; read at mint and at every
  use, so it binds tokens minted before it). See
  [Iterion Cloud admin guide §2.6](cloud-admin-guide.md#26-personal-access-tokens-for-ci).
- **Agora devices** — `ITERION_AGORA_ENABLED` for the server, then a switch
  per organization; token lifetime via `ITERION_AGORA_TOKEN_MAX_TTL`. See
  [Iterion Cloud admin guide §2.7](cloud-admin-guide.md#27-agora-devices).
  The relay's retention, rates and volumes: `ITERION_AGORA_*`,
  [§2.8](cloud-admin-guide.md#28-what-the-agora-relay-keeps).
- **SMTP** — `ITERION_SMTP_*` env (or the chart's `config.smtp` +
  `secrets.smtp`); without it the `LogMailer` falls back to the log
  fallback and `/api/server/info` advertises `email_enabled=false`.
  See [Iterion Cloud admin guide §1.9](cloud-admin-guide.md#19-smtp-configuration).

Roles inside a team:

| Role | Can read runs | Can launch | Can manage members | Can manage team API keys |
|---|---|---|---|---|
| `viewer` | yes | no | no | no |
| `member` | yes | yes | no | no |
| `admin` | yes | yes | yes | yes |
| `owner` | yes | yes | yes | yes |

Plus the global `is_super_admin` flag, which bypasses every team
check and surfaces the `/admin` admin pages.

## 7. BYOK + OAuth-forfait — operator perspective

Users register their own credentials through the admin UI; iterion
seals them at rest with `ITERION_SECRETS_KEY`. There are two
storage tracks:

1. **API keys** (BYOK): per-team or per-user, optionally flagged
   `is_default`. Resolution order at run launch: per-run override →
   user-default → user-other → team-default → team-other → env.
2. **OAuth-forfait**: one record per kind (Claude Code, Codex) and per
   owner — a user, a team, the org tier or the platform tier
   ([secrets-reference.md](secrets-reference.md)). The blob is the
   verbatim `credentials.json` / `auth.json` the official CLI writes
   locally; iterion never reads its plaintext except to refresh and to
   materialise it just-in-time in a per-run `tmpfs` mount on the runner.
   A forfait is a **consumer subscription — an individual licence**; see
   [oauth-forfait.md](oauth-forfait.md#what-a-forfait-is-and-is-not) before
   lending one to a shared deployment.

**Subscription-OAuth billing guard.** A Claude Pro/Max OAuth subscription
*works* on API-direct backends when the token reaches them, but Anthropic bills
third-party clients against the subscription's separate **extra-usage** balance
rather than the plan's limits. The cloud-uploaded Claude credential is bridged
to `claw` and `claude_code`; it is **not yet** mapped into pi's agent dir/env
(pi can use an ambient/local subscription token). iterion warns on each direct
use (`secrets.SubscriptionOAuthNotice`) and permits it by default.

**On a shared instance you probably want to refuse it**: spending an
operator's extra-usage balance is a cost decision taken on behalf of
everyone using the deployment. Set
`ITERION_FORBID_SUBSCRIPTION_OAUTH=1` on the runner — it closes both
the per-run credential path (`secrets.GuardSubscriptionOAuth`, called
from `claw_backend.Execute` and the pi backend) and the env path (the
provider constructor in `pkg/backend/model/registry.go`). `claude_code`
and `codex` are unaffected: they spawn the vendor's own CLI, which
draws on the plan normally. Pinned by
`pkg/secrets/subscription_oauth_test.go`; rationale in
[ADR-085](adr/085-pi-as-execution-backend.md).

**There is no global "disable OAuth-forfait" switch.** The chart has no
`oauthForfait.*.enabled` key: `config.auth.oauthForfait.{anthropicClientId,codexClientId}`
only set the client ids the server uses to *refresh* uploaded blobs and, for
Anthropic, to run the browser connect flow; the Anthropic one is defaulted to
the public Claude Code client when unset, so connect and refresh work whether
or not you set it ([oauth-forfait.md](oauth-forfait.md#configuration)).
Leaving the Codex id empty changes nothing either, as long as the Anthropic
id is not cleared too: the refresh worker derives the client id from the
uploaded `auth.json` itself (`pkg/secrets/oauth_refresh.go`), so an explicit
`codexClientId` is only an operator override. (An explicit empty
`anthropic_client_id` in a server config YAML clears the default; with both
ids empty the periodic refresh sweep does not start, for either kind —
`oauthRefreshWorker` in `pkg/server/server_lifecycle.go`. That refuses no
forfait: blobs stay usable until they expire.) The `/api/me/oauth/*`, team, org and admin OAuth routes
always stay reachable.

What an operator who wants the strict BYOK path actually controls, lever by
lever — each one covers a different delivery channel, and none of them
reaches every backend:

| Lever | Where | What it closes | What it leaves open |
|---|---|---|---|
| `secrets.forfait.enabled: false` (chart default) | `values.yaml` → runner `envFrom` | The **pod-level** forfait delivered through the `iterion-forfait` Secret: that `envFrom` is not rendered | A `CLAUDE_CODE_OAUTH_TOKEN` (or subscription `ANTHROPIC_AUTH_TOKEN`) key placed in the `iterion-llm` Secret — the runner mounts that Secret whenever `secrets.llm` names one, independently of the forfait flag — reaches the same ambient env (`charts/iterion/templates/runner-deployment.yaml`); and forfait blobs sealed in the DB (user, team, org, platform tier) are still resolved per run |
| No platform-tier forfait blob | `iterion remote admin llm oauth` (list / `delete <kind>`), studio *Admin → LLM credentials* | The **deployment-wide** forfait every tenant with nothing of its own would inherit | Users and teams can still connect their own |
| `ITERION_FORBID_SUBSCRIPTION_OAUTH=1` | runner env (`config.extraEnv`) | Spending a **Claude** subscription token on **`claw` and `pi`** — the per-run credential path (`secrets.GuardSubscriptionOAuth`) and the env path (`pkg/backend/model/registry.go`) — and the **ChatGPT** forfait on pi's `openai-codex` bridge; forwarded into the sandbox | **`claude_code` and `codex` are never affected**: they spawn the vendor's own CLI, which draws on the plan normally (`pkg/secrets/credentials.go`, `pkg/backend/detect`). A forfait that reaches a `claude_code` node is spent. `claw`'s ChatGPT forfait is not guarded by this flag — the next row governs it |
| `ITERION_OPENAI_USE_OAUTH=0` or any `OPENAI_BASE_URL` | runner env (`config.extraEnv`), crosses into the sandbox | `claw`'s ChatGPT-forfait path (host `~/.codex` and the run's uploaded Codex blob). Never set `1` to close it: `ITERION_OPENAI_USE_OAUTH=1` is the opposite switch, it forces the forfait over an `OPENAI_API_KEY` | The `codex` backend, which reads its own `CODEX_HOME` seeded from the run's blob; pi's `openai-codex/*` provider |
| Credential pool off, or kept to its default audience | per org: `iterion remote pool policy --enabled=false` (or the audience flags), studio *Team → Credential pool*; per donor: `iterion remote pool pause` / `withdraw` | Runs of **other people** drawing on a member's lent Claude or ChatGPT subscription — the pool tier and its fallback door ([credential-pool.md](credential-pool.md)). A pool ships disabled | An enabled pool serves any run in its audience that holds no credential of its own; `ITERION_FORBID_SUBSCRIPTION_OAUTH=1` does not disable it — a lent Claude forfait still runs on `claude_code` |

So "no consumer subscription spends on this instance" is not one flag: it
is the first two rows (no pod secret, no platform blob), a check that the
`iterion-llm` Secret carries no subscription token, the credential pool
off (or a policy for what it lends — a lent forfait is still its donor's
individual licence, spent on someone else's run), plus a policy for the
user-, team- and org-connected forfaits. The studio's team and platform
OAuth pages carry a standing warning banner (plus a persistent toast at
connect time), and the credential-pool tab carries its own; the org tier
has no studio surface — it is connected from the CLI (`iterion remote orgs
oauth set <kind>`) and carries no warning — and nothing refuses any of
them. Rationale for the
claw/pi guard in [ADR-085](adr/085-pi-as-execution-backend.md); the matrix
of which backend consumes which credential is in
[cloud-llm-credentials.md](cloud-llm-credentials.md).

## 8. Rotating the master key

A single `ITERION_SECRETS_KEY` is the ring entry named `default`. Rotate
it through the ring (`ITERION_SECRETS_KEYS` + `ITERION_SECRETS_KEY_ID`,
[secrets-reference.md](secrets-reference.md#rotating-the-at-rest-key--the-ring))
in two restarts:

1. **Add the new key to every server's and runner's ring**, the old one
   still current: `ITERION_SECRETS_KEYS="default=<old b64>,<new id>=<new b64>"`,
   `ITERION_SECRETS_KEY_ID=default`. Restart every server pod and every
   runner pod of the main runner deployment (a runner opens the at-rest
   records it reads during a run with the same ring; pool runner pods hold
   no key ring): each now opens what the new key seals. `<new id>` must be an id no key ever had.
   The first pod to boot with `<new id>` pins it to its key, whatever that
   key is (§2): a pod booting later with another key under `<new id>` is
   refused, naming the id, but a mistyped key in a Secret the whole fleet
   shares is adopted by every pod. Check the new key before the restart;
   a mistyped one already pinned is kept under its id and the intended key
   takes another new id (§2: a pin is never deleted).
2. **Switch the current key**: `ITERION_SECRETS_KEY_ID=<new id>`, restart
   the same server and runner pods.
   New seals use it; records and password hashes sealed under `default`
   still open.
3. **Re-seal, then retire**: `iterion migrate password-hashes` reports the
   password hashes by the ring key that opens each (`current: <id>`
   first); `--apply` seals again under the current key every hash it does
   not open under its own name, and prints the counts once written
   (sign-ins re-seal the active accounts anyway). It refuses a ring that
   does not match the key pins, and `--apply` also refuses unless every live
   server holds the current key, the same and current, and holds no key id
   the ring lacks or holds differently (§2); the refusal names the key and
   the servers (also in `--json`, as `error`, with no count when nothing
   was counted). It lists each live server's current key. Retire the old key only once that report
   exits 0 and counts no hash under it, every live server records the new
   id as current, and the other at-rest records have been rewritten
   ([secrets-reference.md](secrets-reference.md#rotating-the-at-rest-key--the-ring)).
4. **Keep the retired key offline** for as long as an archive sealed
   under it is retained — 13 months in the cold tier
   ([cloud-backup.md](cloud-backup.md)): restoring that archive needs it.

An old key that reappears — an archive restored, a hash the report counts
as unopenable naming it — goes back into the ring **alongside** the key
that replaced it, never instead of it: the current key stays the
replacement, and the report then re-seals what the old key opens.

Replacing the key outright instead — a new key without the old one in the
ring — makes every sealed record unreadable, and now every sealed password
too. If the old key is lost rather than compromised, first read it back from
any server pod (or main-deployment runner pod; pool runner pods hold no key
ring) still running, before restarting anything (§2,
"Losing the key"). The new key takes a new id through the ring,
`ITERION_SECRETS_KEYS="<new id>=<key>"` with
`ITERION_SECRETS_KEY_ID=<new id>`, never a new bare `ITERION_SECRETS_KEY`
(the id `default`, pinned to the old key: every server refuses to boot). The
recovery is the declared bootstrap admin password (§3: `ITERION_BOOTSTRAP_ADMIN_PASSWORD`
and `ITERION_BOOTSTRAP_ADMIN_EMAIL`, both set), then a password
reset by email for every other account (§2); the old key's pin stays, and
the old key, if found again, goes back under its own id alongside the new
one.

Roll such a replacement out with a **Recreate** rollout — every old server
stopped before a new one starts — not the chart's rolling update (full
surge): for that one deploy, give the chart
`server: {strategy: {type: Recreate, rollingUpdate: null}}` (a values
file; `null` removes the default `rollingUpdate`), with the new Secret,
then restore the default strategy on the next deploy. While old pods still
run beside new ones, a
registration, a password change or a reset served by an old, armed pod is
sealed under the key being replaced, and is lost once the old pods leave.
If a rolling update cannot be avoided, hold registrations, password changes
and resets until every old pod is gone.

For the BYOK and OAuth records the path stays:

1. Have all users re-paste their API keys + OAuth blobs.
2. Drop the `api_keys`, `oauth_credentials` and `run_secrets`
   collections (or wait for users to overwrite their entries).

Phase G in the public roadmap will add envelope encryption (master
key in KMS, per-tenant DEKs) so rotation is a single MongoDB
update.

## 9. Audit log

The audit log is a persistent, queryable collection
([pkg/audit](../pkg/audit/audit.go), `audit_events`, Mongo TTL 400 days):
every control-plane mutation (orgs, teams, members, invitations, secrets,
bindings, webhooks, tokens, DLQ) and every **sign-in** — accepted or
refused, every provider — as one row with actor, action, target, IP (the
client's address without its port — a forwarded header is read only from a
peer inside `ITERION_AUTH_TRUSTED_PROXY_CIDRS`, otherwise the immediate
peer's, which behind an ingress is the ingress pod's; see
[trusted proxies](environment-variables.md#trusted-proxies-server)),
user-agent and a small `meta`. Two scopes: tenant rows
(`GET /api/teams/{id}/audit` the team-keyed ones, team admins;
`GET /api/orgs/{id}/audit` the org-keyed ones, sign-ins included, org
admins) and platform rows
(`GET /api/admin/audit`, super-admin), filterable by `action`, `actor`,
`from`, `to`. The action tokens and the sign-in rules — an accepted sign-in
is an org row of the account, a refused one a platform row carrying the
attempted address only as a peppered digest, a refresh writes nothing — are
in the [admin guide §1.5](cloud-admin-guide.md#15-audit-log) and
[ADR-157](adr/157-authentication-events-join-the-audit-log.md).

Every run launch writes one `run.launched` row on the run's team — the
user, webhook principal or daemon that launched it, the run id, the bot,
the trigger (delivery or schedule id when one caused it), IP and
user-agent when a request served it; a fork writes `run.forked` naming
its parent ([ADR-158](adr/158-run-launches-join-the-audit-log.md)).

Beside it, every run that seals credentials gets ONE `INFO` line on the
publisher side naming each funded slot with its tier and fingerprint —
never plaintext (`logGrantedCredentials` in
`pkg/server/cloudpublisher/publisher.go`):

```
cloudpublisher: credentials GRANTED for run=<id> — <tier>(oauth:<claude_code|codex> fp=<fp>), <tier>(api_key:<provider> fp=<fp>), …
```

`<tier>` is the run's `credential_tiers` vocabulary: `oauth-forfait` (a
user or team connect), `org`, `pool` (a contributor's lent subscription,
including the pool's fallback door), `platform`, or `byok` for a tenant API
key. A forfait slot is the one written `(oauth:<kind> …)`, whatever tier
filled it — including a forfait restored after its usage window was skipped.
The grep that catches every forfait-funded run, one line per run:

```
grep -E 'credentials GRANTED for run=.*\(oauth:(claude_code|codex) '
```

The per-tier lines stay as detail on *how* the walk chose: `oauth-forfait(<user|team>)
used run=… owner=… kind=… fp=…`, `org credential used … slot=<kind>`,
`platform credential used … slot=<kind>` (the last two shared with API
keys), `run <id> runs on a pooled contributor credential (donor=…)`, and
`window-closed forfait RESTORED for run=… kind=… fp=…`. None of them alone
covers every tier; the `GRANTED` line does.

One channel never reaches this log: a subscription token placed in the
runner's own env (the `iterion-forfait` Secret, or a `CLAUDE_CODE_OAUTH_TOKEN`
key in `iterion-llm`). The publisher does not see it; at most it warns
`no credential resolved for run=… the runner falls back to its env` when it
sealed nothing. That channel is proved closed by the Secrets' key names
(§7), not by the log.

Plumb the `GRANTED` line into your log aggregator (Loki, ELK, Datadog) and
add a dashboard panel — useful for cost attribution, and it is the audit
evidence of which runs a subscription actually paid for: since no lever in
§7 refuses a forfait on `claude_code`, these lines (with the run's
`credential_tiers`) are how an operator proves "no consumer subscription
served production" rather than asserting it. The grep is pinned against
the line the publisher writes by
`pkg/server/cloudpublisher/forfait_audit_grep_test.go`.

## 10. Backup & restore

The data plane's durable state lives in Mongo (runs, events,
identity, sealed secrets) + the blob bucket (artifact bodies). The
backup + restore drill — including the
"the bucket copy starts after the Mongo dump ends" invariant — lives in
[docs/cloud-backup.md](cloud-backup.md). The published objectives are
RPO 24 h / RTO 8 h, and the drill log in that page is their witness
([§ Recovery objectives](cloud-backup.md#recovery-objectives),
[§ Drill log](cloud-backup.md#drill-log)). Run the restore drill
quarterly against a sacrificial namespace; an unverified backup is no
backup.

## 11. Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| Studio blank; console shows `/assets/*.js` blocked — as a disallowed MIME type (`text/html`) on replicas without this fix, as a 404 on replicas carrying it | Replicas are serving different builds — `image.tag` is a moving tag and a scale-up pulled a newer one. A mixed fleet shows both symptoms at once | Pin `image.digest` (§4). Confirm first: `kubectl -n <ns> get pods -l app.kubernetes.io/component=server -o custom-columns=NAME:.metadata.name,IMAGEID:.status.containerStatuses[0].imageID` — more than one digest across those pods means this. (`<none>` is a pod still pulling, not a second build) |
| Server boots fine, every workflow fails at `unseal run_secrets` | The sealed record does not open under the per-run key the run message carries — the seal binds the tenant, the runner pool and the run id | Relaunch the run: each bundle is sealed for one run and expires after 24h |
| `/api/auth/login` returns 401 with no logs | DB connection healthy but `users` collection empty | Set `ITERION_BOOTSTRAP_ADMIN_EMAIL`, restart the server, use the offline reset on a protected terminal |
| OIDC redirect lands on the SPA but immediately bounces back to `/login` | `ITERION_PUBLIC_URL` doesn't match the redirect URI registered with the IdP | Update either side; the URI must equal `${PUBLIC_URL}/api/auth/oidc/<name>/callback` |
| Anthropic calls fail with `refusing to spend a subscription OAuth token outside the vendor's own CLI` | The runner has `ITERION_FORBID_SUBSCRIPTION_OAUTH=1` and resolved subscription credentials for a `claw` or `pi` node (the pi check can see an uploaded credential even though that upload is not yet a pi auth source) | Keep the guard and configure tenant BYOK / switch to `claude_code`, or deliberately remove the guard after accepting Anthropic's separate extra-usage billing |
| Anthropic reports that the subscription extra-usage balance is empty | A permitted `claw` call, or pi with ambient/local subscription auth, exhausted the separate balance | Replenish/enable extra usage, configure BYOK, or route the node through `claude_code` to use plan limits |
| Users can't see other team members' runs | Working as intended — tenant scoping. Super-admins see everything via `/admin` | n/a |
