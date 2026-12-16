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
