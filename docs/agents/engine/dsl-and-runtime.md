# DSL and runtime — the compiled graph and how it executes

Node types, edge and reference syntax, the workflow-level fields
(`compress:`, `auto_memory:`, `permission:`, budget), and what the engine does
with them at run time: error handling, persistence, resume, concurrency,
worktree finalization.

Full language reference: [../dsl.md](../../dsl.md). This page is the working
summary plus the gotchas that cost a session each.

## Architecture

`.bot` files are parsed into an **AST**, compiled into an **IR** (directed graph of nodes and edges), validated, then executed by the **runtime** engine. Nodes include Agent (LLM), Judge, Router, Human (pause/resume), Tool, Compute, Subbot (nested child `.bot` run), and terminal nodes (Done/Fail). Parallel branches converge on downstream nodes via `await: wait_all` or `await: best_effort`; there is no top-level Join node. The runtime supports parallel branch scheduling, loop detection, budget enforcement, and resumable execution.

### Compilation Pipeline

```
.bot source → Lexer (indent-sensitive tokens) → Parser (recursive-descent) → AST
  → ir.Compile() → IR Workflow (nodes + edges + schemas + prompts + budget)
  → Diagnostics from ir.Compile(), whose validation is a pass inside it and not a separate call (sparse codes C001–C336, the C2xx band shared with pkg/bundlelint: compile errors, reachability, routing, cycles, attachments, presets, capability checks (C080–C082), cursor declarations (C083–C086), etc.)
  → runtime.Engine.Run() → execution with events, budget, and persistence
```

`ir.Compile` takes an unknown execution target and never probes host credentials
or executables. `CompileWithCapabilities` accepts an explicit target snapshot
for C018; transport callers retain unknown, and the executor resolves/builds on
its actual target. Node and workflow `auto` both fall through through
`ir.BackendFallsThrough`; the forfait/wire preflight keeps its pessimistic stop.
See [backend compilation and resolution](../../backends.md#compilation-and-target-capabilities).

### Node Types

| Type | Description |
|------|-------------|
| **Agent** | LLM node with tools, structured I/O, and any selected backend (`claw`, `claude_code`, `codex`, `pi`, `kimi`, `grok`, or `opencode`) |
| **Judge** | LLM node producing verdicts (typically no tools) |
| **Router** | Routing node with 5 modes: `fan_out_all`, `fan_out_each`, `condition`, `round_robin`, `llm` (see `docs/routers.md`) |
| **Human** | Pause/resume via `interaction: human` (default for human nodes); optional `interaction: llm` or `llm_or_human` can auto-answer or escalate. Agent/judge nodes can instead declare **`interaction: async`** (**ADR-081**): the agent posts questions via `ask_user_async` and KEEPS WORKING — answers arrive in its message queue (node-scoped inbox) whenever the operator replies; the `await_answers` tool is the LLM-discretion sync point (pauses only if something is still pending). See [docs/async-interaction.md](../../async-interaction.md). |
| **Tool** | Direct shell command execution (no LLM), a `script:` body, or an `action:` connector call (ADR-098) — the last served over HTTP by default and IN PROCESS by a registered native transport (ADR-151): the board's filing/verifying verbs and its comment (`board.issue.list/get/create/label/transition/comment`) run against the instance's own store with no credential (`connection:` waived, C333 if written), authorized by the node's own `capabilities:` grant exactly as on an agent/judge (#78=A; inert on a shell recipe, C332; missing grant named at compile time, C334). ACTION tool nodes may opt into the **Verified Action** quad (`goal`+`postcondition`+`policy`+`recovery`) so a brittle recipe self-heals (idempotent-skip → recipe → self-repair → agent → policy) instead of hard-blocking; the postcondition is the deterministic truth oracle at every rung. **Gates stay deterministic** — never attach recovery to a `recipe == postcondition` gate (enforced by C103–C106). See [docs/adr/044-adaptive-recovery-for-deterministic-action-nodes.md](../../adr/044-adaptive-recovery-for-deterministic-action-nodes.md). |
| **Compute** | Deterministic expression node for derived structured output (no LLM, no shell) |
| **Subbot** | Runs another `.bot` as a nested child run (`subbot <name>:` with `source:`, var mapping, resource leases, and an `isolated:` workspace-safety assertion); child outputs read back as `outputs.<subbot>.<field>`. Diagnostic C119. |
| **Emit** / **Wait** | In-bot event-driven primitives (**ADR-051**): `emit` publishes a named run-scoped event with an immutable payload; `wait` blocks a branch until that event fires (mandatory `timeout:` — the bornage). A reactive coordination pair between parallel branches (actor/CSP model, **not** the JS event loop — payloads are immutable, no shared mutable heap), backed by a run-local *reliable* registry, distinct from the lossy cross-run `pkg/eventbus`. Diagnostics C196–C198. See [docs/adr/051-in-bot-event-driven-primitives.md](../../adr/051-in-bot-event-driven-primitives.md) + [examples/events/pingpong.bot](../../../examples/events/pingpong.bot). |
| **Await answers** | `await_answers` (**ADR-081**): the deterministic sync point for async human questions — parks its branch (only its branch) until every pending `ask_user_async` question of the `from:` node (or the whole run) is answered; mandatory `timeout:`; output `{answers: [...]}`. Level-triggered against the interaction store (doorbell + 5s poll), so cross-process answers and resume both work. Diagnostics C240–C242. See [docs/async-interaction.md](../../async-interaction.md) + [examples/async-questions/main.bot](../../../examples/async-questions/main.bot). |
| **Done** | Terminal: workflow success |
| **Fail** | Terminal: workflow failure |


## The numeric contract of an execution

ADR-181 P9 (`pkg/runtime/value_contract.go`). An execution reads its values
under the contract its run's bound value format selects. `runValueContract`
reads the format the context binds. `startRunState` builds the run state of
a launch, a pause's resume and a failure's resume under it, and refuses a
context that binds another format than the record
(`store.ErrValueFormatChanged`). A fan-out branch inherits it. No site reads
the format itself.

| Site | Exact (format 2) | Legacy (format 1) |
|---|---|---|
| Expressions: `when`, compute, loop caps, `sized_by` | `expr.ExactNumeric` | `expr.LegacyNumeric` |
| Vars, at a launch and at a resume | `ir.ResolveVarTextExact` | `ir.ResolveVarText` |
| A `fan_out_each`/`foreach` collection given as JSON text | `valuecodec.DecodeJSON` | `encoding/json` |
| A `json` or `string[]` answer given as text | `valuecodec.DecodeJSON` | `encoding/json` |
| A loop cap given as a decimal lexeme | its exact integer | through binary64 |

So 9007199254740993 stays that lexeme through a var, a branch, a loop, a
child and a resume, and `n > 9007199254740992` takes the right edge.

**Refusals.** `ErrExactValueRefused` refuses what the exact reading cannot
hold: a var's text (a repeated key, invalid Unicode, a non-finite number)
fails the run at its start, unless a launch value replaces that default; an
answer refuses the resume before it writes; a fractional or out-of-range cap
refuses the crossing; a foreach collection's JSON text fails its back-edge.
A declared-type mismatch keeps its raw value, as in a legacy run.
`expr.ErrInexactArithmetic` refuses arithmetic that cannot stay exact: an
int64 overflow, an integer past int64, an operand binary64 does not hold
exactly (the decimal 0.1, an integer past 2^53) meeting a fraction, and a
fractional result binary64 does not hold. Decimal arithmetic is not
implemented: a fraction computes on binary64-exact operands to a
binary64-exact result, returned as its decimal lexeme. `100 * 0.5` is `50`;
`100 * 0.8`, `0.5 / 3` and `9007199254740991 + 0.5` are refused. An
operation with a native float (a declared `float`, `run.cost_usd`) computes
in binary64 and rounds, its other operand converted as IEEE 754 does:
`vars.budget * 0.8` with `budget: float` reads as in a legacy run. `sum()`
and a `+` chain fold left, so a refused partial sum refuses the whole, and
element order can decide a refusal. A decimal lexeme negates by its text, so `-0.1` is
the decimal. A refusal fails the site that meets it, with
`EXPRESSION_FAILED` at a crossing: a compute node, an edge's `when` (never
read as false), a loop cap, a `sized_by` reading the guard prices with.

A declared `float` (var, schema field, answer) is binary64 in both formats,
and an Exact run compares it with a decimal literal exactly: a `float` 0.1
is not the literal `0.1`. Declare `json` to keep the lexeme.

**Backends and sandbox (P9b).** A tool node's stdout, an action node's
answer, claw's answer in process and through the sandbox wire, and the
script host's frames read under the same contract; claude_code, an action
judged by `success_when` and the board's native transport refuse an Exact
run's call:
[backend-selection](../backends/backend-selection.md#an-exact-runs-values-across-a-backend).
A sandbox runner that read the exact task frame and refuses before running
the task — a task whose body does not decode included — announces the
contract it read on that refusal (`IOResult.ValueFormat`), so its cause and
exit status reach the node as in a legacy run; a runner that did not read the
exact task frame — an image that predates the frame — announces nothing and
is refused as lacking the capability. Over MCP, the Read limit cap caps a
`json.Number` beyond binary64's range as over every finite bound, whether or
not the call carries `pages`, and an error result that carries only
`structuredContent` is refused in an Exact run as a structured-only success
is: a result with text crosses through that text, and a failed call never
feeds a program's sink.

**Launch-time walks and route gates (P9c).** The usage-cap pre-flight walks
an Exact run's topology on its born inputs under the run's contract
(`ir.RunValueContract`, `ir.Workflow.LaunchVarEdgeFilterUnder`,
`ir.DecideOnLaunchVars`), so `vars.big > 9007199254740992` decides there as
at the crossing. The engine pushes the contract with the vars
(`pushExecutorVars`, `ClawExecutor.SetVarsUnder`): a model route's `when:`
evaluates in its mode at dispatch, at the admission seams reading that
chain, and in the walks over `RouteView.Values` (`model.FallbackWhenActive`,
`RouteViewForDispatchUnder`, the usage-cap view). A spend an output holds as
a `json.Number` counts (`extractUsage`).

**Not yet under the contract.** The conversation transcripts a backend
captures and replays, the literals a js or py `script:` body renders (its
interpreter's own numbers), the launch-time screens (`ir.ApplyRunFallback`,
`ir.ApplyPolicyLadder`, the runner's ladder escapes) and the route views
outside the runner (every `RouteViewForLaunch` walk, the publisher's and
`runview.refuseResumeOutsideAllowlist`'s `RouteViewForDispatch`), the
legacy var readings beside the run (the supervisors' `Engine.ResolveVars`,
the sandbox's file-secret vars in `startSandbox`), the sandbox start's
credential admission (`credentialRouteView`), which reads the executor
before `pushExecutorVars` and so an Exact run's route gates in the legacy
mode, the `node_finished` event's cost readers (`Engine.logEvent`,
`sumRunCostByDay`), the benchmark's usage totals (`pkg/benchmark`) and
`iterion report`'s token count (`pkg/cli`), the dry run's passes
(`pkg/dryrun`), the queue's v36 emission and HTTP ingress (P11b, P12), the
CLI's `--answers-file` read through
`encoding/json`, and an action node's connector answer past its numbers: a
repeated key keeps its last value and invalid UTF-8 is replaced
(`exec.decodePreciseJSON`), where the exact reading refuses both.

Witnesses: `TestExactRunKeepsEveryNumberExact` and
`TestExactRunFailsOnAWhenItCannotComputeExactly` (tagged, real Exact runs
on the filesystem store), `TestLegacyRunKeepsItsNumericReading` (the legacy
reading pinned), `TestExact*Refusal*`, `TestValueContract*`,
`TestExactNumericOperations`, `TestTheUsageCapWalkOfAnExactRunDecidesAsItsExecution`,
`TestAnExactRunsRouteGateDecidesUnderItsContract`,
`TestAnExactRunIsServedByTheRouteItsGateKeepsUnderItsContract` and
`TestTheUsageCapViewOfAnExactRunGatesItsRoutesAsItsExecution` (tagged),
`TestLaunchVarEdgeFilterReadsTheRunsContract`,
`TestARouteGateDecidesUnderTheRunsContractAtEveryReader`,
`TestTheDispatchServesTheRouteItsGateKeepsUnderTheRunsContract` and
`TestALegacyRunsRouteGateDecidesInTheLegacyMode`.

## Where the rest went

[DSL quick reference](dsl-quick-reference.md) · [errors, persistence and resume](dsl-errors-resume.md) · [worktree finalization](worktree-finalization.md).
