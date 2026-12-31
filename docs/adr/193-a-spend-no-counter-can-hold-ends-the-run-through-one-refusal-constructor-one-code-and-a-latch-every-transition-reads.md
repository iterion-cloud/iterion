# ADR-193 — A spend no budget counter can hold ends the run: one refusal constructor, one reserved code, and a run-level latch every transition reads

- **Status**: Accepted — the operator chose it on 2026-12-22, from three ways to finish #4512 put to it after three review rounds that did not converge; implemented by #4644 (`c93e04d3a`).
- **Date**: 2026-12-22
- **Deciders**: jo (the arbitration), Claude (the design and the implementation)
- **Serves**: [#4512](https://github.com/iterion-cloud/iterion/issues/4512) — a negative or past-range `_tokens` was booked without a guard and left the run running

## Context

A node's output can declare a spend, and its provider can report one, that no budget counter can hold. Among the cases:

- a negative `_tokens` or `_cost_usd`;
- a token count beyond the int range, or a lexeme beyond float64's;
- a cost that is not finite;
- a sum that would wrap a counter;
- under the accounting carrier, a receipt it cannot book, or a reading the execution collector cannot attest.

Before #4644 such a figure was booked without a guard. A negative token count went into the sum as is, which reads as room under every cap. A negative cost, or a lexeme out of range, was dropped without a word, which hides the spend from every cap. Either way the run went on under a budget that no longer bounded it.

The first fix ended the run at the node that met the figure. Three rounds of adversarial review then failed to converge, and each round found another exit that went on past the refusal:

- a fan-out branch that kept running;
- a `best_effort` join that tolerated the branch's failure;
- the real claw executor's ledger refusal, which the join never saw.

The refusal was also recorded `EXECUTION_FAILED`. That code is Transient, so the cloud runner redelivered the run until it parked in the dead-letter queue, and every redelivery met the same figure again.

On 2026-12-22 the operator was offered three ways on:

1. **Choke point + code** (recommended):
   - pros: a run-level latch that every finish, pause and join transition reads, plus a new reserved code that is never redelivered; future exits are covered by construction;
   - cons: one redesign pass and one full review.
2. **Ship the first commit:** fast, and already better than main, but it knowingly leaves the redelivery loop and the fan-out branches that go on past a refusal.
3. **Keep going exit by exit:** no new code, but each round so far had brought one to three regressions, and an exit nobody had found yet stays open.

The operator chose the first.

## Decision

### 1. One constructor makes a latched refusal

`runState.refuse` (`pkg/runtime/spend_refusal.go`) is the only constructor of a latched refusal. It builds a `RuntimeError` with code `SPEND_REFUSED`, naming what was refused, with the sentinel `errSpendRefused` in its chain. Three paths select the remedy before the latch copies the refusal.

- **`refuseSpend`**, for every booking that refuses:
  - the extraction of a node's declared figure;
  - the run budget's sum guard;
  - the accounting carrier's book and reconcile;
  - the execution collector's readings.
- **`runSubbotNode`**, for a child's `SPEND_REFUSED`, latched as its node's (§6).
- **`refuseCheckpointSpend`**, for a counter a resumed checkpoint holds (§7).

One writer relabels without constructing: `restoreKeepsRefusal` keeps the code of an end that already carries the sentinel (§4).

### 2. `SPEND_REFUSED` is a reserved, deterministic code

`store.FailureSpendRefused` (`pkg/store/lifecycle.go`) is classified `DispositionDeterministic` (`pkg/retrypolicy/classify.go`). No automatic resume re-drives it, and the runner acks it instead of redelivering it.

For an execution that holds a grant, the run ends `failed_resumable` with a remedy that tells the operator what to do.
- **A refused node spend:** fix the node's output or the provider, then resume by hand. This is deterministic because a resume re-executes the node, and a tool that prints an invalid `_tokens` prints it on every attempt.
- **A refused checkpoint counter:** resume by hand to go on. The next resume would go on by itself, since the counter is restored as 0. It is still deterministic because going on means accepting a spend that is lost, and that is the operator's decision.

### 3. The refusal is latched on the run

The latch (`spendRefusals`) keeps the first refusal of each key: the branch scope, then the node.

- The trunk and every fan-out branch share one latch, because a refusal anywhere is the run's.
- Concurrent branches latch in whatever order they finish. The run's record names the refusal with the smallest key among those latched, so it is the same whichever branch latched first.
- Which refusals get latched can still depend on timing: a sibling's failure or a budget trip cancels the other branches before they book.
- Nothing of the latch rides a checkpoint. Every writer that parks the run reads it, or is overwritten by the fan-out settle that reads it (§4). A checkpoint saved while the run is running reads no latch, and nothing goes on from it past the run's end.

### 4. Every transition reachable after a booking is dominated by a latch read

This is the class rule. A transition the run can reach after a booking either reads the latch itself, or is reached through a boundary that reads it.

**Writers that read the latch:**
- the failure writers (`failRunErrWithCheckpoint`, `failRunWithCheckpoint`), including the approval claim's own (`failClaimedApproval`);
- the pause writers: `doPause`, and `pauseOperatorWithCheckpoint` for the operator, daily-cap and budget-cap pauses;
- the drain and timeout teardown (`handleContextDoneWithDetail`);
- the recovery dispatch;
- a re-invocation with answers;
- a fan-out settling its branches (`execFanOut`, `execFanOutEach`, `execLLMRouterMulti`).

**Boundaries that read it:**
- the trunk's loop top (`execLoop`), ahead of every node, which covers the done and fail nodes (`publishRunFinished`, `failRunDeliberate`);
- the branch loop, ahead of a branch's next node, which covers a branch's human pause (`pauseBranchAtHuman`). A pause that lands before a sibling latches is overwritten by the fan-out's settle.

**The backstop.** `settleSpendRefusal` ends the run on any exit that leaves with a latched refusal no writer settled. Two examples: a refusal a booking door returned raw, and a pause a branch persisted before a sibling's refusal. The run then stays neither `running` nor parked.

**Writers outside the rule.** Writers that run before the run state exists have no latch: the setup outcome, the resume's sandbox park, the worktree-restore cancel, the budget preflight and the gate-replay flip. Of these, the budget preflight reads the counters instead (§7).

**What the latch overrides.** A failure writer records the refusal under `SPEND_REFUSED` whatever else ended the node, and keeps the cause's words in the message (`withSpendRefusal`). Three outcomes keep their own record:

- a failure that already carries `SPEND_REFUSED`;
- `AMBIGUOUS_EFFECT`, an undecided remote effect, which outranks the refusal and every resumable code;
- **an operator's cancel**, which ends the run `cancelled` even with a refusal latched (`handleContextDoneWithDetail`).

The refusal exists to stop a resume going on past it. A drain and a deadline park the run for exactly such a resume, so they end it `SPEND_REFUSED` instead. A cancel is the operator's explicit choice, and nothing resumes it automatically, so it stands. A branch cancel the fan-out sends (on a sibling's failure, a pause or a budget trip) is the engine's, not an operator's: an in-process subbot child it stops ends on its refusal.

A writer that has lost the run, or whose failure is already settled, writes nothing, so another writer's record stands. Losing the run means an ownership loss, a value-format refusal or a superseded resume.

One writer records after the run state is gone: a subbot child's resource restore that fails once the run has ended (`recordResourceRestoreFailure`). It reads the verdict from the run's end (`restoreKeepsRefusal`) and keeps a refusal's code and remedy. There, an undecided effect stays under the restore failure, and the refusal behind it is not promoted.

### 5. Every outcome the refusal reaches lands through the execution's grant

An execution that holds a grant writes every outcome through the compare-and-set fenced on its epoch. It announces the outcome only once the write lands (#4689). A storage error goes back to the caller and is never announced.

The refusal follows this rule like any other outcome: it adds a verdict to the writers, not a new way of writing. Without a grant, a failed checkpoint write falls back to a terminal `failed`, and status writes are not fenced.

### 6. A subbot child's refusal is its parent's

An in-process child that ends `SPEND_REFUSED` latches the refusal on its parent's subbot node. The parent reads it in two ways:

- by its sentinel, which `errors.Is` finds in every member of a joined error;
- by its code, for a failure rebuilt from the child's record.

So a parent's `best_effort` join cannot tolerate a child's refused spend.

The parent keeps its binding to the refused child. Resuming the parent alone reattaches that child and fails again. The parent's remedy names the direct child to resume first, both on launch and on reattachment. Rewinding the parent onto the subbot node, or onto the router inside a fan-out, releases the binding. The reattachment message drops the child's own remedy so the parent records just one (#4745).

### 7. A resumed checkpoint is refused once

A checkpoint carries no latch. A spend counter in it that no booking could have written was booked by an earlier engine. The resume refuses that counter when it restores it (`restoreBudgetAccounting`):

- the resume's first transition ends the run `SPEND_REFUSED`, naming the counter;
- the counter is restored as 0, so the next resume goes on.

The budget preflight reads the counters the same way. It judges no cap on a checkpoint that holds such a counter, so the refusal outranks a cap that the other counters cross.

## Consequences

- **A future exit is covered by the rule, not by a review that finds it.** A new transition the run reaches through a boundary that reads the latch ends the run on a refusal without further work. A writer that bypasses the boundaries breaks a written rule, which a review can check.
- **The rule has to be enforced.** It has been broken twice since it was written:
  - `recordResumeStop` (#4609) landed after #4644's base and reads no latch (#4713);
  - four writers already in the tree were found unread by the rebase review of #4644.

  Until a test enumerates the writers (below), the rule holds only as far as reviews check it.
- **The latch is per process.** It is lost in two cases:
  - the process dies between the refusal and the ending write;
  - the write of the refusal itself fails under a grant. The storage error goes back without the code, so the runner does not ack it as deterministic.

  Either way the redelivery re-executes the refused node, and stops only if the figure recurs. A one-off provider glitch does not recur, so the run goes on past it. That is the price of keeping storage errors unannounced (§5).
- **No escape hatch, and why that is not an artificial limit.** Philosophy rule 1 asks for an override on every bound. A refused spend is not a bound: it is a figure the ledger cannot represent, and booking it either way falsifies every cap the operator set. The operator's way on is explicit, and the remedy says it: fix the node or the provider, then resume by hand. A refused checkpoint counter is cleared by the next resume.
- **A manual resume of a parent whose child refused fails again** until the child is resumed or fixed. `docs/resume.md` does not say yet that the child is resumed first (#4577).

## Alternatives rejected

- **Ship the first commit** and ticket the rest. This knowingly leaves the redelivery loop until the dead-letter queue, and the fan-out branches that go on past a refusal.
- **Keep closing exits one by one.** Each review round found another exit, and a fix could reopen an earlier one. Nothing covers an exit nobody has found yet.
- **Book the figure as zero, or clamp it.** Clamping hides what the node spent from every cap, which is the defect itself.
- **Book it unguarded and go on.** That was main before #4644.
- **Reuse `EXECUTION_FAILED`.** It is Transient, so the run would be redelivered onto the same figure until it parked.

## Not decided here

- The legacy event reader's handling of numbers beyond float64 shipped in the same PR, #4644. It is a separate rule, documented in `docs/persisted-formats.md`.
- Under the accounting carrier too, a resume over an unbookable checkpoint counter refuses it once, at its first transition, naming it, through the grant-fenced writer (#4578). The checkpoint keeps the counter as read, the failure checkpoint holds it as 0, and the next resume goes on, exactly as on the plain path: §7 holds there.
- A subbot child running in another process does not yet receive the fan-out's cancel cause. It reads the cancel as an operator's and ends `CANCELLED`, so its refusal does not reach the parent (#4579). §4's branch-cancel sentence and §6 hold for an in-process child.

## Witnesses this record owes

- **An inventory of the run's outcome writers, read from the code** (#4714). It must collect every call site in `pkg/runtime` that writes a run's status or outcome. Each one must read the latch, be reached through a boundary that reads it, or be exempted by name with its reason. The inventory must go red on a writer added without either. Today each writer is pinned by its own test (`spend_refusal_outcome_writers_test.go` and siblings), which does not catch the next writer.
- **The writers still open:**
  - `recordResumeStop` reads no latch: a drain or a deadline that reaches a resume just after its claim records `INTERRUPTED` or `TIMEOUT` over a latched refusal (#4713).
  - An exact approval's failed checks go through the run's writer, which reads the latch, instead of the claim's writer `failClaimedApproval` (#4713).
  - The carrier's resume (#4578) ends as §7 says, pinned by `correction_checkpoint_spend_refusal_test.go`: the refusal once at its first transition, through the grant-fenced writer, the counter held as 0, the next resume going on.
  - A re-driven parent re-attaches a refused child (#4577). `pkg/runview/subbot_spend_refused_test.go` checks which child the parent names at launch and on each reattachment (#4745).
