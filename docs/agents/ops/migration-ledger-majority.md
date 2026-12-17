# Migration ledger — its twins, and what needs a majority

## The twins

| Store | Ledger | Written |
|---|---|---|
| filesystem | `<store root>/schema_migrations.json` (`format: 1`) | under `schema_migrations.json.lock`, atomic rename |
| Mongo | `schema_migrations` collection, `_id` = step id | insert / filtered replace |

Both pass `migratetest.LedgerContract`; the runner contract and the kill
witness run on both (`pkg/migrate` for the filesystem, `pkg/store/mongo` for
Mongo — the package CI's `mongo-conformance` job already runs). A missing file
or collection is an empty ledger, and nothing creates either until a step
records something. An entry (16 MiB at most on Mongo) keeps the head of
census notes and of an apply error (`migrate.Recorded*Bytes`); the output
has all.

## What needs a majority

The Mongo twin of the migration ledger (`schema_migrations`,
[`pkg/store/mongo/schema_migrations.go`](../../../pkg/store/mongo/schema_migrations.go))
writes every swap with majority write concern, whatever the connection
string asks, bounded at 30 s (`mongostore.LedgerWriteTimeout`); it reads
from the primary (`readpref.Primary`, pinned whatever the URI's read
preference), as does every read of the migration database
(`OpenMigrationDatabase`). A write a majority did not acknowledge in time is
`migrate.ErrLedgerUnacknowledged`: the primary may hold it already, and it
replicates once the set is whole.

| Operation | On a replica set missing its majority |
|---|---|
| `--census` | refused by name ("a census is recorded in the ledger, which needs a majority"); run it again once every member is back |
| `--apply` / `--resume` (the claim, the apply's end) | refused by name; a refused claim may stand on the primary — it already refuses the previous release at boot — and replicates once the set is whole; then `--resume` continues |
| `--verify` | answers its remaining count (exit 0 at zero) and says its record was not written: the record is best effort, bounded at 10 s |
| the boot floor | reads the primary's own entry: a claim counts at once |
| password hash sealing's arming | reads at majority (`migrate.CommittedReader`, 2 s), else the primary's own entry, arming there only on a claim a majority acknowledged: the claim's acknowledgement (`ApplyRecord.ClaimAcknowledgedAt`, a swap the runner writes once the claim's swap returned, on `--apply` and `--resume`), a finished apply, or an `apply-done` event in the history (kept through a re-census and a refused re-claim). A bare claim, a refused one included, arms nothing |
| the migration database's reads (census counts, apply, verify, the password-hashes reseal) | from the primary, whatever the URI's read preference: a lagging secondary would under-count |

A primary elected while its majority is down (a PSA set that lost its
primary, or whose primary restarted with the secondary down) answers no
majority read until the set heals: the arming's fallback is what keeps an
armed fleet arming on such a primary.

## The bounds, and their overrides

Each wait on a majority is bounded, 30 s by default, and every bound has an
operator override, set on every server, runner and tool process (a Go
duration, positive; anything else refuses the process at start):

| Variable | Bounds |
|---|---|
| `ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT` | a migration ledger swap (census, claim, apply) |
| `ITERION_SECRETS_KEY_PIN_WRITE_TIMEOUT` | the transaction that pins a new secrets key id |
| `ITERION_SECRETS_KEY_AGREEMENT_TIMEOUT` | every other key-agreement operation (the pin reads, the key-check records, the TTL index) |

A majority read that does not answer and falls back to the primary's own
view — the sealing arming's ledger read, the pins' read — says so at warn,
with its cause.
