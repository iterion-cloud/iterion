# Migration runner — `iterion migrate epoch` and the boot floor

**Read it for** migrations, the v8 census and boot refusals.

The ledger tracks counts, apply and verification for each [step](../../../pkg/migrate/migrate.go) in
`pkg/migrate/steps/<name>`. In v7.x no [step](../../../pkg/migrate/epoch/epoch.go)
is `Boot`. An empty or missing ledger passes.

| Step | Store | Changes |
|---|---|---|
| `bot-sources-dsl-v8` | Mongo | bot sources via `iterion fix --to v8` ([report](../../migrations/v8.md#stored-bot-sources-in-iterioncloud)) |
| `password-hash-sealing` | Mongo | every bare password hash, sealed while servers run (a capability, not `Boot`: [rollout, drain order](../../cloud-admin.md#2-required-secrets-at-boot)) |
| `pair-order` | Mongo | routing pairs, codex → claw (see package docs) |
| `mfa-records-armed` | Mongo | [Rollout](../../cloud-admin-guide.md#delivery-and-activation-of-second-factors) and first-claim snapshot |
| `mfa-enforcement-armed` | Mongo | [Activation](../../cloud-admin-guide.md#activate-mfa-policy-enforcement) after records |
| `mfa-step-up-armed` | Mongo | [Action step-ups](../../cloud-admin-guide.md#activate-action-step-ups) after enforcement |
| `exact-births` | both | none: the flip, `iterion_exact` build only ([step](../engine/exact-fleet-barrier.md#the-exact-births-step)) |

## The step contract

A step implements `migrate.Step`:

| Method | Receives | Contract |
|---|---|---|
| `Census` | `Source`, read-only | fingerprint of the snapshot read + count of records to change; writes nothing |
| `Apply` | `Target`, writable; `expected` | refuses (`CountMismatchError`) when the live count is not `expected`; idempotent |
| `Verify` | `Source`, read-only | records still to change; 0 = done |
| `Requirements` | — | compiled capabilities `Apply` needs; `Boot` = the floor waits for it; `FleetEmpty` = an empty fleet registry at census and claims ([rule](../engine/exact-fleet-barrier.md#composition-the-census-wants-an-empty-registry)); `QueueDrain` = reads the queue |
| `AppliesTo` (`Scoped`, optional) | `Backend` | false + why: reported `not-applicable`, nothing run or recorded |
| `PreApply` (optional) | `Target` | before the apply's swap; a refusal leaves ledger and records as they were |
| `Abortable` (optional) | — | the apply writes only the ledger: [`--abort`](#abort) may remove its entry |

The read-only `Source` carries an `fs.FS` confined to the store root or a
`ReadDB` exposing reads only, refusing an aggregation ending in
`$out`/`$merge` (`ErrReadOnly`); reaching around it is a review defect.
Fingerprint with `migrate.NewFingerprint` over the records in a stable order.
Handles a step needs (fleet registry, queue, blob) are `Source`/`Target`
fields the CLI wires.

## What the runner guarantees

- `--apply` re-takes the census first: a different fingerprint is refused
  (`ErrSnapshotMoved`), a different count too (`ErrCountMismatch`), and the
  `censused → applying` transition is a compare-and-swap on the entry's
  revision, state and census fingerprint (`ErrLedgerConflict` to a racer).
- A step with no census is refused (`ErrNoCensus`); so is one needing a
  capability the binary lacks (`ErrCapabilityMissing`).
- An apply that fails or is killed leaves the entry `applying`. `--apply`
  then refuses (`ErrInterrupted`); `--resume` re-censuses what is left, takes
  the apply over with a new token and finishes it.
- A census-bound step (`ApplyCensused`) is held to the live census's `Bound`
  (else `Fingerprint`). Its `ErrSnapshotMoved` with nothing changed on a
  first `--apply` returns the entry to `censused`, pre-claim `Apply`
  restored: `--census`, then `--apply`. `apply-done` records the census
  applied under.
- Applying an applied step with nothing left is a no-op recorded as
  `apply-noop`; records to change again are refused (`ErrDrift`) until a new
  census.
- `--resume` does not lease: a previous apply still alive fails its next
  ledger swap, but both may write meanwhile (steps are idempotent).
- An `applying` entry belongs to its apply, running or interrupted (the
  ledger cannot tell them apart); its final swap expects the revision it
  wrote. `--census` (going on to the next step) and `--apply` refuse it
  (`ErrInterrupted`); only `--resume` writes it, from its apply record and a
  live census, even with no census recorded. `--census` swaps from the entry
  it read before counting: an apply ending meanwhile makes it fail
  (`ErrLedgerConflict`) and the step stays `applied`.
- `--verify` records only on an `applied` step; on a `censused` or
  `applying` one it reports the remaining count, `pending`, and records
  nothing, so it can watch an `--apply`. A
  verify recorded while `--apply` replays an `applied` step fails the
  replay (`ErrLedgerConflict`); rerun it.

## The ledger — two twins, one contract

Filesystem (`schema_migrations.json`) and Mongo (`schema_migrations`): their
storage, contract and what needs a majority are in
[migration-ledger-majority.md](migration-ledger-majority.md).

## Running it

```
iterion migrate epoch --census   # count + fingerprint, read-only on records
iterion migrate epoch --apply    # apply in order, verify each at zero
iterion migrate epoch --resume   # --apply, continuing an interrupted step
iterion migrate epoch --verify   # exit non-zero unless all applied at zero
iterion migrate epoch --abort --step <id>   # remove one entry, recorded
```

`--step <id>` (repeatable) narrows the run. The store is the Mongo database
when `ITERION_MODE=cloud` (the pod's environment),
else the filesystem store of the working directory or `--store-dir`.
`--json` prints `{mode, backend, location, steps, preflight, unknown, error}`
(`preflight`: `--census` only, [below](#the-v8-census-preflight)). An
`unknown` entry is a step this binary does not know; `apply_recorded` says
the ledger records an apply of it, which the floor refuses (text: `censused
after an apply`). A cloud census opens the database without the store's
`EnsureSchema`.

## Abort

`--abort --step <id>` removes the entry of a step whose apply writes only
the ledger (`migrate.Abortable`) while it is `censused` or `applying`: a
compare-and-delete on revision, state and census fingerprint
(`ErrLedgerConflict` to a racer) that records who, when and the entry with
its history beside the ledger (Mongo `schema_migration_aborts`, same
transaction; file `schema_migration_aborts.json`, written first). The step
is absent again; the floor never reads the record. A census then inserts it
at a revision no runner of the removed entry holds. Refused, nothing written
(`ErrAbortRefused`): another step, no entry, a finished apply (`applied`, or
censused or claimed after one): restore the dump
([v8 runbook](../../migrations/v8.md#rolling-back-the-window-abort-or-restore-the-dump)).

## The boot floor

The cloud server and every runner pod read the ledger right after opening
the Mongo store (`migrationFloor.enforce`, `cmd/iterion/migrate_floor.go`) —
before the other schema ensures, the fleet registry join, the epoch claim and
a runner's queue bind — and refuse to boot when an entry is
`applying`/`applied` for a step this binary does not know (a newer binary
migrated the store), was applied under a capability it lacks
(`compiledCapabilities()`), has a state it
does not know, or when a `Boot` step is not applied. A `censused` entry of
an unknown step passes (a newer binary's rehearsal) unless it records an
apply, which a census of an applied step keeps: an older binary still
refuses it, and a `Boot` step refuses until the next `--apply`.

The floor guards what the steps change in Mongo, not the NATS streams and KV
buckets a refused process has already ensured.

Servers recheck the floor on joining the fleet and poll explicit arms.
Run `--apply` only once the previous generation is drained — no fleet
registry member runs a binary that does not know the step. `iterion migrate
to-cloud` and `iterion migrate orgs` write into the cloud store
without checking the floor: run them with a binary that knows every step
the ledger records.

**Escape hatch:** `--skip-migration-floor`, one flag per process (`iterion
server`, `iterion runner`), boots it anyway, logging each
overridden refusal at error level (`migration floor skipped`) whatever the
log level; the other process's floor stays closed.
Local mode does not check the floor.

## The v8 census preflight

`--census` also runs the census items of
[`pkg/migrate/preflight`](../../../pkg/migrate/preflight/preflight.go):
named, versioned counts of what the store holds that the v8 cut
must drain, answer or carry. They read through the read-only `Source` and
record nothing; an unchanged store gives the same report and fingerprint.
`--json` carries them under `preflight`, `refs` naming the records to act
on. An item with nothing to count on a backend reports `applies: false` and
why, never 0; a source that is not a run store (a root without `runs/`, a
database without `runs`) fails the census. A new item implements
`migrate.CensusItem`, joins `preflight.Items()`, and bumps `Version()` when
what it counts changes.

| Item | Counts |
|---|---|
| `runs-to-drain` | runs not terminal, plus `failed_resumable`, by status |
| `human-queue` | `paused_waiting_human`, `paused_operator`, `failed_resumable` (A5, decision C of #4375) |
| `cancelled-runs` | `cancelled` by `end_reason:<reason>` (a legacy message counts `pr_closed`); `refs` for L6-14 |
| `forge-gated-runs` | runs to drain holding a forge publish grant on a pull request |
| `dlq-parked-runs` | runs whose failure code is `DLQ_PARKED` |
| `run-references` | records naming no live run: run-store tables, runs' links (`parent_run_id`, `forked_from`, delegation, lineage root), the platform's pointers by `collection.field` (board cards included); FS: run dirs without `run.json`, deleted ones still holding records, the same links, the pointers' local twins, `.run-data-v1`, `worktrees/` and `merges/` |
| `untenanted-documents` | run-store documents without `tenant_id` (Mongo) |
| `pre-lineage-sessions` | refresh sessions without a lineage (Mongo) |
| `orgs` | teams with no org, or a gone one; orgs by status (Mongo) |
| `memory-entries` | memory documents by space visibility (Mongo) |
| `scratch-banks` | gzip'd scratch banks of parked runs (FS; the cloud keeps them in the bucket) |
| `fleet-registry` | the nodes: NATS, out of the handle's reach, so `applies: false` naming the read |

### Runbook: at T-weeks, T-7, T-1 and in the window

Operator steps, on prod only at the operator's go; time the census on the
R1 restored dump first: it reads every run-keyed collection.

1. **Drift.** The cluster runs what GitOps holds: the generation check of
   [sync liveness](../../cloud-deployment.md#verifying-that-an-infra-apps-push-landed-argocd-sync-liveness),
   and the pods' `imageID` against the pinned digests.
2. **Backups as deployed.** Read the applied CronJobs (the Mongo dump, the
   `backup.*` tiers) against [cloud-backup.md](../../cloud-backup.md):
   schedule, destination, last success, each bucket copy starting after its
   dump ended.
3. **Proof of an S3 copy.** List the latest dump and copy at the
   destination (`rclone lsl`), compare object count and a sampled checksum
   with the source, keep the listing beside the census report.
4. **Census.** In a pod with the server's environment:
   `iterion migrate epoch --census --json > census-<date>.json`. Compare
   fingerprints across runs: equal means nothing the items read moved.
5. **What the census does not reach.** The dead-letter streams, one page
   per call: `iterion remote api GET '/api/admin/dlq?limit=200&cursor=0'`,
   again with `cursor=<next_cursor>` until 0, `&pool=<name>` per dedicated
   pool, to match `dlq-parked-runs` and export; the fleet registry:
   `iterion remote api GET /api/admin/fleet`, empty during `--apply`; from
   the bucket copy, the scratch banks and the per-run key spaces' run ids,
   against the live runs.
6. **Gate.** `human-queue` at 0, its runs answered, exported or exempted by
   name on the v8 migration page; `forge-gated-runs` at 0; the DLQ exported.
   `cancelled-runs`: a named loss, listed for L6-14, not gated. Every
   other count is carried by a step or named as a loss.
