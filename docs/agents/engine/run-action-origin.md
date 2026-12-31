# Run action origin

Companion to [run-ws-origin.md](run-ws-origin.md), whose gate admits a request
on its expected birth. Admission is a read: the run can be replaced right after
it. An admitted action is held to the run it was admitted on
(`pkg/server/run_origin_action.go`, `runview.ActionOrigin`).

## Carriers

A handler reads the gate's admission for the path's run (`admittedAction`).
Unchecked — no expectation, `ITERION_RUN_BIRTH_CHECK=0`, another run than the
path's — it calls its service as the CLI, MCP and bots do: the request context
unbound, no read added. Checked, it uses one carrier, frozen per route and
envelope by `TestEveryRunMutationHasACarrier`:

- **Bound.** The service call runs under `store.BindRunObservation` of the
  admitted origin — never the identity context, nothing an execution keeps —
  so each store access refuses a successor: merge and its conflict routes,
  commit-and-finalize, rename, delete, tags, notes, watch, queued messages and
  their cancel, file content, the inactive cancel's flip. The three GET reads
  take the same binding and keep their own failure mapping.
- **Expected.** An action that continues an execution or reads other runs
  carries `runview.ActionOrigin`: `Verify` compares a loaded run with it
  (header and stored tenant), `Bind` binds a named store-only write of that
  run; the execution never inherits the binding. Resume verifies its load
  before its admission and orphan reconcile; binds its artifact pass (reads
  and violation event) and its budget writes, a write refused on a lost
  origin refusing the resume in every local mode; verifies again before its
  first effect on the run's directory (log, files, lock file) and under the
  spawn lock; binds `spawnRun`'s budget replay; and hands its engine the
  check (`runtime.WithResumeRunCheck`): the engine verifies the run it
  loads, the one its claim is anchored to.
  Answer-human and host events resume with it; an interaction answer's loads,
  record, queue and pending re-check run bound and its auto-resume carries it.
  Rewind verifies after its load, fork verifies its source (the child is
  created unbound), assistant watch and mission creation verify the target.
  Their other reads stay unbound: the loads of the resume handler (its
  answer-upload promotion runs bound), answer-human and the host event before
  Resume, the chat-history projection, a watch's target snapshot.
- **Pre-checked.** A signal keyed by run ID — the in-process and dispatcher
  cancel, pause, bump-loop and raise-budget, browser attach — follows a bound
  load of the run.
- A watch or mission stop is keyed by its own ID; the shell and the CDP pump
  are admitted at the upgrade only.

A body field is compared right after the handler's own load of that run (a
mission reattach loads it first).

## Failure rule

A checked action that fails, whatever the error, reads the addressed run's
origin again, unbound (`Service.CaptureRunOrigin`). Only when that run is gone
or holds another birth does it answer 409 `run_origin_lost` naming the run,
with a Warn log naming the route, the admitted birth and what holds the ID now;
otherwise the handler's own mapping answers. A birth never returns once
replaced, so the verdict is read from the run itself: another run's absence (a
body-carried run, an assistant run, a projection's source) never marks the
addressed run lost. A resume's or answer's refusals before it resumes — the
launch gate's denial, a source that does not resolve — follow the rule: they
judged the run behind the ID now. A delete that fails past its store's bound
check (part-way, its tombstone written) answers its own error: the run read
gone is this request's deletion, and only another birth is a loss.
A run store that may drop the context
(`store.RequireBoundObservationStore`) is refused before the action: 503
`scope_unavailable`.

## Store doors

The filesystem store compares a write's binding under its mutex and the run
lock. A bound `DeleteRun` parses the strict header of the `run.json` it would
remove and compares the binding and the stored tenant, as a bound load does; a
bound delete of an absent or deleted run answers `ErrRunNotFound` /
`ErrRunDeleted`.
Unbound deletes (the prune, the CLI, internal callers) read the format and the
writer fence of the header (`requireRunJSONStorage`): a `run.json` that claims a
data protocol is parsed strictly and a protocol-1 run is refused before the
tombstone or the reap, unless its marker already decided the deletion and the
build stores protocol 1; one that claims none keeps every shape the format accepts.
The decided-only delete (`store.DecidedRunDeleter`, entered by
`store.FinishDecidedDeletion` from the delete authorities a refused read door
turned away) finishes a deletion whose marker or tombstone still stands and
plants none: it refuses a missing marker or a live run with `ErrRunNotFound`
before any write, so a successor born after a prune survives, reports a
finished removal, and answers a complete tombstone as nothing to do.
On Mongo the sweep of a pending cleanup is claimed in the transaction that
decides it, one call at a time: a call that meets a live claim sweeps
nothing and answers `store.ErrRunDeletionHeld` — the decided-only delete
and a plain or bound `DeleteRun` alike; `DELETE /api/runs/{id}` answers
409 — so a second call never sweeps beside the holder to outlive its
completion and empty a successor's objects, nor reports a deletion whose
objects stand. The org purge lists a tombstone whose cleanup is pending
(`ListRunIDsForPurge`) until a pass finishes it: a held or failing cleanup
withholds every pass, named (`ForceSweep` passes it, logged), and the runs
row that alone attributes the objects stays. The decided-only delete keeps
its claim while it sweeps; a call that took a claim gives it back when its
sweep fails or its caller goes away, and a holder that learns its claim is
no longer its own has the context of its sweep cancelled and completes
nothing. A claim no call kept for five minutes is taken over by the next
call; the held answer names that instant. The call that plants a tombstone
claims nothing: a retry beside its sweep claims the cleanup, loses the
claim at the planter's completion and answers the complete tombstone's
nothing-to-do.

Mongo compares the binding at each read. `SaveRun`, the child-record
transactions, the merge doors and `DeleteRun`'s transaction write
conditionally on what that read saw. Under a binding every metadata write
through `runMetadataFormat.filter` (`updateRunMetadata`,
`findOneAndUpdateRunMetadata`: outcome and status CAS, watched issues, budget
writes, the queued flip) also evaluates the bound birth inside the write, `""`
included; a miss answers `ErrRunDataIdentityChanged`. Unbound metadata writes
carry no birth predicate.

## Cloud

`SubmitResume` verifies the expectation on the document it republishes from
and runs its queued claim bound; credentials, stamps, the publication and the
rollback after the claim keep the unbound context. A checked cancel calls
`Service.CancelCtx` with its bound context detached from the request
(`context.WithoutCancel`): `CancelRunWithReason` keeps the binding through
`store.WithoutTenantFilter`, so its load and status flip refuse a successor,
and its NATS cancel follows only a flip that changed the run. After a flip
that changed nothing its bound re-read's refusal is the answer, never the
no-op of a settled run. An unchecked cancel is `Cancel`, on
`context.Background`.

## The run socket

On a socket admitted on an expected birth, with `ITERION_RUN_BIRTH_CHECK` not
`0` when the envelope arrives: `queue_message` and `cancel_queued_message` run
bound, `cancel` follows the HTTP cancel, `pause`, `bump_loop` and
`raise_budget` are pre-checked, and `answer`'s resume carries the origin while
its load and chat-history read stay unbound. A failure follows the rule above
— its Warn names the envelope and the admitted birth, not what holds the ID
now — then closes the socket `scope_lost`. Any other socket makes the unbound calls;
the bound load of [run-ws-origin.md](run-ws-origin.md) still precedes each
mutating envelope. No header, field, error code, close token, queue or NATS
message is added: older studios, runners and CLIs see the same wire.

## What this does not establish

- Signals keyed by run ID — the Manager's cancel and pause, the dispatcher's
  cancel, the steering channel and NATS steer, the async-answer wake, browser
  attach, the NATS cancel subject — are pre-checked, not bound: a run deleted,
  recreated and launched between the pre-check and the signal receives it.
- Rewind's writes after its `Verify` are check-then-act. A resume refused
  under the spawn lock or by its engine still runs `FireForRun` and
  `emitRunOutcome` for its run ID, whichever run holds it.
- Runners and subprocesses re-read the run by ID, unchecked: the cloud
  runner's `Engine.Resume` and a detached `iterion resume` get no
  `WithResumeRunCheck` — only the in-process engine does. A detached checked
  resume that raises no budget spawns its subprocess with no verification
  after the one at the top of `Resume`.
- A checked resume's run log, files directory and lock file are created after
  its last verification before them, check-then-act: a successor recreated in
  that window gains those entries, and the lines the refused resume logs.
- A merge's forge token (`forgeTokenForRun`) is opened for the record the bound
  load returned, under no birth condition. Mongo's delete releases
  credential-slot holders by run ID across tenants (`credSlots.UpdateMany`, by
  design), only under the run's pending tombstone (a bound delete's, or the
  decided-only delete finishing one).
- Mongo's cleanup claims are leases on each writer's clock: a sweep that goes
  five minutes without keeping its claim (a plain `DeleteRun` keeps none, a
  stalled holder cannot) runs beside the call that takes it over, and a retry
  beside a planter's sweep runs to its next keeping (a minute) past the
  planter's completion. A prune that reaps the tombstone meanwhile exposes a
  successor born under the ID to that sweep.
- With auth on, `scopeRunByID` answers 404 to a run its read finds deleted,
  before `handleDeleteRun` runs: a retried `DELETE /api/runs/{id}` leaves a
  stopped deletion as it stood. The handler's decided finish (204, or 409 on
  a held cleanup) is met under DisableAuth.
- Effects outside the run store — git between the bound load and the CAS, the
  workspace file write, model calls, forge pushes: the bound load guarantees
  the record they derive from, not the files they touch.
- Body-carried runs (handoff, delegation and launch `source_run_id`, launch
  `parent_run_id`, the assistant run of watches and missions) are
  check-then-act. The fork reads its source after the check without a binding:
  a source replaced mid-fork can leak its successor's data into the child.
- Assistant watches and missions record their target's run ID, no birth: they
  keep following the ID after a replacement.
- The confirm read: "lost" is monotone, "intact" is a read a later replacement
  can overtake; under a non-primary Mongo read preference both reads can lag.
- The socket's act rung reads the run's team (`runTenant`) without the
  socket's origin right after `originHolds`, under DisableAuth's dev identity
  as under a credential: its read door binds only the header it observes.
- A bound delete racing another delete of its run answers 204 on Mongo (the
  tombstone keeps the birth: the idempotent success; 409 while another call
  holds its cleanup) and 409 on the filesystem (`ErrRunDeleted`); neither
  reaches another run.
- An interaction answer's auto-resume sends no answers, which
  `validateResumable` refuses for a run paused on a human: that resume does not
  run, expected or not.
- The socket `answer`'s chat-history failure has no witness: no test surface
  declares `history:`.
- Mongo's reads of tags, git metadata, turns and route decisions compare no
  binding yet: their filters carry the run ID and the tenant, never the birth.
- Authorization: the birth is provenance; standing ticks and the mutation gate
  stay the authority.
