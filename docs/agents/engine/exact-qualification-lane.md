# Exact qualification lane and compatibility matrix

Protocol 1 (incarnation run data) is storage only in a build carrying the
`iterion_exact` tag, which no release build carries. This page holds the lane
qualifying it and the matrix of what each binary reads, mutates and
births; value formats and writer boundaries: [run value formats](run-value-formats.md).

## Qualification lane

ADR-181 D1 and D9. Only the tagged build compiles protocol 1 in
(`pkg/store/exact_capability_dormant.go` and `exact_capability_exact.go`); an
untagged one refuses it in `store.RequireRunDataStorage` with `ErrRunDataCapability`. The tagged build
admits protocol-1 storage, reads and writes: the incarnation suites run.
Both refuse a protocol-1 read or write without the run's original binding, at
different gates: `ErrRunDataCapability` untagged, `ErrRunDataBindingRequired`
tagged. The writer-fence witnesses pin each class through
`storetest.UnboundProtocolOneRefusal`, chosen by build tag. Tagged births follow
the [birth policy](exact-birth-policy.md): the store mints Exact × Incarnation
only in a test holding the grant, on a ledger it sets applied. An explicit
binding (format 2 × protocol 0 in every build, protocol 1 tagged) is honoured
while the store births legacy.

The ledger, the census and the boot floor compare the versioned token
`store.ExactBirthsToken` (`exact-births/1`), not the tag.
`store.CapabilityTokens` lists the tokens a binary advertises; no build of this
tree, tagged or not, advertises one: only the flip mints `exact-births/1`.

**One skip helper.** A protocol-1 test calls `storetest.RequireIncarnation(t)`,
or `requireIncarnation(t)` inside `pkg/store`, whose internal tests cannot
import `storetest`; both act on `store.QualifyIncarnation`. Untagged the test
skips; tagged it runs and a refusal fails it. A Mongo or NATS fixture whose URI
variable is unset calls `storetest.MissingInfrastructure(t, name)`: a skip
untagged, a failure tagged. `TestNoInlineAdmissionSkip` (`internal/ciguard`)
refuses, outside these helpers, a skip whose argument or enclosing `if`,
`switch` or `case` condition reads protocol-1 admission, directly or through a
local, or whose reason names it. Syntax only: a predicate in another
function, an early `return`, a skip through a method value or a helper, and a
skip keyed on a refused birth escape it.

**The tasks.** `task test:exact` runs every package with an admission-gated
test, `-tags iterion_exact -json`, then the skip census; `task test:exact:race`,
the same under `-race`; `task test:exact:mongo`, CI's `mongo-conformance` job
through `scripts/ci/mongo-conformance.sh`, with
`GOFLAGS=-tags=iterion_exact -json`, then the skip census over each
invocation's JSON stream.

The package lists live in the internal task `test:exact:run`. The Mongo
store harness (`EXACT_ALONE_PACKAGES`) runs in a second invocation, alone on
the services, as in CI's `mongo-conformance` job: sharing a `mongod`, it
overruns its budget. `TestExactLanePackagesAreComplete` derives the
set and holds both lists' union to it, both ways, evaluating each file's name
and `//go:build` line with `go/build` for linux/amd64, tagged and untagged: a
package belongs when the lane's build compiles one of its files that calls a
lane helper, or a file the default build does not. A helper call in a file the
lane's build excludes is refused, save
`pkg/store/stream_filesystem_lock_windows_test.go`: the lane is linux-only, and
the [Windows lane](../../development.md#the-windows-lane) compiles it untagged,
where it skips.

The skip census, `TestExactLaneSkipCensus`, reads the `go test -json` stream
and fails on an admission or infrastructure skip, a test that never ended
(its package crashed or timed out), and a listed package that reported
nothing, has no test files or ran no test to a pass or a fail. A task accepts
only the census's PASS line and refuses a `GOFLAGS` holding `-run`, `-skip`,
`-short` or `-list`, quoted or not, and an `EXACT_RACE` other than empty or
`-race`. Both refusals are preconditions `task --force` skips; the
block renders `EXACT_RACE` as the literal `-race` or nothing.
`internal/ciguard` tests run each task's block under bash with a stub `go`: it
exits 0 only when the tests and the census pass.
`TestExactBuildCompiles` runs `go test -tags iterion_exact -run '^$'` on
packages holding a tag-only file, so a tagged file that stops compiling fails
`task test` without services.

**Services.** Tagged, a missing service fails the lane. All three tasks need
`ITERION_TEST_NATS_URI`; `test:exact` and `test:exact:race` also
`ITERION_TEST_MONGO_URI`, a replica set as in
[the conformance recipe](../../development.md#running-the-mongo-conformance-harness-locally),
which `test:exact:mongo` provisions itself. A JetStream server:

```bash
docker run --rm -d --name iterion-nats-exact -p 127.0.0.1:4222:4222 nats:2.14-alpine -js
export ITERION_TEST_NATS_URI=nats://127.0.0.1:4222
```

A confined shell (bubblewrap) has its own loopback, out of reach of a port
docker publishes: run the lane from a plain shell, or both servers in its own
process tree.

**Placement and status.** `.github/workflows/tests.yml` is frozen until
2026-12-08, so the lane lives in the Taskfile. Every Exact PR owes all three.
CI's `nats-conformance` job runs `./pkg/runner/...` and `./pkg/queue/...`
untagged; the lane runs `./pkg/runner`, `./pkg/queue` and
`./pkg/queue/nats` tagged. A CI job runs the lane afterwards, **advisory** until green on main. The suites it
un-skips were qualified on v7.17; its reds are the stabilization backlog of
#3944. A red is fixed, never skipped. The lane runs the tests `scripts/ci/test-quarantine.tsv`
quarantines (the rows naming its packages), which CI's gating legs skip: a red
there is read against its ticket.

## Compatibility matrix

ADR-181 D10. One row per binary; the last column is the boot floor's
verdict on a store with `exact-births` applied. The floor ships
with P15 and fences binaries built from P15 on; an older one, only the
window's rotation of the Mongo and S3 credentials. An *italic*
cell is a later unit's target, not this tree's behaviour.

| Binary | Read protocol 0 | Read protocol 1 | Mutate protocol 1 | Birth Exact | Mongo `v` accepted | Boot floor |
|---|---|---|---|---|---|---|
| Pre-7.26 (no data headers) | yes | unfenced: blind to the header, reads the run as legacy and none of its protocol-1 data | unfenced (a named residual) | no | ≤ 1 | none: credential rotation only |
| v7.26+ default build (every v7 release) | yes | header only; payload refused (`ErrRunDataCapability`) | refused before any durable effect (writer fence), save [account erasure](account-erasure.md) | refused | ≤ 1 | none before P15; *refuses (no token) from P15* |
| v7 `iterion_exact` (the lane, never released) | yes | yes | yes | minted only in a test holding the grant, on an applied ledger; an explicit binding while the store births legacy | ≤ 1; *2 on Exact documents from P16* | *refuses (no token) from P15* |
| v8 before the flip (`exact-births` unapplied) | yes | yes | yes | *refused (typed), or genesis on an empty store* | *≤ 2* | *passes: nothing applied* |
| v8 after the flip (`exact-births` applied) | yes; legacy resume and fork refused (typed) | yes | yes | *Exact × Incarnation only* | *≤ 2* | *passes: `exact-births/1` advertised* |

Mongo `v` is the run document's schema version (`store/mongo.SchemaVersion`);
every binary refuses a higher one as "upgrade required".

**Rollback.** Once `exact-births` is applied, no v7 binary can open the store:
the floor refuses one from P15 on, an older one loses access with the rotated
credentials, so a rollback target inside the hold is a v8 digest, as the flip
records on `docs/migrations/v8.md`.

## The read door

ADR-181 D8. `store.ObserveRun(ctx, st, id)` (`pkg/store/observe_run.go`) is
the one entry point for a fresh read of a run: it observes the data header,
binds it and its format to `ctx`, loads the run under that binding and returns
both. The store's load refuses a successor born under the ID in between
(`ErrRunDataIdentityChanged`); the returned run is rechecked against the
observed header. On protocol 0 it returns what `LoadRun` returns,
refusals included, except under a `ctx` carrying another run's binding or
format (refused: start from `WithoutRunDataBinding`) and, on FS, for a run
whose `.deleted` marker sits beside its record (`ErrRunDeleted`), the one
store exception. On Mongo it holds for every shape of `v` and `deleted_at`
(another case, a repeated key, null, a whole double), and every later read,
write or listing of the run in that store judging them, under any tenant
scope, reads them as `LoadRun` does:
its decode (`runRecordMetadata.decode`), or its server half (`notDeleted`,
which leaves a repeated key to that decode). Protocol 1
is read only through it (a bare `LoadRun` answers `ErrRunDataBindingRequired`).
A store that cannot observe a header is refused, never read unbound. On FS the door
takes the run's write lock, leaving a lock file even for an absent ID and
waiting up to 10 s on a held or unwritable lock whatever `ctx`.
A reader writing nothing to the run passes `store.LockFreeObservation`:
no write lock, no lock file; a later stream, interaction or artifact read
takes the lock.

**Listings (P5d).** Each record is read under its own observation, not the
caller's binding: id by id through `store.ObserveListedRun` (FS: no write
lock), or a Mongo window (`store.RunWindowObservingStore`) whose `ListedRun`s
carry it (`Bind`). Protocol 1 is listed, never skipped.

`TestBareRunReadsAreOnTheCensus` (`internal/ciguard`) counts, per function of
every non-test `.go` file, the bare reads `LoadRun`, `LoadRunForListing`
and `store.LoadRunWithValueFormat`, and holds them to
`internal/ciguard/testdata/bare-run-reads.tsv` both ways. A function handing
on the run record it read bare is a relay: a result whose type holds it (a
pointer, a slice, a struct field), or a callback it passes it to. Each
reference to a relay counts as a bare read too (an unexported one in its
package), to a fixed point. A reason opens with its tag: `door`, `store`,
`birth`, `test`, or the follow-up clearing the line, `P5d` (#3951) or `P5e`
(#3952). A fresh read goes through the door; a migration drops its line.

**Queue pickup (P5c).** `resolveDeliveryPreconditions` observes
its run through the door, carrying the binding on the delivery's context
(`pkg/runner/pickup_binding.go`): every later read of the run in that delivery
(`readRun`) is bound to it, so a run born again under its ID is refused,
the delivery dropped. After the engine, a bound read precedes the delivery's
disposition (`bornAgainAfterEngine`): a run born again by then is acked, never
parked, promoted, announced or re-offered. A run this build cannot serve
(`ErrRunDataCapability`) is re-offered with a delay, archived on the DLQ on
its last delivery, never terminated.

**Small readers (P5e)** use the door: pkg/cli's `inspect`, `run`, `resume`,
`report`, `runs answer`, `runs prune`, `--clear-last-run`, subbot parent;
runops, benchmark parsers, notifiers, supervisors, worktree pool, org purge,
`migrate`, `scan-shards`; runview's `LoadRunCtx`, snapshot, control, merge,
async answers, launch sources, ids, export; pkg/server's forge gate, outcome
router and spine, webhook stop, hand-off, launch-gate replaced runs, assistant
context, missions and watches, pipeline admission, DLQ replay, retry sweeper,
delegation, schedule gate, host-MCP grant, watch fan-out; pkg/dispatcher's card
decisions, reaper, orphan probe, resume, supervisors, subbot parent. The outcome
builder and completion webhook stay unbound
(`TestExpectedMutationExecutionStaysUnbound`). A reader handed its context calls
`store.ObserveRunFrom` (drops another run's binding, checks its own), one
building its own `store.ObserveRun`; next accesses use the returned context. A
legacy run being deleted reads `store.ErrRunDeleted`: absent, moved, or a named
error (`{readers_door_server_legacy,run_door}_test.go`); pkg/dispatcher and
`--clear-last-run`: a live record, or a held lock while its file stands, denies
absence (`{readers,run}_door_test.go`). Protocol 1:
`{readers_door,run_door,run_readers_observe,readers_door_server}_exact_test.go`.
