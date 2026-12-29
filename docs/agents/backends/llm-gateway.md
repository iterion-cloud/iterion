# The LLM gateway's ledger

**Read it when** you change how iterion's own LLM gateway counts money:
`pkg/llmgateway/ledger`, its MongoDB documents, or the caller that admits a
call. The decision is
[ADR-196](../../adr/196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md);
the documents are drawn in
[data-model-llm-gateway.md](../../diagrams/data-model-llm-gateway.md). Only the
ledger exists so far: no service, no key, no price.

## What a caller does

`Ledger.Admit` holds the most a call can cost on every holder and returns an
attempt. The caller lists the holders, the global one included: `Global`, `Org`,
`Team`, `Member` when the key has one, `Key`. The call may leave only then, once, within `Options.CallFor`.
`Ledger.Settle` closes the attempt at its cost. A `*Refusal` names each limit
that blocks; `ErrUnavailable` means try again, `ErrBusy` among them when this
process already admits `Options.MaxAdmitting` calls; `ErrClosed` means a sweep counted
the call first. Every replica runs `Ledger.Run` and `Mongo.Run`: without the
second, the database's clock goes stale and the ledger stops admitting calls.

## What must stay true

- **The attempt record decides, the holders follow.** Insert open, hold, move to
  sent, close once, settle each hold. A write added between two of these needs
  its place in `testChaos`.
- **An administrator's change needs what a call needs.** A pause or a top-up that
  an isolated primary took would vanish with it, so while the ledger refuses
  calls it refuses these too.
- **An unclear answer is a refusal.** A write that returned an error may have
  been applied, now or later. The call does not leave, and nothing is reissued.
- **An amount can end too high, never too low.** While no majority answers,
  closings and settlements go through on the primary alone: losing one brings
  the hold back.
- **A limit is judged by the write, not by the read before it.** The read only
  spares the shared documents a refusal it already shows. `Holder.blocks` and
  the filter of `Mongo.Hold` are one rule written twice;
  `TestMongoHoldsExactlyWhatTheExplanationAdmits` compares them.
- **A removed window never reopens.** `Prune` raises the holder's cutoff in the
  write that removes the amounts, and no hold enters a window that ended by it.
- **The sweep reads the holds, then their records.** A record is inserted before
  its holds and removed after them, so a hold without a record was settled. `New`
  refuses a `RecordsKept` or a `WindowsKept` that a late write could outlive.
- **A primary that stops answering is not trusted.** Trust in a primary alone
  ends with the first write or probe it does not answer, and when its term
  changes. A new term waits its 15 seconds.
- **Waiting here is not silence there.** An operation takes one of
  `MongoOptions.MaxInFlight` places before its `AckWithin` starts. Were the wait
  counted, a burst would pass for a lost majority and stop every call. The probe
  takes no place, so the client's `maxPoolSize` must exceed `MaxInFlight`.
- **A read of the holders is a page.** Their number has no limit, and a read of
  all of them would one day pass `AckWithin` and stop every sweep. The partial
  index `holding` finds those with a hold.
- **A holder's running calls live in its document.** Past some 140,000 at once it
  reaches MongoDB's 16 MB: its own calls then get `ErrUnavailable` until others
  end.

## Traps of the driver

- A context with a deadline makes the driver send `maxTimeMS`, so the server
  itself stops waiting for a majority. Without it, each probe of a set that lost
  its secondary would leave a server thread waiting.
- The same deadline lets the driver resend an operation without limit. That is
  safe for a write, which the server recognizes, and for a primary read. It is a
  tight loop for a majority read a primary cannot serve: the ledger makes none.
- `MongoOptions.DegradedAfter` must exceed the set's `electionTimeoutMillis`.
  Below it, a process cut off together with the old primary trusts it, and what
  it counts is rolled back. The store refuses it when it opens and before it
  trusts a primary. A user who may not read the set's configuration
  (`clusterMonitor`) needs `ElectionTimeout` or `Strict`.
- `Cursor.All` closes its cursor without a deadline, so a primary lost in the
  middle of a read would block the sweep: `find` iterates and closes by itself.

## Prove a change

| What | How |
|---|---|
| The protocol, in memory | `go test ./pkg/llmgateway/ledger/` |
| The same suite on MongoDB | with `ITERION_TEST_MONGO_URI`, a replica set; CI's `mongo-conformance` job runs it |
| Calls per second with 1, 4 and 8 replicas | `go test -run '^$' -bench MongoReplicas -benchtime 2000x ./pkg/llmgateway/ledger`, with the same variable |
| Secondary lost, primary killed, primary restarted while trusted alone, primary isolated | `task test:mongo:psa:llm-gateway`; needs docker, no CI job runs it |

Each guard has a control that breaks without it: `readThenWrite`, `noFence`,
`noWalk`, `blindSettle`, the removal that does not check again, and the store
that trusts an isolated primary after a second. A control that stays green means the test no longer reaches its case.
