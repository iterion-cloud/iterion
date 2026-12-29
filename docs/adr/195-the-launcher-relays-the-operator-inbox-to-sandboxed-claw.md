# ADR-195 — The launcher relays the operator inbox to sandboxed claw

- **Status**: Accepted — implemented, and witnessed through Docker and on a local Kubernetes cluster ([where](#where-the-evidence-lives)); no production cluster has shown it yet.
- **Date**: 2026-12-28
- **Serves**: [#4516](https://github.com/iterion-cloud/iterion/issues/4516), [P12](../acp-turns.md)

## Context

A sandboxed claw turn needs operator messages even when its container cannot reach the run store.
Only the runner knows which completed model call carried a message. Only the
launcher has the execution authority to change the row. Giving the runner a
local store path would not work in a sibling pod and would make the two modes
disagree about who owns delivery.

## Decision

Use the existing [runner channel](../../pkg/backend/delegate/envelope.go)
for both local and cloud execution. One invocation is one task crossing on
one connection, not a run, session, branch name or attempt number. The
launcher owns selection, state transitions and reconciliation. The runner
implements the [generation hook](../../pkg/backend/model/generation.go) and
tracks the IDs carried by each call. There is no new durable delivery queue.

### Start without a version lockstep

The runner writes one small `runner_capabilities` envelope listing
`inbox_relay_v1` before reading the task. It does **not** wait for a reply.
An old [multiplexer](../../pkg/backend/delegate/multiplexer.go) ignores an
unknown runner envelope. Keep that first write within the startup pipe's
capacity: an old launcher sends its preamble and task before reading stdout.

A new launcher starts its single reader before sending the task. It waits
only within a bounded, configurable startup interval for the announcement;
an old runner is waiting for the task. Preserve every existing pre-task
requirement, including approval and workspace trust. Confirm activation only
in an optional task field, never an unsolicited launcher envelope. Include
the host-validated final-drain window there (unset: two minutes; zero:
unbounded retries for transient errors until cancellation). Preserve the
terminal `unreadable` classification: with no items to inject, even a zero
window ends that final drain on the first deterministic read failure. Ack
retries remain separately bounded. Invalid configuration is not a default.

Without a timely compatible announcement, send the legacy task and record
`inbox_unbound` with the reason when an inbox was expected. A late announcement
does not switch modes. A new runner with an old launcher sees no confirmation
and sends no inbox requests. The old launcher cannot promise a warning.
After activation, a broken channel is an error, not a downgrade.

### Authority belongs to the invocation

Resolve the task's inbox scope once using the same rules as in-process claw.
A disagreement leaves the task running unbound. Retain the tenant, run-data
binding, run, active node, execution epoch and store on the launcher. Branch
inbox identity does not grant session identity. No wire field selects these
values. Accept only run-wide rows or rows targeted to that node.

Both stores must check current execution ownership **atomically with each
transition**, including detached acknowledgements. A preliminary lease read
is not a fence. Taking a message requires a running execution. Settling one a
completed call carried requires only that no other execution acquired the run
since: a cancel recorded by another process ends the run before its node hears
of it. On ownership loss stop serving the invocation, including
cached deliveries. A frame already in transit cannot be recalled. A retired
branch cannot transfer its authority to a sibling. This authorizes requests
on this connection; it assumes a dedicated runner and controlled IPC ends.
It does not isolate a hostile process from a store mounted by `host_state:
auto`. The relay requires no such mount.

### Requests, pages and receipts

Use the existing correlated envelope ID, distinct from a message ID. Only
one logical inbox operation is outstanding at a time per invocation.

| Request | Result | Meaning |
| --- | --- | --- |
| `inbox_drain` | `inbox_drain_result` | Ordered `items` with `id` and `text`, `more`, `complete`, optional error and continuation. |
| `inbox_ack` with `ids` | `inbox_ack_result` | `unacked` subset and optional error. The acknowledged complement is settled. |

Select a page **before** changing any row. Budget the encoded NDJSON line,
including escaping, IDs, metadata and framing, against the channel limit
(4 MiB). Use an explicit subset of IDs, not a text-only drain followed by
truncation. Apply the conditional `queued → delivered` transition only to
selected rows. A confirmed concurrent winner excludes that row. Keep every
successful item even if a later operation fails. Distinguish `not_applied`,
`uncertain` after host reconciliation, and `unreadable`. An uncertain write
and another concurrent drainer can still present a message twice; this
contract does not add a durable owner receipt.

For one oversized item, preflight a sequence of individually bounded frames.
Use one delivery transition, then serve contiguous UTF-8 fragments with the
same message ID, offset and final marker. Bind continuations to this invocation
and item. Finish the item before selecting another. The runner checks offsets,
ignores identical retransmissions and rejects gaps or conflicting bytes. Only
a complete item reaches generation. Never split the text into model messages.
A failed continuation is an incomplete drain; preserve earlier complete items.
Budget acknowledgement lists and their worst-case replies too.

Fragmentation covers the inbox only. The [ACP model relay](../../pkg/backend/acp/relay.go)
sends the entire carrying request in one frame, including history, tools and
system blocks. Check the encoded request and envelope before dispatch. If it
cannot fit, report the size failure without logging content, withhold the
provisional answer and do not acknowledge the batch. A delivered row can
therefore remain delivered. Test both a fitting request and a reassembled
item that exceeds the downstream limit; count actual model calls and receipts.

The host tracks which IDs it handed out in full. Reject an acknowledgement
containing any other ID before touching the store. Retain settled IDs for
idempotent retries, not for fresh delivery. Acknowledging an already consumed
row emits no second event. A row can be consumed without an event if the
write of the event fails or the transition succeeded despite an error.

Freeze the eligible page set at the start of each `Drain` so new arrivals
cannot prolong it indefinitely. Follow successful `more` replies within that
same hook call. Return the accumulated items in order, even on a later error.
Generation resumes as soon as the hook returns any text. Test two successful
pages that fit together in the last permitted model request: that request must
carry both pages. If the second page fails, return the first with the error
and retry the remainder only at the next eligible drain, if any.
Only a complete, error-free drain with no items across all pages proves emptiness.
Do not advance the host's queue-version shortcut on a partial read. At an
eligible final drain, withhold the provisional result on exhaustion; preserve the engine's
`AMBIGUOUS_EFFECT` refusal. The window bounds retries, not store commit time:
the reply to the drain in flight when it closes is awaited for the launcher's
own budget and its reading back of an uncertain delivery, and a message begun
is read to its last fragment, since that row may be delivered already.
Do not add drains after the last permitted call, on schema-only paths or in
structured recovery where the existing loop makes no carrying call.

### Replay and scheduling

Keep the operation kind, request contents and result by request ID in memory
until the invocation ends. A live-channel
timeout retries the **same ID and contents**: join in-flight work or replay
its result, never repeat selection. Reject reuse with another kind or payload.
A request the launcher left unanswered (its generation or its budget ended
first) changed nothing, and holds up no other: the runner can settle a
completed call before it repeats a cut drain. A drain is ordered by the page it
continues, an acknowledgement by the IDs handed out; IDs need not follow each
other.
A completed partial result advances to a new request for the remainder. Apply
each reply once. Route by kind and ID; discard stale inbox replies without
resolving or refusing any waiting permission or model request. The runner gets
the code of a store failure, the launcher's log its cause. No message
text belongs in diagnostic logs. Replay costs memory proportional to the
invocation's traffic and does not survive a fresh crossing.

Keep store work off the reader and shared writer. Use a separate bounded
inbox worker that writes one reply at a time: control, permission and model
traffic passes between two of its frames. The host caps request budgets, counts queue time, expires queued work
and cancels active work at expiry. Reconcile uncertain writes under the same
ownership rules. A new wait for a cached reply does not extend store work.
A stalled transport must time out, not hold the shared writer indefinitely.

### Cancellation and the lifetime of message IDs

Generation cancellation is not transport teardown. Notify the runner, stop
new drains, and keep the channel open only for settlement of authorized IDs.
The exit path has one detached acknowledgement attempt of at most ten seconds,
separate from the overall shutdown deadline. Order normal settlement as
`ack → ack_result → result`. On timeout report the unresolved outcome; do not
claim consumption or turn a ready pause into a retry loop. Cancellation before
pause persistence may still win. Close the channel and discard invocation state
on teardown, even if settlement failed.

The channel closes with its node when no message is owed, and otherwise
fifteen seconds after it at most. Leaving the crossing then ends what still
runs in the container ([ADR-127](127-an-agent-nodes-processes-end-with-the-node.md)).
A commit or a launcher tool that ignores its cancellation holds that return.

A model refusal or a launcher call that fails the relay ends the generation
the same way, so completed calls settle first; a call sent past it is dropped,
and the first cause stays the verdict.

| Boundary | Fate of the IDs |
| --- | --- |
| Carrying call completes | Acknowledge its batch, not a later drain. A tool error does not undo the call. |
| Carrying call interrupted or fails | Do not acknowledge; delivered rows can remain delivered. |
| Ack fails | Retain unresolved IDs for eligible retries in this invocation. An error does not prove the write failed. |
| Ack applies but reply is lost | Replay the same request on the live channel; never emit a second consumed event. |
| Same-process retry | Reuse pending IDs only while the same crossing lives. A new runner in the same process is a fresh crossing. |
| Question pause | Attempt exit settlement before saving the conversation. Resume does not reconstruct pending IDs. |
| Recovery pause or restart | No new crossing inherits the allowlist. Do not infer receipt from a row or bypass an ambiguous-effect refusal. |
| Branch retires or lease changes | Stop serving it. Unclaimed rows remain subject to normal targeting; incomplete deliveries are not automatically requeued. |

## Evidence required before changing P12

Exercise the public engine through local sandbox and real cloud native exec,
including cancellation and a store unavailable inside the runner. Test both
mixed-version binary pairs, old preambles, and late announcements. Stall a
drain while an approval and a model call complete. Lose a reply, retry it,
then drain again and approve an unrelated request. Count store transitions,
model sightings and events independently.

On both stores, force competing readers to load the same row before either
writes. Transfer ownership between launchers during drain, ack and detached
settlement. Cover partial failures, escaped frame boundaries, oversized text,
interrupted fragments, unauthorized IDs, final-window expiry and zero, and
count doorbell skips and forbidden post-call drains. A mock transport alone
does not establish the cloud guarantee.

### Where the evidence lives

| Claim | Witness |
| --- | --- |
| Public engine, real runner, real container that cannot reach the store: delivery, cancellation, old runner, on both stores | [`TestSandboxInboxDocker`](../../pkg/store/mongo/inbox_sandbox_clilive_test.go) (`task test:clilive:inbox:docker`) |
| The same through the Kubernetes driver's native exec, between pods | `TestSandboxInboxKubernetes`, on [a disposable cluster](../../scripts/test-inbox-kind.sh) (`task test:clilive:inbox:kind`) |
| Competing readers, and takeover during drain, ack and detached settlement, on both stores | [inbox_relay_owner_test.go](../../pkg/store/mongo/inbox_relay_owner_test.go) |
| Startup, late announcement, stalled drain beside an approval and a model call, repeated and lost requests, settlement after a stop | [delegate](../../pkg/backend/delegate/inbox_relay_test.go), [runner](../../cmd/iterion/claw_runner_inbox_test.go) and [startup window](../../pkg/backend/model/inbox_startup_window_test.go) tests |
| Frame boundaries, oversized text, unauthorized IDs, partial failures, doorbell | [inbox_relay_test.go](../../pkg/backend/model/inbox_relay_test.go) |

An old launcher ignores the announcement: its multiplexer drops an unknown
runner envelope. No automated test keeps an old launcher; the pair ran once,
by hand, with the launcher of commit `3414d9461`.
