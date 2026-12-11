# ADR-184 — A resumed run says why, and reads as one story

- **Status**: Accepted — the operator chose the direction on 2026-12-02 and accepted the record with its implementation, [#4132](https://github.com/iterion-cloud/iterion/pull/4132), on 2026-12-06. Where the implementation had to choose is in *Implementation notes*.
- **Date**: 2026-12-02
- **Deciders**: jo (the direction), Claude (the design)
- **Relates to**: [ADR-183](183-a-paused-run-stays-warm-for-an-idle-window-before-it-is-parked.md) (a paused run stays warm) · [ADR-106](106-resume-restores-the-scratch-banked-at-teardown.md) (a resume restores the scratch banked at teardown)
- **Serves**: [#4034](https://github.com/iterion-cloud/iterion/issues/4034) · epic [#1412](https://github.com/iterion-cloud/iterion/issues/1412)

## Context

After a human answer, the studio shows the run as **"Attempt 2 · Current"**
with "Metrics for this attempt" (`studio/src/components/Runs/runView/AttemptPicker.tsx`),
and nothing says why.

On a Saboteur run in production (`01a237d3-025c-77d3-a3c5-100475967d5a`,
2026-12-02), the operator accepted an approval and saw three things that
nothing on the screen explained:
- a second attempt;
- metrics that seemed reset;
- a minute of silence while the sandbox restarted (57 s, see
  [ADR-183](183-a-paused-run-stays-warm-for-an-idle-window-before-it-is-parked.md)).

The record cannot say why either. `store.RunAttempt` carries `id`,
`started_at`, `workflow_hash` and `budget`, but no cause. A screen cannot
show what its record does not hold, and rebuilding the cause from the order
of events would be a guess.

## Decision

**A resumed run says why, and the run reads as one story.**

1. **The attempt carries its cause.**
   - The producer that opens the attempt writes it into the attempt record,
     at that moment.
   - The causes: `started`, `resumed_after_answer` (with the human node and
     the interaction), `resumed_after_failure`, `operator_resume`,
     `capacity_retry` and `recovered` (a runner was lost).
   - The record also holds the gap it closed: paused at, resumed at, cold or
     warm.
   - No reader reconstructs a cause from the event stream.
2. **One run, one story by default.**
   - The run view totals cost, tokens and duration over every attempt.
   - The per-attempt view stays available as a filter, labelled by its cause:
     "2 · resumed after your answer on `approval`, 18:40".
3. **The timeline marks the pause and the resume.**
   - The conversation and the event log draw them where they happened.
   - At the pause: "⏸ Waiting for your answer on `approval`: sandbox saved".
   - At the resume: "▶ Resumed after your answer: new sandbox (57 s)", or
     "▶ Continued in place" when ADR-183 kept the run warm.
4. **The pause form says what submitting does.** It continues the run in
   place (warm), or resumes it in a new sandbox in about a minute (cold).
5. **The budget says its scope.** Wherever a budget is shown, it says whether
   it applies per attempt or per run.

## Options considered

- **Hide attempts.** Simplest on screen. It loses the execution history that
  explains a failure after a resume, and the per-attempt budget would then
  act invisibly. Rejected.
- **Derive the cause in the studio from the event stream.** No schema change.
  But the cause would be rebuilt from an order nothing guarantees, and every
  other reader (CLI, MCP, the run report) would rebuild it again,
  differently. Rejected: the fact travels with the attempt.
- **Label only (the cause on the picker, nothing else).** Cheap. The run
  still reads as two pieces, and the minute of restart still looks like a
  hang.

## Consequences

- `RunAttempt` gains a typed cause and its gap, which changes the contract:
  - the run snapshot, OpenAPI and studio types;
  - the CLI and MCP readers that list attempts.
- The run view defaults to whole-run totals, and existing per-attempt
  readers keep working through the filter.
- A cold resume looks like what it is, a restart with its delay. A warm one
  (ADR-183) looks like a continuation.
- Tests:
  - each cause is written by its producer;
  - the default view totals every attempt;
  - the resume marker says cold or warm;
  - the pause form's copy follows the window.

## Implementation notes (#4034)

How the decision landed, where it had to choose:

- **The cause sits in the attempt's snapshot**, the content-addressed record
  that holds the attempt's provenance, and so in its digest; the run's attempt
  index copies it. A pause records its time on the checkpoint
  (`Checkpoint.PausedAt`, whole milliseconds), and the resume that closes the
  gap reads it from there. The claim that opens the attempt consumes that
  time, as it consumes the pause's pointer: a stop that writes no checkpoint
  of its own before the next node does cannot hand a closed pause to the next
  attempt. A fan-out's pending gate carries its time with its pointer
  (`ParallelCheckpoint.PendingPausedAt`), so a sibling's checkpoint keeps it.
- **The engine writes the cause where the attempt opens** (`markResumed`): an
  answer names its gate; a claim from an operator's pause or cancel is an
  operator resume, the answered gate's replay of an operator-stopped run
  included; a recovery pause or a failure is a resume after failure. Only an
  answer, an operator resume and a recovery pause carry a pause's time. A
  trigger that knows more names it (`WithResumeCause`, carried on the queue
  message as `ResumeSpec.Cause`): the platform's scheduled retry is a capacity
  retry.
- **An automatic re-drive names the cause the park's code proves**
  (`store.ParkCause`): a capacity park is a capacity retry, a lost runner
  (`INTERRUPTED`, `PROCESS_ORPHANED`) a recovery, any other park nothing — the
  claim path decides, which sees whether it replays an answered gate. Every
  re-driver reads the same rule: a cloud delivery that reaches its run parked
  since its publication — a launch, or a resume cut short by a drain, a lost
  lease or a sandbox it could not place — and an adopted orphan, a recovery
  whatever its message; the CLI's `--auto-resume` and the board dispatcher's
  retry (`Engine.ResumePark`); the studio server's detached runner passes an
  automatic resume as `iterion resume --automatic`. The cause travels on
  `run_resumed` and into the attempt; no reader rebuilds it.
- **What stays as it is**: an operator's resume of a run cancelled by a
  status-only write carries no pause time (the cancel records none); a board
  dispatcher's in-process retry of a run its operator paused reads as an
  operator resume.
- **A warm continuation (ADR-183) opens no attempt**: its gap is on its
  `run_resumed` (`in_place`, `paused_at`, `waited_ms`), whose cause says warm.
- **The run view opens on the whole run**: its duration is the engine's
  cumulative active clock. The attempt picker filters to one attempt,
  labelled by its cause.
- **The budget's scope is the run's**: a resume restores the spend from the
  checkpoint, and each attempt re-reads the caps; the budget section says so.
- **The timeline marks pauses and resumes in the conversation.** A cold
  resume's restart is measured from its `run_resumed` to the first node that
  starts again.
