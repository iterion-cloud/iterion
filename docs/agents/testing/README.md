# Testing — the domain

| Leaf | Read it when |
|---|---|
| [testing.md](testing.md) | Studio authentication, test layers, capability census, leaks, process-stream captures and sweep roots. |
| [flakes.md](flakes.md), [corrected](flakes-corrected.md) | Machine-dependent failures, evidence and re-checks. Move fixes proved by mutation to the corrected page (ACP exit, K=3 retries, stream shutdown, allocator rounding). |
| [suite-scheduling.md](suite-scheduling.md) | Timeouts, Mongo, fixtures, Python reuse, wire limits, virtual time, scans and race shards. |
| [host-shaped-witnesses.md](host-shaped-witnesses.md) | Re-auditing the seven host-sensitive packages: signals, wall-clock bounds, the Kubernetes pod-mount witness. |
| [deployment-posture-bench.md](deployment-posture-bench.md) | Testing the shipped image's securityContext: Landlock results and seccomp mode versus profile. |
| [posture-bench-remote.md](posture-bench-remote.md) | The posture bench on a cluster this host does not own, runner or sandbox pod: the bench image built from the deployment's own digest, the kubectl driver, the runtime it attributes, the control it does not earn (`task bench:codemode-bench-image`, `bench:codemode-remote`). |
| [native-ceiling.md](native-ceiling.md) | The memory bound `RLIMIT_DATA` does not reach (a `MAP_SHARED`/memfd payload): the parent's resident-set probe, `oom_score_adj`, the overshoot it admits, and the in-pod leg still owed. |
| [posture-bench-mutants.md](posture-bench-mutants.md) | The posture bench's mutant register: what each one removes, what it made red, and the one assumed survivor. Adding a guard there means adding its mutant here. |
| [engine-contracts.md](engine-contracts.md) | A bot delegates to an external CLI (ultra11y for rgaa-audit): real pins, Inclusion diff/filename contracts, pin upgrades and regression tests. |
| [process-fixtures.md](process-fixtures.md) | CLI captures, sweep roots, chart scratch, PID publication, corpus copies, command-test HOME, installed binaries, recursive tests and host state. |
| [load-margins.md](load-margins.md) | A wall-clock bound blew on a loaded runner: re-pricing it by ratio or explicit margin, never a guessed constant. |
| [background-oracles.md](background-oracles.md) | Proving an immediate background-session end independently of CLI startup, and distinguishing it from budget assertions. |
| [boundary-oracles.md](boundary-oracles.md) | Redaction bounds, fmt deadlines, Mongo/watch, leases, parser work, React titles/menu, sign-out retries, pricing isolation. |
| [Sandbox discovery and dispatch](host-shaped-witnesses.md#sandbox-discovery-and-dispatch) | A foreign run ID breaks a team scan or the session seed exceeds the dispatch deadline. |
