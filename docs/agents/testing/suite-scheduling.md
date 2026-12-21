# E2E scheduling — distinguish a slow suite from a stuck case

A package-wide timeout names the cases active at the cut, not its cause.
Use `go test -json` and inspect `run`, `pause`, `cont`, `pass` and `Elapsed`
metadata before blaming the last case. Keep raw test output out of reports.

In [#4138](https://github.com/iterion-cloud/iterion/pull/4138), two 1200s cuts
showed active children only 0–7s old and many tests waiting on `t.Parallel`.
The 49 sequential prod-watch edge/mode cases consumed 166s before releasing
the parallel backlog. Three unchanged cases measured 22.79s serial versus
8.63s in the existing bounded pool. This proves avoidable serialization,
not that every package timeout has that cause.

Those cases now call `t.Parallel()` before constructing fixtures or reading
time. Each owns its compiled workflow, TempDir and HTTP harness; no case
mutates process environment or working directory. Keep that isolation when
extending the helpers. The existing E2E pool cap still governs concurrency;
the change removes no scenario, seed, assertion or timeout. A complete gate
must qualify the result; a small timing probe alone does not close it.

## Reusing builds and shortening waits

In [#4521](https://github.com/iterion-cloud/iterion/issues/4521) the MCP and
busy-port tests ran on the same e2e shard. Both use `iterionBinary(t)`,
a single read-only build of the CLI with `CGO_ENABLED=0` per test process.
Even under `go test -race` the child CLI uses that build. Keep workspaces,
stores and subprocesses local to each test. The binary lives until
`TestMain` cleans up the process scratch directory.

Use `testing/synctest` for simulated storage delays. Create the operation
deadlines and the probe's timers inside the same bubble. Check the
persisted result as well as elapsed time. An absent branch can mean that
a push failed or that the runner correctly refused a cancelled run.

Real process tests still need real time. Once the only writer has died,
check its markers immediately. Give a surviving writer its full window.
When testing Unix process group teardown, disable the pipe drain fallback
for that case so it cannot hide a live descendant. The default Bash
deadline can expire on a virtual clock independently of the shorter
end-to-end timeout used for the real command.

## A package past its `-race` budget — trim what the detector cannot read

`race-shard` gives each package 2400 s under `-race` on a shared four-core
runner. Measure there first: `GOMAXPROCS=4 taskset -c 0-3 go test -race
-json`, then rank subtests by `Elapsed` per family — a top-level test's own
`Elapsed` hides its parallel children.

In [#4393](https://github.com/iterion-cloud/iterion/issues/4393),
`internal/ciguard` went past 2400 s (1895 s on the last green run). Three
mutation tables of the Exact source guard, 153 cases each re-running one
single-threaded regexp analysis over a copy of the tree, summed 2890 s of
subtest time — about 720 s of the 859 s local four-core wall, 8.5 times
their cost without `-race`.
Two recipe witnesses spent theirs in cold `go build` subprocesses, which
the detector does not instrument at all.

The package keeps a build-tagged `raceEnabled` constant, as `pkg/server` and
`pkg/dsl/parser` do. Under `-race` a mutation table runs its first cases,
concurrently, so the state the cases share stays under the detector
(`skipPastRaceSample`); a subprocess witness skips
(`skipSubprocessWitnessUnderRace`). `test-unit` still runs every case;
`CIGUARD_RACE_FULL=1` runs them under `-race` too. The same four-core
measure fell from 878 s to 172 s. Never drop the package from the race
partition: its in-process code keeps the detector.

## Repeated scans in mutation tests

In [#4515](https://github.com/iterion-cloud/iterion/issues/4515), the slowest
job on four green PRs was `test-unit (1)`. The Exact source guard spent
about 80% of its CPU time in the regexp engine. The same 153 mutations
ran in 68 s before reuse and 8 s after it in one local profiling run.
These are timings of the selection below. Other packages run concurrently
in CI, so the job can save less.

Run from the module root in Devbox with a fresh process for each sample.
Compare the sorted passing test names as well as package elapsed time.

```sh
set -o pipefail
CGO_ENABLED=0 GOMAXPROCS=4 go test -mod=vendor -count=1 -json \
  -run '^(TestExactSourceGuard.*|TestNoReleaseShipsUnprobed|TestTheGuardReadsWhatAGoRunExecutes)$' \
  ./internal/ciguard |
  jq -r 'select(.Action == "pass") | .Test // ("package seconds " + (.Elapsed | tostring))' |
  sort
```

Each mutation runs on its own tree. The guard shares regexp matches
and parsed references keyed by their full inputs. Always follow those
references in the current tree. A script can change while the step
invoking it stays identical. Repeat with `CGO_ENABLED=1 CIGUARD_RACE_FULL=1`
and `-race` to exercise every case against the shared caches.

## Sharing read-only test inputs

In [#4526](https://github.com/iterion-cloud/iterion/issues/4526), four
discovery helpers in `bots` each compiled every `*/main.bot` on every
call. They now reuse the checked-in workflows by path within a test
process. Command and script helpers return strings. Each case still
renders and runs its own program. For tests that edit a bot, change
compiler settings or mutate the workflow, call
`catalogtest.CompileBotFile` directly for a fresh copy.

In [#4543](https://github.com/iterion-cloud/iterion/issues/4543), running
the newest-run, ordering and pagination tables once per distinct Python
program cut launches from 106 to 36. Compare the exact source, including
the transport. Check queries and server answers on every node.

In [#4536](https://github.com/iterion-cloud/iterion/issues/4536),
seven cases in `TestGoldenMasterSyncHarnessBotGateAndCommit` started
with the same sync and full Python selftest. Run that step once. Keep
the original checkout for the green path. Each refusal case starts
with its own stale commit and writes the resulting harness bytes over
the tracked file. This keeps the index, commits and working tree private
even when running a single subtest. Cases that change the sync inputs
still need their own sync.

The parallel dependency update tests own their local servers, repositories
and run state. Keep the sequence within each case intact. Only share the
compiled workflow for read-only inspection. Each modernize case owns its
report. The gate evaluates `converged` and `stop` against that report
with separate expression contexts.

The 260 `TestVerifyProbeNeverReusesAnEmptyGate` cases run in the
package's bounded parallel pool. Each case creates its own workspace
and scratch directory. Keep both probes inside the case, in order.
For `app-dev`, the second probe reads the manifest fingerprint written
by the first.

In `pkg/runview`, the three `TestEveryExecutorConstruction` tests took
87.8 s together before and 27.4 s after sharing one source scan in a
local four-core `-race -count=1` run. Each question keeps its own
findings, including parse errors and sites the predicate cannot judge.
Apply exemptions to those findings in the individual test. An exemption
for bot identity may still require an answer about the sandbox.

Measure with a fresh process for each sample. Compare the package time
and test results together, since the first test to use a shared input
pays for it. A faster package shortens CI only if it delays completion.

## Testing a wire limit after compaction

In [#4541](https://github.com/iterion-cloud/iterion/issues/4541) the
sandbox replay and capture tests each built 40,000 short turns to put
the summary over the 4 MiB channel limit. The limit counts encoded
bytes. Both fixtures now build 5,200 distinct turns. Each summary line
keeps 140 ampersands, which Go encodes as six bytes each in JSON.
Even with eight turns set aside, that accounts for 4,361,280 bytes.

Check the reason for refusal in each test. A snapshot that fails to
decode or has nothing to summarize would miss the path under test.
Keep the cases where compaction makes the snapshot fit, too. When
measuring the five affected tests locally, include the quarantined
seed case from #3512.

## Starting long packages early

Go 1.26 starts package tests in argument order and can run several at
once. On unit and race shards, `scripts/ci/testshards -longest-first` starts
each shard with its heaviest package, breaking ties by import path.
All other packages stay in path order. The option requires `-weights`
and preserves shard membership. Without the flag all packages stay in
path order.

For [#4523](https://github.com/iterion-cloud/iterion/issues/4523),
`pkg/server` was package 116 of 130 on unit shard 1 in path order.
Starting it first lets other packages run alongside it. Putting *all*
packages in descending weight order delayed `internal/ciguard` until
481 s after the first package started in a four-core run with an empty
Go build cache. Its own tests also compile packages. Check with an
empty cache as well as a warm one when changing the order.

For [#4530](https://github.com/iterion-cloud/iterion/issues/4530), the
race partition also put `pkg/server` at 116 of 130. In a four-core run
it started 684 s after the first package. The flag moved it to the front
of shard 1 and `pkg/runtime` to the front of shard 2. Shard 0 already
started with `bots`. Keep the separate measured weights for each suite.

Compare the same command with and without `-longest-first`. Sort the lists
to check membership before comparing their timings. Use `go test -json`
with `-count=1` to compare package start and finish times. Check all
three jobs on CI as well. A long first package can delay printed
results for later packages, and more overlap can increase contention.

## Mongo conformance

In [#4538](https://github.com/iterion-cloud/iterion/issues/4538),
the Mongo job ran the entire server suite even though the unit job
already covered the ordinary cases. Keep `cloudpublisher` and `projects`
in the first invocation and `pkg/store/mongo` alone on its replica set.
The separate `./pkg/server/` invocation runs the cloud coordinator once
and covers the other Mongo cases. Its filter also retains the two cases
excluded from the unit job by #3675 and #4237.

When adding a Mongo test, check the top-level name even if a helper
chooses the backend. `TestMongoServerSelection` follows identifier references
in the server package's test files back from the literal
`ITERION_TEST_MONGO_URI`. It counts same-named helpers conservatively.
It cannot follow a gate hidden in another package. Keep that decision in
the test package and update the job's `-run` when needed. Use the
[local conformance task](../../development.md#running-the-mongo-conformance-harness-locally)
to run the exact filters with a real replica set and JetStream.

## Where the live compile runs

The three unit shards divide packages by weight. Job times also include
steps that run just once. Shard 2 runs `go vet` and the freshness checks.
Shard 0 compiles the full live suite after its unit tests with `-run '^$'`.
This keeps the check on a required job without running a live test.

For [#4518](https://github.com/iterion-cloud/iterion/issues/4518), the live
compile took a median 165 s across 30 successful hosted runs (16 pull
requests and 14 pushes). Compare job durations within each attempt. In
[the PR run](https://github.com/iterion-cloud/iterion/actions/runs/50550580110/attempts/3)
shard 2 took 1,209 s including 210 s of live compilation. Shard 0 took
710 s and shard 1 took 1,171 s. At equal compile cost the longest job
would have shortened by just 38 s.

To reassess placement, read `started_at` and `completed_at` from the
Actions jobs and steps for the same attempt. Add the compile time to the
destination, subtract it from the source and compare the maximum of all
three jobs before and after. On those 30 runs this estimate improved 6,
left 22 unchanged and slowed 2. Verify on the runners as well. Each shard
warms a different Go build cache, and a shorter job only helps the whole
workflow when it delays the final result.
