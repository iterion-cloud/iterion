# The LLM gateway

**Read it when** you change iterion's own LLM gateway: `cmd/iterion-llm-gateway`
and `pkg/llmgateway`, or what holds its budgets. The decision is
[ADR-196](../../adr/196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md);
the documents are drawn in
[data-model-llm-gateway.md](../../diagrams/data-model-llm-gateway.md). The
service exists, with one provider per model. Its administration has its core
(`admin`) and no route yet; its studio pages and its place in the chart do not
exist.

| Package | What it holds |
|---|---|
| `ledger` | What each call may cost, then what it did: budgets, windows, sweep |
| `catalog` | Providers, public models, keys, suspensions; read on every call, never cached |
| `proxy` | The path of a call: `request.go` reads it and bounds it, `gateway.go` admits, sends and settles it, `answer.go` carries the answer, `certify.go` proves a target's bound |
| `admin` | Who has an access, and the life of a key; judges no right |
| `cmd/iterion-llm-gateway` | `ITERION_LLM_GATEWAY_*`, two ports, the drain |

## What must stay true of a call

- **The provider reads the request the gateway judged.** A new request field goes
  in the list of `request.go` only once you know what it can add to the bill, and
  under which name each server reads it.
- **The bound grows when a template can.** Anything a chat template may write
  again in more tokens than it has bytes belongs in the bound and in a probe of
  `Certify`. Changing what a certification proves changes `Target.Digest`.
- **Settled before the end.** `CopyStream` and `CopyWhole` call `settle` before
  the client can see the end of its answer. An agent's next call leaves at that
  instant; a budget that still showed the hold would answer 402, and the run would
  park for an hour.
- **No word of a provider goes out.** An error is classified, then written in the
  gateway's words; claw reads some of them (`context_length_exceeded`,
  `image_url is only supported by certain models`), and `answer_test.go` checks
  them against claw's own client.
- **A bound is proved by growth, not by size.** A probe of one size passes on the
  target's allowance; `growths` sends two and compares what each adds. A new
  field that takes a text is one more of its `places`; a name or an id is a
  `label`, whose marks Certify measures. A new shape goes in its smallest form,
  and in `TestCertifySendsEveryShape`.
- **Only what a model reads is held.** `promptFields` lists it. A field outside it
  must not reach the prompt, which `Certify` checks for `stop`; `user` is accepted
  and not sent.
- **Only what was certified is served.** Certify sends every effort a target
  declares, and an image when it takes them; an effort it does not declare is
  refused.
- **A call outlives its client.** Its cost is known only at its end.
- **A call leaves once.** Its request has no `GetBody`: with one, Go sends again a
  call that an HTTP/2 server reset after it read it, and one hold gets two bills.
- **In doubt, what was held is counted.** Only a failure to open a connection, a
  4xx and a failure declared free count zero, and the last two only when their
  answer surely holds no usage. `readRefusal` and `refusal.free` decide it for a
  call and for a certification alike.
- **An account is believed when it is the only one.** Go's decoder keeps the last
  of two fields of the same name, whatever their case. `answerChunk.read` and
  `soleAccount` look at the text, where nothing is lost.

A request without an output cap gets the model's largest one. A server that
refuses input plus cap above its window then refuses a long prompt it would have
taken without a cap: the client sees `context_length_exceeded`, and claw compacts.

## What a caller of the ledger does

`Ledger.Admit` holds the most a call can cost on every holder and returns an
attempt. The caller lists the holders, the global one included: `Global`, `Org`,
`Team`, `Member` when the key has one, `Key`. The call may leave only then, once, within `Options.CallFor`.
`Ledger.Settle` closes the attempt at its cost. A `*Refusal` names each limit
that blocks; `ErrUnavailable` means try again, `ErrBusy` among them when this
process already admits `Options.MaxAdmitting` calls; `ErrClosed` means a sweep counted
the call first. Every replica runs `Ledger.Run` and `Mongo.Run`: without the
second, the database's clock goes stale and the ledger stops admitting calls.

## What must stay true of the ledger

- **The attempt record decides, the holders follow.** Insert open, hold, move to
  sent, close once, settle each hold. A write added between two of these needs
  its place in `testChaos`.
- **An administrator's change needs what a call needs.** A pause or a top-up that
  an isolated primary took would vanish with it, so while the ledger refuses
  calls it refuses these too. A stop that closes an access needs more, a
  majority even in degraded mode: nobody would see it vanish.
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

## What must stay true of the administration

- **An access ends on its holder, not on its keys.** Every call of a member asks
  `member:<team>/<user>`, so one stop there refuses all of their keys, those
  issued a moment later included. A stop this version does not know refuses too.
- **A departure stops twice, around its write in iterion.** What lifts a stop
  reads the holder, then iterion, then writes at the revision it read.
  `TestADepartureWinsOverEveryOpening` plays every interleaving, and its control
  shows the access that one stop leaves open.
- **A stop creates a holder, and never opens one.** Its `unset` goes with settings
  only. Without it, an organization without a budget that is suspended, then
  active again, would have one without a limit.
- **An edit names the revision it read; an emergency does not.** `Stop` and
  `StopKey` pass whatever the revision, and raise it: an edit in flight finds a
  conflict instead of erasing them.
- **A creation that is repeated gives no secret.** The first was shown once and is
  kept nowhere, so the answer is `ErrExists`, with the key when the same person
  asks for the same owner, and a rotation gives another secret. Each attempt draws its own key id, hence its own holder: two
  requests never write the limits of one key.
- **A key learns nothing of the models it may not use.** A refusal that says which
  exist, or what they take, goes through `aboutModels`: a closed access, one
  nobody opened and a model that is not allowed answer the same whether the
  model exists or not.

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
| The ledger's protocol, in memory | `go test ./pkg/llmgateway/ledger/` |
| The same suite on MongoDB | with `ITERION_TEST_MONGO_URI`, a replica set; CI's `mongo-conformance` job runs it |
| The path of a call, in memory, against `internal/fakeprovider` | `go test ./pkg/llmgateway/proxy/` |
| The program on MongoDB, drain included | `go test ./cmd/iterion-llm-gateway/`, with `ITERION_TEST_MONGO_URI` |
| What the gateway adds to a call, with 1 and 4 replicas | `go test -run '^$' -bench Gateway -benchtime 1000x ./cmd/iterion-llm-gateway`, with the same variable |
| Real claw runs behind it | `go test -run "^TestGateway" ./e2e/` |
| A real provider: its target certified, then a claw run | `task test:live:llm-gateway`; it costs a few cents, and its key stays in a file |
| The ledger's calls per second with 1, 4 and 8 replicas | `go test -run '^$' -bench MongoReplicas -benchtime 2000x ./pkg/llmgateway/ledger`, with the same variable |
| Secondary lost, primary killed, primary restarted while trusted alone, primary isolated | `task test:mongo:psa:llm-gateway`; needs docker, no CI job runs it |

Each guard has a control that breaks without it: `readThenWrite`, `noFence`,
`noWalk`, `blindSettle`, the removal that does not check again, and the store
that trusts an isolated primary after a second. A control that stays green means the test no longer reaches its case.
