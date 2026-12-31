# Testing — the domain

| Leaf | Read it when |
|---|---|
| [testing.md](testing.md) | Studio authentication, test layers, capability census, leaks, process-stream captures and sweep roots. |
| [flakes.md](flakes.md), [corrected](flakes-corrected.md) | Machine-dependent failures, evidence and re-checks; fixes proved by mutation move to the corrected page. |
| [suite-scheduling.md](suite-scheduling.md) | Timeouts, Mongo, fixtures, Python reuse, wire limits, virtual time, scans and race shards. |
| [host-shaped-witnesses.md](host-shaped-witnesses.md) | Re-auditing the seven host-sensitive packages: signals, wall-clock bounds, the pod-mount witness. |
| [deployment-posture-bench.md](deployment-posture-bench.md) | Testing the shipped image's securityContext: Landlock results and seccomp mode versus profile. |
| [posture-bench-remote.md](posture-bench-remote.md) | The posture bench off-host, a cluster this one does not own: the bench image from the deployment's own digest, the kubectl driver, the runtime it attributes, the control it does not earn (`task bench:codemode-remote`). |
| [native-ceiling.md](native-ceiling.md) | The memory bound `RLIMIT_DATA` does not reach (a `MAP_SHARED`/memfd payload): the parent's resident-set probe, `oom_score_adj`, the overshoot it admits, the in-pod leg still owed. |
| [posture-bench-mutants.md](posture-bench-mutants.md) | The posture bench's mutant register: what each removes, what it made red, the assumed survivor; a guard added there adds its mutant here. |
| [engine-contracts.md](engine-contracts.md) | A bot delegates to an external CLI (ultra11y for rgaa-audit): real pins, Inclusion diff/filename contracts, pin upgrades, regression tests. |
| [process-fixtures.md](process-fixtures.md) | CLI, PID, scratch, corpus, HOME, recursion, binaries and [sandbox probes and timing](host-shaped-witnesses.md#sandbox-discovery-and-dispatch). |
| [load-margins.md](load-margins.md) | A wall-clock bound blew on a loaded runner: re-pricing it by ratio or explicit margin, never a guessed constant. |
| [background-oracles.md](background-oracles.md) | Proving an immediate background-session end independently of CLI startup, and telling it from budget assertions. |
| [boundary-oracles.md](boundary-oracles.md) | Redaction bounds, fmt deadlines, Mongo/watch, leases, parser work, React titles/menu, sign-out retries, pricing isolation. |
| [renderer-oracle.md](renderer-oracle.md) | A rule must read as GitHub renders: port the parser, make the renderer's endpoint the oracle, mutate the port. |
