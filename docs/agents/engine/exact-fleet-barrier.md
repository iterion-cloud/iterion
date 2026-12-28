# Exact fleet barrier

A fleet check: every live server and runner advertises `exact-births/1`.
It is the `exact-births` step's barrier over the fleet registry (ADR-181
P14), dormant: no build carries the token, and [the step](#the-exact-births-step)
names the token but holds the registry empty
([composition](#composition-the-census-wants-an-empty-registry)).
The token and the birth policy:
[exact birth policy](exact-birth-policy.md); the tagged lane:
[the qualification lane](exact-qualification-lane.md); the runner and its
ledger: [migration runner](../ops/migration-runner.md).

## The rule

`migrate.CheckExactBirthsFleet(ctx, reader)` (`pkg/migrate/fleet.go`) is
`migrate.CheckFleet(ctx, reader, []string{store.ExactBirthsToken})`: one read
of the fleet registry, every member held to the token, every refusal joined
in one error.

It is a point-in-time witness: it never watches the registry, even when its
reader is a `FleetWatcher`, so a process that registers, or joins and
leaves, after the read goes unseen. The claims of a `FleetGuard` step go
through `Runner.guardClaim` instead, which refuses them when no registry is
bound. A claim (the first, a retry from the same census, or one after a
re-census) and the resume of a claim whose acknowledgement was never
recorded run `checkMembers` over a `WatchFleet` window of 2×`ClockSkew`,
every intervening registration included; the resume of an acknowledged
claim is held against one read (`CheckFleet`).

| Fleet | Answer |
|---|---|
| no reader | refused |
| the registry cannot be read | refused, the read's error wrapped (`errors.Is` finds it) |
| a member without the token | refused, the member named by role and instance |
| a member without capabilities (a binary older than the field) | refused |
| a member of a role this build does not know | refused |
| no live server | refused |
| every member advertises the token, draining and old-epoch ones included | nil |

The barrier copies nothing: it is `CheckFleet` and its member check
(`checkMembers`), the ones a `FleetGuard` step's census and claim run
(`Runner.censusStep`, `Runner.guardClaim`, `pkg/migrate`) and the server's arm
poll (`migrationArm.poll`, `cmd/iterion/migrate_floor.go`). A member that
advertises more than the token passes: the requirement is a subset test.

An unreadable registry is never a pass. The engine floor warns and passes on
the servers' builds when it cannot read the registry, because a bot push
must not wait on it; a migration cannot be attested by members nobody saw.

## The tokens in presence

Each server and runner writes its registry record (`queue.FleetMember`, NATS
KV `iterion-fleet-presence`) through
`Conn.NewPresence(role, instance, pool, capabilities...)`
(`pkg/queue/nats/presence.go`), which copies the capabilities into
`FleetMember.Capabilities`. The two calls, in `runRunner`
(`cmd/iterion/runner.go`) and `runServer` (`cmd/iterion/server.go`), pass
`advertisedCapabilities()...` (`cmd/iterion/migrate_floor.go`), which
returns `compiledCapabilities()`:

- the epoch's compiled capabilities (`compiledEpoch().Capabilities`), then
  the capability tokens, each once, in that order;
- the tokens come from one seam, `var capabilityTokens =
  store.CapabilityTokens`. Only a test swaps it, restoring it in
  `t.Cleanup`, and such a test never runs in parallel.

`store.CapabilityTokens` returns nil in every build of this tree, the
`iterion_exact` qualification build included: only the flip (P17) mints the
token (ADR-181 D1). Today the advertised list is therefore
`compiledEpoch().Capabilities`, and the barrier refuses every real fleet. It
starts passing only once every live process runs a build that mints the
token.

## Why draining members count

The engine floor (`floorOverFleet`, `pkg/server/engine_floor.go`) answers
"which builds can take the next launch". It leaves out a draining runner,
which has stopped fetching, and a runner below the lowest live server's
epoch, which refuses every message a newer server publishes. The barrier
answers "which processes can still write the store", and both of those can:

- a draining runner finishes the run it holds: `Runner.Shutdown` cancels the
  fetch loop, not the in-flight run, and only then marks the record draining;
- a runner below the epoch can still hold a run it took before the fence.

A binary without the token writes legacy runs only. Left running on a store
where `exact-births` is applied, it would break the invariant of ADR-181 D5b:
no legacy run is born or executed on a migrated store. The barrier is
therefore the inverse of the floor: every member counts, whatever its
`Draining` and `Epoch`. Reusing the floor's exclusion is the defect its
witness turns red on.

Presence is evidence, not exclusion: a record expires 60 s after its last
write and does not stop running work (D6). The barrier witnesses a fleet and
fences nothing. The fence of the v8 window is the scale to 0 and the
rotation of the Mongo and S3 credentials.

## Composition: the census wants an empty registry

The `exact-births` census (ADR-181 D6) requires the fleet registry EMPTY: no
server or runner record, draining ones included, since the step runs in the
window with every workload scaled to 0. This barrier refuses an empty
registry ("no live server"). The two answer different questions (no process
live while the step applies; every live process carries the token), so a
step takes one rule, never both: `migrate.NewRegistry` refuses
`Requirements.FleetEmpty` beside `FleetGuard`.

`FleetEmpty` (`pkg/migrate`) composes with `Capabilities`, the floor's half
(the step's apply records `exact-births/1`, [below](#the-other-readers-of-the-capabilities)):

| Moment | Mongo | Filesystem |
|---|---|---|
| census | one read, `CheckEmptyFleet`: every member a refusal naming it | not applicable, reported |
| claim, retry, re-claim, unacknowledged resume | `checkEmpty` over `WatchFleet(2×ClockSkew)` (`guardClaim`) | not applicable |
| acknowledged resume | one read | not applicable |
| no registry bound | refused | not read |

On a filesystem store no server or runner registers. The census, the live
census and the claim swap of a `FleetEmpty` step run under the ledger's own
cross-process lock, taken once (`FSLedger.Exclusive`; `Runner.exclusive`);
a swap inside goes through the held view, and any other swap of that ledger
waits; a birth reading the ledger must take that lock too (P15a, #3968).
`checkMembers`, `CheckFleet` and `FleetGuard` stay as they were for the MFA
steps, which rely on refusing an empty fleet. `migrate.CheckExactBirthsFleet`
stays a point-in-time witness that no step calls.

## The exact-births step

`exactbirths.Step` (`pkg/migrate/steps/exactbirths`, P15) requires the token,
`FleetEmpty`, `QueueDrain`, `BucketScan` and `ExplicitOnly`, and is
`Abortable`. `epoch.Registry` appends it last in the `iterion_exact` build
alone (#3967 Q5): a release build does not know it; its floor refuses a
store where it is applied. Its census counts 0 or refuses (`ErrNotDrained`,
every offender named):

| Offender | Filesystem | Mongo |
|---|---|---|
| a live run the cut strands but a cancelled one (`preflight.HeldAtExactBirths`, Q6), whatever the registry says | `run.json` without the tombstone | `runs` LoadRun reads as not deleted (`preflight.MongoRunDocument`) |
| format 2 or protocol 1, either alone, a deleted run's included | `run.json` | `runs` |
| `run-dir`, records without a document to establish their format | first entry in `runs/<id>/` other than the deletion marker or lock files, when `run.json` is missing | not applicable |
| incarnation run data | any entry under `.run-data-v1` | a `run_data_v1_*` document, or such a collection the census does not read by name |
| an object under `blob.ExactRoots` | not applicable | 20 keys a root; unlistable refuses |
| a message on a run or dead-letter stream | not applicable | `natsq.DrainReader` |

The fingerprint folds the run documents' count and latest `updated_at`,
each stream's last sequence and the bucket listing. The apply writes no
record: it re-takes the census (`ApplyCensused` via `Target.Source`) and
refuses a moved store (`ErrSnapshotMoved`); the claim recording the token
is the flip. On Mongo `migrate epoch` binds the drain reader (lists
`ITERION_RUNS`, its DLQ and every `ITERION_RUNS_POOL_*` pair, asks for an
unlisted shared one by name, creates nothing) and a list-only S3 view.

## The other readers of the capabilities

Answered by grep (`NewPresence(`; `\.Capabilities` under `cmd/iterion`,
`pkg/migrate` and `pkg/server`):

| Reader | Treatment |
|---|---|
| `checkResetPolicy` (`cmd/iterion/admin_mfa_guard.go`), the offline MFA override | holds every member's capabilities (under `--assume-applied`), every apply the ledger lists and each sealing and MFA step's entry against `advertisedCapabilities()`: this binary must understand every capability a live process advertises, so a token this binary advertises too is understood |
| `CheckFleet`, `checkMembers` (`pkg/migrate`) | unchanged: a superset of the requirement passes |
| `GET /api/admin/fleet` (`pkg/server/admin_fleet_routes.go`) | unchanged: it displays the records |
| the engine floor | unchanged: it reads builds, epochs and the draining mark |
| the key-check records (`rec.WithCapabilities(compiledEpoch().Capabilities)` in `cmd/iterion/server.go`) and `passwordseal.Compat` | unchanged: they compare the epoch's capabilities and ledger steps, P15's ground |
| the boot floor (`migrate.EnforceFloor`) | `compiledCapabilities()`: a ledger apply under a token this binary does not mint refuses the boot, naming it, past `--skip-migration-floor` alone, dormant or not |
| `migrate epoch` (`migrateEpochRunner`, `Runner.Capabilities`) and `iterion contracts` (`compiledMigrateEpoch`) | `compiledCapabilities()`: a step needing the token applies only on a binary that mints it, and the listing names the set the floor holds |

## Witnesses

Untagged, so they run in both builds; each was seen red on its own
assertion under the mutation it names.

| Test | Package | Mutation that turns it red |
|---|---|---|
| `TestExactBirthsBarrierRefusesAndNamesAMemberWithoutTheToken` | `pkg/migrate` | the barrier requires nothing |
| `TestExactBirthsBarrierRefusesAnUnreadableRegistry` | `pkg/migrate` | `CheckFleet` passes an unreadable registry |
| `TestExactBirthsBarrierCountsDrainingAndOldEpochMembers` | `pkg/migrate` | `checkMembers` skips a draining runner, or a runner below the servers' epoch |
| `TestExactBirthsBarrierAcceptsAFleetThatAdvertisesTheToken` | `pkg/migrate` | the barrier refuses every fleet, or also watches a `FleetWatcher` after its read |
| `TestAdvertisedCapabilitiesAreTheEpochsThenTheTokens` | `cmd/iterion` | the tokens dropped |
| `TestEveryPresenceRecordAdvertisesTheCapabilityTokens` | `cmd/iterion` | `runRunner` or `runServer` back to `compiledEpoch().Capabilities...` (an AST scan) |
| `TestOfflineResetUnderstandsTheCapabilityTokensItAdvertises` | `cmd/iterion` | the override's `have` back to `compiledEpoch().Capabilities` at its fleet check, its ledger listing check or its step entry check, each alone; `have` holding the token whatever the seam answers, each "not advertised" arm emptying the seam |
| `TestFleetRecordCarriesTheCapabilityTokens` | `pkg/queue/nats` | the token dropped by the write, by `FleetMembers` or by a `WatchFleet` revision's decode |
| `FleetEmptyContract` (FS, Mongo-shaped, Mongo) | `pkg/migrate`, `pkg/store/mongo` | the census branch dropped; `guardEmptyFleet` reading once instead of watching; the rule routed through `checkMembers`; the rule applied on FS; the FS section released before the claim |
| `TestTheFloorHoldsTheLedgerAgainstTheEpochCapabilitiesAndTheTokens`, `TestMigrateEpochRunnerHolds…`, `TestEverySiteHolds…` | `cmd/iterion` | the floor, or `migrateEpochRunner`, back to `epoch.Capabilities()` |
| `TestTheCensusRefusesAnExactFormat…`, `TestAnEmptyRegistryHolds…`, `TestAKilledApply…`, `TestWithoutTheToken…` (FS, Mongo) | `exactbirths` | the format read alone; the run predicate dropped, or `IsResumable`; the apply's fingerprint compare; the token |
| `TestTheCensusReadsAMongoRunDocument…`, `TestExactBirthsCensus…ARunDocument…` (Mongo) | `exactbirths`, `pkg/store/mongo` | any canonical `deleted_at` a deletion; canonical keys alone judged |
| `TestDrainReadOnARealBroker…` | `pkg/queue/nats` | pool or DLQ streams skipped; a stream created on open |
