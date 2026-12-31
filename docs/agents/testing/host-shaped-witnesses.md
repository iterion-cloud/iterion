# When a test measures its host

Re-audit for [#2912](https://github.com/iterion-cloud/iterion/issues/2912),
2026-11-03, against `9cdd04bae`. The six previously recorded packages and
the Kubernetes probe are collected here; historical failures and re-check
dates remain in [the flake register](flakes.md).

| Package / witness | What the current witness measures | Remaining dependence |
|---|---|---|
| `pkg/lease`: `TestRun_aLeaderWhosePassesFindNothingToDoKeepsItsLease` | Virtual-time lease renewal across four TTLs; no healthy peer may take over | The scenario runs in `synctest`, including its waits |
| `pkg/dsl/parser`: `TestBrokenListSplicesStayLinear` | Quadrupling input against a 6x ratio of counted stream and stack-replay steps | None: no clock. A median wall-clock ratio read 8.1x on a loaded pod ([#3731](https://github.com/iterion-cloud/iterion/issues/3731)) |
| `pkg/dsl/expr`: `TestEvalWorkBudgetCountsNodeEvaluations` | An actual budget-exceeded refusal on 18M node evaluations | A two-minute wall-clock tripwire remains; it is not a virtual-time proof |
| `pkg/botinstall`: `TestAnInstallTakesTheLockOfEveryFileItWritesOrRemoves` | Named lock refusal and unchanged bytes while an owned lock is held | Two-second lock wait and ten-second watchdog remain |
| `pkg/backend/delegate`: `TestBackground_ADeliveredResultNoLongerHoldsTheGrace` | Delivered-result notification, wrap-up request and elapsed time | Ten-second ceiling against the configured twenty-second result wait remains |
| `pkg/runtime`: `TestFanOutStopsOnUndecidedEffects` | Persisted ambiguous effect after signalled branch startup, across stop causes | Deadline cases still use two seconds and explicitly diagnose expiry before branch startup |
| `pkg/sandbox/kubernetes`: `TestDetectResolvesNoKubectlUnderAPlantedPATH` | Trusted PATH resolves the fixture; planted PATH refuses before namespace lookup | T41 injects an absent owned namespace path; the real pod mount no longer determines the assertion |

The Kubernetes failure was a host **shape**, not a slow lookup: ARC runners
are pods and have `/var/run/secrets/kubernetes.io/serviceaccount/namespace`.
Before `6cedc5599`, a trusted fixture PATH could therefore make `Detect`
succeed, while the test expected “not running in a kubernetes pod”. The
existing fix owns that prerequisite through `inClusterNamespacePath`.

Rechecked with a temporary overlay that supplies an existing namespace file
before calling the original witness: it passes. Removing only the T41
namespace pin in a second overlay fails on the original assertion:
`Detect err = <nil>, want the namespace check's`. The repository source stays
unchanged. This verifies both host shapes without changing the real mount,
skipping a test, or increasing a timeout.

The remaining wall-clock bounds above are recorded limitations, not fresh
claims of immunity to load. A recurrence keeps its original failure and gets
a signal, ratio or virtual-time fix; increasing a constant is not the repair.

## Wrap-up read

`TestBackground_AWrapUpTheCLINeverTakesIsAFastNamedError` exercises a CLI that
reads the wrap-up but never replays it. In the local full gate on 2026-11-04,
the correct named timeout fired after 2.18 s while the subprocess had not yet
logged that read ([PR #3007](https://github.com/iterion-cloud/iterion/pull/3007)).
A FIFO holding the fake CLI before its drain reproduces the same failure.

This scenario now arms the real take timer, then waits for a complete tagged
wrap-up frame in the fake CLI transcript. An expired tick stays expired;
production and its deadlines are unchanged. Phase events and partial frames
cannot satisfy the barrier. The existing context still fails a CLI that
never reads. Removing the production take arm or the actual send fails the
witness. Re-check on 2026-11-11 and on changes to the timer or fake CLI.

## What the codemode posture bench paid for measuring its host

Five, from [the posture bench](deployment-posture-bench.md)
([#3155](https://github.com/iterion-cloud/iterion/issues/3155)). Each was a green
that meant nothing, and each was found by writing the mutant rather than by
re-reading the code.

- **A bound the leg trips, then a guard that was itself the flake.** The
  spinner burned ~11 s against a 10 s bound, so siblings died of their own
  limit while the leg blamed the bombs. A second version *asserted* a margin,
  comparing WALL time to a CPU bound: the same setting passed at 14.9 s and
  failed at 17.0 s over a healthy deployment at `--cpus 0.5`, the runner's own
  request. Removed — `cpu_time_exceeded` already says it. Both groups now
  carry explicit wide bounds; the bombs hit `wall_clock_exceeded` at
  `--cpus 0.1` on the default 30 s wall.
- **A goja regex without a backreference is not a bomb**: `/(a+)+$/` compiles
  to linear RE2, only `/(a+)+\1b$/` forces backtracking.
- **`docker cp` under a `tmpfs` mount** reports success for a file the
  container cannot see — the copy lands in the layer the mount shadows.
- **`kill(pid, 0)` cannot tell a zombie from a running process**, and whether
  a reaped pid disappears depends on PID 1. Measured: with the entrypoint
  overridden to `sleep`, which never waits, a descendant dead within 10 ms
  kept its pid and the leg called it a survivor, 3 runs out of 3. The shipped
  image runs `tini`; the oracle depends on neither and reads
  `/proc/<pid>/stat`.
- **A bench cannot ask a confined child about its environment**: `Confine`
  calls `prctl(PR_SET_DUMPABLE, 0)`, so a same-uid reader gets `EACCES`
  whatever the child holds. Measured: mutating the constructor to
  `cmd.Env = os.Environ()` left such a leg green 8/8. That guarantee belongs
  to `TestTheChildIsBuiltWithNoEnvironment`.

## WebSocket fixture shutdown

[#3013](https://github.com/iterion-cloud/iterion/issues/3013): original ack witness fails cleanup 5/100 under race; removing the fixture join reproduces it.

Test server owns stream subscriptions: stop admission, cancel, then join event/chunk producers before directory cleanup. An unsubscribe ack alone does not join them. Ack assertions and production behavior unchanged; corrected ack100 and family3 pass.

Re-check: 2026-11-13; stream fixture lifecycle changes.


## Mongo conformance deadline

Measured 2026-11-12 over eight consecutive runs: success at 12:31, 13:46, 14:05, 14:33, 14:48 and cancellation at 15:18, 15:19 against `timeout-minutes: 15` — the job runs at **92-99 % of its budget** and tips over on a slow runner.

Infrastructure, **no test verdict** — a cancelled required check is not a pass. Nothing in the suite failed in either cancelled run. The cure is capacity, not an assertion: the store harness runs alone with its own `-timeout 15m` (its transactions and change streams saturate a shared mongod) and the job cap is the sum of its budgets plus setup, `timeout-minutes: 75`. `pkg/auth` alone took 590 to 795 s in December 2026 and was cut once at 900 s with no test failed: its step has 25 minutes. Rerun the job alone rather than the whole run

Re-check: At the next cancellation, with the durations above.


## Fan-out admission deadline

[#2852](https://github.com/iterion-cloud/iterion/issues/2852), [#3013](https://github.com/iterion-cloud/iterion/issues/3013): the 2 s guard re-flaked before run creation; a 2.2 s pre-entry delay reproduces it.

Each scenario uses synctest with the real 2 s context deadline and unchanged 25 ms grace. The outer test owns scratch and grace restoration until every bubble goroutine joins. Deadline Err/Cause, outcome and event assertions remain; cause-only, omitted classification, abandoned-result and producer-release mutations fail.

Re-check: 2026-11-13; fan-out lifecycle changes.


## Host suspend

[#4180](https://github.com/iterion-cloud/iterion/issues/4180): each red local gate below spans a deep suspend in the kernel log (local time). On 9 Dec, a run from 01:20 to 09:30 spans a sleep from 01:32 to 09:22. On 12 Dec, runs from 02:01 to 09:05 and from 01:59 to 09:02 span a sleep from 02:09 to 08:48.

- `TestMongoBoundReadsIgnoreANewlineSuffixedTenantKey/f2`: `TransactionExceededLifetimeLimitSeconds`; no isolated rerun on record.
- `TestNewWarnsOnANonPrimaryReadPreference_Mongo`: `MaxTimeMSExpired` on an index's write concern; alone 10/10.
- `TestClawAndClaudeSchemaExhaustionHaveSameLifecycle` (pkg/runtime/recovery): alone 5/5.

Go's monotonic timers skip the sleep. A limit timed on a clock that counts it, the wall clock or a peer process's own, can trip at resume.

**No test verdict**: a gate the host slept through is void, whatever it printed. Before reading a red local gate, compare its window with `journalctl -k -g 'PM: suspend'`; on an overlap, rerun it awake. No test change: no bound inside a test can absorb a jump of hours.

Re-check: 2026-12-13, and at the next red local gate that spans a night.

## Sandbox discovery and dispatch

**A foreign sandbox can affect team admission.** For [#3648](https://github.com/iterion-cloud/iterion/issues/3648),
run `TestSubbotManagerRefusalPreventsBirth` and
`TestSubbotCrashBeforePublicationLeavesNoShell` ten times each. On
`e0b95b160`, `54993791d` and `c5a580212`, an empty Docker listing passed
20/20 per revision. A stub listing one managed sandbox with an ID absent
from the test store failed 20/20 per revision. The startup sweep created
`runs/<id>/.lock` without a record. A team scan rightly refuses that state.
The host inventory at the original failure is unknown.

Docker, Podman and Kubernetes share the same probe. Open the lock file
without creating its parent directory. A check followed by a creating lock
can recreate a directory removed in between. Normal run startup still
needs the creating lock. Re-check the shared predicate with
`TestSandboxContainerReapable_NeverReapsLiveRun` and the lock with
`TestLockRunForProbe`.

**Dispatch time includes session preparation.** For [#3405](https://github.com/iterion-cloud/iterion/issues/3405),
`TestSandboxSeed_AnUnboundableSessionIsLeftBehindNotFailed` measures
the fixture preflight separately. Its five-minute dispatch budget includes
preparing the seed, requesting the runner and exchanging messages, then
cleaning up. On timeout, check which command had been requested at the
deadline. A slow test reader may see later events.

Under `-race` with `GOMAXPROCS=2`, a local timing probe around
`constrainSessionSnapshotForWire` measured 116.9 s of a 117.8 s preparation
with the old 40,000 messages, and 26.0 s of 26.8 s with the current 5,200.
With a quota of 20% of one CPU on the test process, the historical fixture
timed out during compaction, before the runner command. Under the same
quota the current fixture passed with 82.8 s of compaction in 85.1 s of
preparation, plus a separate 81.5 s preflight outside the dispatch budget.
The original CI failure recorded no phase. Re-check the first envelope,
refusal reason and dispatch return together when changing session replay.
