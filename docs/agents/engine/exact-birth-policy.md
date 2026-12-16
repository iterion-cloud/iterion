# Exact birth policy

Which data format and protocol a new run is born with, and who decides it.
The lane that qualifies the `iterion_exact` build is
[the qualification lane](exact-qualification-lane.md); a birth's identity and
publication are in [run birth](run-birth.md).

ADR-181 D2, D4 and D5a (`pkg/store/birth_policy.go`). `store.BirthPolicyOf` is
token ∧ ledger state ∧ platform capability, read inside each birth's lock or
transaction, never at `store.New`, `store.Open` or `mongo.New`. Its zero value
births legacy (format 1 × protocol 0); exact is Exact × Incarnation (format 2 ×
protocol 1), never format 2 × protocol 0.

| Ledger state | Policy |
|---|---|
| absent | legacy (the genesis row is P15a's) |
| censused, applying, unknown | every birth refused, `ErrBirthRefused` |
| applied | exact with the token and the platform, refused otherwise |

- **Token**: `exact-births/1` from `store.CapabilityTokens` (no build) or the
  test grant `storetest.GrantExactBirths(t)`. The grant is tag-only, refused
  outside a test binary, revoked in `t.Cleanup` and process-wide: a granted
  test is not parallel.
- **Ledger state**: no store records the step before P15, so every store reads
  absent. Under the tag, `storetest.SetExactBirthsLedger(t, s, state)` sets the
  state of one handle.
- **Platform**: atomic no-replace publication on FS (Linux, macOS); a blob
  store with exact-format artifacts on Mongo.

**The creation boundary.** `store.ResolveBirth` is the seam of every spec
birth: it reads the policy and the parent and returns the binding the store
mints. `store.ResolveLaunchBirth` calls it for a
launch preimage: FS `newRunFromSpec`, under the store lock, and under the
per-ID reservation in a reserved `Publish`; Mongo `resolveLaunch`, in a
transaction on the primary, which `CreateRunWithValueFormat`,
`SealRunLaunch` and `runBirth.Publish` share. Each of these births re-reads
both (`LaunchResolution.Verify`) inside the lock or transaction its write
holds and refuses a binding, or an inherited provenance, that moved since its
read: on FS a sealed birth's `Insert` and a reserved `Publish`, under the
store lock, before the exclusive create or the rename; on Mongo
`insertRunLaunchIn`, in the insert's transaction. A whole-document birth
(the `SaveRun` create branch, `SaveParkedLaunchRun`) calls
`store.RequireLegacyBirth`; a stale save of a missing run is a conflict, not a
birth. `TestEveryBirthPathConsultsThePolicy` parses the module, every build
tag included, and holds its creation paths to the inventory `birthPaths` both
ways, each down to a consult. A creation path is a declaration named as one,
or one that writes a run document through a birth primitive: the FS exclusive
create, a file write naming `run.json`, a rename or link onto it or onto the
run directory, an insert or an upsert on the Mongo runs collection. Three
primitive holders that birth no run are exempt by name. It reads syntax: a
path held in a variable, an upsert option or insert model built in another
declaration, and a write through a helper it does not name escape it.

**Open windows.** Mongo `saveRun` reads the policy outside its write, before
its insert-only upsert, in no transaction. The FS store lock is in-process: a
ledger transition another process makes between the re-read and the write
is not excluded. Outside a tagged test the ledger reads absent, so neither
window opens; they are P15a's to close.

**Two kinds of birth.** `store.NewRunInvocation` leaves the binding to the
store. Its caller sets neither format nor protocol; a child's context carries
its parent's binding, and the child shares the parent's format, protocol and
observed birth (D4) or is refused. An explicit binding (the legacy creators,
`NewLegacyRunInvocation`, the value-format suites) is honoured while the store
births legacy; once it births exact, only Exact × Incarnation is born. The
`CreateRunWithValueFormat` fallback for a store without
`RunValueFormatCreator` births protocol 0 only and refuses any other protocol
with `ErrRunDataCapability`.

**Fork** (P7b): legacy, a root `NewRunInvocation`, then its save; Exact, a
`FreezeRunLaunch` birth parked before its checkpoint (a Mongo transition
unsets keys an Exact checkpoint needs); a legacy parent:
`runview.ErrForkOfLegacyRun`.

## The launch preimage

ADR-181 D3 (`pkg/store/run_launch_preimage.go`). A birth is one insert of a
frozen `store.RunLaunchPreimage`:

| Phase | Call | What it may do |
|---|---|---|
| 0 | `FreezeRunLaunch` | copy the launch through the exact run codec, stamped as a creation spec is (`stampLaunchFacts`); hold a refused input as legacy reads it back. Refuse a field the store mints, a checkpoint, a projection, an input no record holds: the only refusal before any effect |
| 1 | `Admit` | join the admission outputs once each: injected inputs, pinned providers, credential stamp, content boundary, execution context, park. An output already set is refused, never overwritten |
| 2 | `SealRunLaunch` | the store reads its policy and the parent, mints birth ID, epoch, timestamps, format and protocol, and encodes the document once. It writes nothing. An Exact birth of an input phase 0 read back is refused (`SealLaunchBirth`), after phase 1's effects: compensate them |
| 3 | granular writers | post-birth fields only, never a second save of the preimage |

`store.PersistLaunchBirth` is the guarded birth P8 calls. It seals before
the guard, hands the guard the birth's `Insert` (database operations on the
sealed bytes only), and returns the born run only once the guard returned
nil: a sealed birth (`store.RunLaunchBirth`) hands out no receipt of its
own, since its `Insert` may run in a transaction the caller still aborts. A
replayed transaction inserts the same bytes under the same birth ID. After an
abort there is no row and no receipt, and an uncertain commit is reported as
not persisted. A park shares the insert: on Mongo an insert-only upsert whose
second stage is `SaveParkedLaunchRun`'s arming; the FS store, hosting no park,
refuses one. `CreateRunWithValueFormat` births through the same seal and
insert on both stores, on Mongo in a transaction of its own: called on a
context that carries a running transaction, it commits independently and
returns a committed run (`TestMongoCreatorCommitsInItsOwnTransaction`). With
no guard, `PersistLaunchBirth` commits the same way
(`TestPersistLaunchBirthWithoutAGuardCommitsInItsOwnTransaction`): its insert
joins a transaction of the context only when the guard marked it as its own
(`store.WithLaunchTransaction`), as `MongoStore.WithSchedule` marks the one it
runs its write in. Under a guard that runs no transaction
(`MemoryStore.WithSchedule`), a transaction of the context is the caller's,
and the birth commits in a transaction of the store's own
(`TestMemoryScheduleGuardBirthJoinsNoCallerTransaction`,
`TestMemoryScheduleGuardBirthCommitsTheRunItsReceiptNames`). When the insert
of a birth or a creator meets a write conflict in its own transaction, it
reads the run ID through the context's and refuses at once an ID that
transaction sees (`run <id> already exists`): the insert would otherwise retry
on that uncommitted row until the server kills the caller's transaction
(`TestOwnTransactionRefusesARunIDTheCallersTransactionHolds`). A read that
fails there (another client's transaction, a read preference other than
primary) refuses with its cause
(`TestOwnTransactionRefusesAConflictItCannotReadThrough`); a failure the
driver labels transient (a context transaction the server already aborted)
keeps its label, and the insert is retried until the holder leaves, the
context ends or the driver's 120 s budget runs out. The read cannot tell the
caller's uncommitted row from a committed run its older snapshot still sees:
an ID deleted after that snapshot is refused as `already exists` while
another transaction holds it. Without a conflict
it reads nothing through the context's transaction: a read there would fix
the snapshot of a caller's transaction that has run no operation yet, before
the store's commit, and hide the run from the caller's next read
(`TestOwnTransactionReadsNoCallerTransactionWithoutAConflict`).

A reserved birth is refused under a guard, the reservation unspent
(`store.ErrReservedBirthUnderGuard`): `Publish` consumes it on entry and a
guard may replay its write.

**Field phases.** `runFieldPhases` classifies every `store.Run` field as
launch (immutable after the birth, what the post-birth stamp compares), execution,
minted, or split; `ExecutionContext` and `Budget` are split by sub-field;
`BirthBudget`, the caps an Exact birth grants, is launch.
`TestEveryRunFieldIsClassified` fails on a field nobody classified.

**The runtime preimage and the post-birth stamp (P5).**
`runtime.Engine.LaunchPreimage` (`pkg/runtime/launch_preimage.go`) is the
one builder P6, P7 and P8 birth through: the launcher's own facts (run ID,
inputs, bot, repository) stamped with `stampRunMetadata`, the list of every
fact the engine writes, then frozen; a fact both state differently is
refused, the execution context the stamp keeps included, frozen normalized
as the first execution saves it. `runResolveDoc`
starts a run bound Exact × Incarnation on a store whose policy births Exact
(`startsExact`) without a save: before the pickup transition, and only
when it is queued or running (any other status is refused on its status),
`compareBornExact` applies the stamp to a copy and compares it with the born
run (`store.RunFieldDifferences`, exact encoding, a split field by
sub-field), so a refusal writes nothing and a queued run stays queued.
Equal, nothing is written. Other budget caps, none looser than the birth's
(`BirthBudget`, frozen by the builder, kept on an Exact birth only, never
the snapshot an earlier start wrote), are the start's own, written through
`SetRunBudgetSnapshot` as a resume writes its; on a record without
`BirthBudget` such a start is refused (`ErrNoBirthBudget`). Any other
difference, a cap looser than the birth's included, is a
`LaunchContradictionError` naming the first field, launch fields first. An
Exact start infers no bot origin (a stated one compares); the builder
infers one for its launch alone, never on the engine. Inputs compare
in their value class: decoded from JSON without the exact codec (the
queue's vars) they are refused, so such a consumer passes none and the born
ones stand. A legacy run, and an explicit Exact binding
on a legacy-policy store (no preimage), keep the stamp and save. Resume
never reaches this stamp, so a re-stated override runs and the born one
stands. Witnesses: `TestLaunchPreimage*` (among them
`...CarriesEveryFactTheStampWrites`, a source census against the launch
fields), `TestLegacyRunKeepsTheStampAndItsSave`, and, tagged,
`TestExactStart*`, `TestExactRestart*`, `TestExactFirstStart*` and their
`TestMongoExact*` twins.

**Witnesses.** `TestScheduleGuardReplaysASealedLaunchBirth` and
`TestScheduleGuardAbortLeavesNoBirthAndNoReceipt` (`pkg/cloudsched`) drive
the real schedule guard on Mongo. Their Exact twin is
`TestMongoExactLaunchReplaysTheSealedBirthThroughTheScheduleGuard`
(`pkg/store/mongo`, tagged). The guard's transaction reads on the primary,
whatever the URI prefers: a read in a transaction under another preference
fails (`TestScheduleGuardBirthsOnAStoreThatPrefersASecondary`, a child; its
tagged Exact twin, a root, plain and parked). The seal-to-insert window is
held on both stores by `TestLaunchBirthInsertRefusesAParentMovedSinceTheSeal` and
`TestMongoLaunchBirthInsertRefusesAParentMovedSinceTheSeal`, and, tagged, by
`TestLaunchBirthInsertRefusesAPolicyMovedSinceTheSeal` and
`TestMongoLaunchBirthInsertRefusesAPolicyMovedSinceTheSeal`: the insert
re-reads the policy and the parent, and writes nothing once either moved. A
reserved FS `Publish` is held the same way between its read and its rename
(`TestReservedPublishRefusesAParentMovedSinceItsRead`; tagged,
`TestReservedPublishRefusesAPolicyMovedSinceItsRead`).

**The D7 layout appendix.** `pkg/store/testdata/exact-layout-d7.tsv` freezes
the protocol-1 storage layout #3507 shipped, one row per domain. Its cells
are held by `TestExactLayoutAppendix*` in `pkg/store`, `pkg/store/mongo`
(collections, keys, indexes, TTLs) and `pkg/store/blob` (S3 keys). A layout
change edits the appendix in review.
