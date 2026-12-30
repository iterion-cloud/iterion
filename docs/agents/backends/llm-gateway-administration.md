# The administration of the LLM gateway

**Read it when** you change who has an access to iterion's LLM gateway
(`pkg/llmgateway/admin`), or anything in iterion that ends one: a membership, an
account, a team, an organization. The decision is
[ADR-196](../../adr/196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md),
decision 2; the service and its ledger are in [llm-gateway.md](llm-gateway.md).

| Where | What it holds |
|---|---|
| `pkg/llmgateway/admin/admin.go` | Opening an access, the life of a key |
| `settle.go` | `Ending`, `Settle`, the reconciliation, the purge of an organization |
| `link.go` | The server's connection, and the mark that there is a gateway |
| `pkg/auth/gateway.go` | The writes of iterion that end an access, each between `Ending` and `Settle` |
| `pkg/server/llm_gateway.go` | The reconciliation, every five minutes on one replica |
| `scripts/llm-gateway-roles.js` | The rights of the two MongoDB users |

## What must stay true of an end

- **An access ends on its holder, not on its keys.** Every call of a member asks
  `member:<team>/<user>`, so one stop there refuses all of their keys, those
  issued a moment later included. A stop this version does not know refuses too.
- **A departure is `Ending`, iterion's write, `Settle`.** Each has a stop of its
  own, `ending-<id>`, that its `Settle` alone lifts, or the reconciliation after two
  minutes: two ends at once would otherwise open each other's. `Settle` never trusts
  what its caller meant: it reads the holder, then iterion, and writes what iterion
  says, at the revision it read: stops too, or it would undo an administrator who
  just opened the access again. Any other lift has the same three steps. `Settle`
  writes the stop of an end again even when it is there: that new revision refuses
  whoever read iterion before the end.
  `TestADepartureWinsOverEveryOpening` plays every interleaving, a death included,
  and its control shows the access that a departure without `Settle` leaves open.
- **Every holder first, then the first write.** An end that takes several
  memberships runs in `Service.EndOrgMember` or `EndTeam`: one at a time, a refusal
  would leave it half made, and a large team would outlast its transaction. What
  they closed travels in the context; a grant that came meanwhile is not in it, and
  its removal is an end of its own.
- **What has begun is finished.** A write that undoes or completes another runs
  under `auth.WithoutGateway`: refused, it would leave the access open in iterion
  too.
- **Only what iterion's state puts is lifted by it.** `account` and `inactive` go
  when iterion says so; `removed` goes with `ReopenMember`, since a
  member who returns has not asked for an access.
- **A new way to end an access goes through `grantGuard`.** A new write of
  `identity.Store` fails `TestEveryWriteOfTheStoreIsJudgedForTheGateway` until it
  says what the gateway hears. A store opened beside `auth.Service` fails
  `TestWhatEndsAnAccessGoesThroughTheGuardedStore`.
- **`Settle` waits for the end of the transaction, whatever it was.** It is a
  `credentialtx.Finally`, not an `AfterCommit`: an aborted one leaves a stop to
  lift. `Ending` reads iterion inside the transaction and writes the gateway
  outside, under another client.
- **A gateway that was connected once is never forgotten.** `Link` writes the mark
  (`platform_settings`, `llm_gateway`) before anybody can use it. With the mark and
  no connection, an end fails with 503 `llm_gateway_unavailable`. An erasure does
  not (`gatewayTried`).
- **A stop creates a holder, and never opens one.** Its `unset` goes with settings
  only. Without it, an organization without a budget that is suspended, then
  active again, would have one without a limit.
- **One time zone per database.** `KeepZone` runs before `ledger.New`, in every
  process.
- **What must outlive an election is written with a majority, by who relies on
  it.** The mark and the time zone may be another process's write, read before a
  majority had it. `Install` and `KeepZone` write in their turn.
- **An edit names the revision it read; an emergency does not.** `Stop` and
  `StopKey` pass whatever the revision, and raise it: an edit in flight finds a
  conflict instead of erasing them.

## What must stay true of a key

- **A creation that is repeated gives no secret.** The first was shown once and is
  kept nowhere, so the answer is `ErrExists`, with the key when the same person
  asks for the same owner, and a rotation gives another secret. Each attempt draws its own key id, hence its own holder: two
  requests never write the limits of one key.
- **A key learns nothing of the models it may not use.** A refusal that says which
  exist, or what they take, goes through `aboutModels`: a closed access, one
  nobody opened and a model that is not allowed answer the same whether the
  model exists or not.

## Prove a change

| What | How |
|---|---|
| The administration, in memory | `go test ./pkg/llmgateway/admin/` |
| A departure in a transaction of iterion, on two databases | the same, with `ITERION_TEST_MONGO_URI`; CI's `mongo-conformance` job runs it |
| Every end is told, alone, in a transaction and in one that fails | `go test -run Gateway ./pkg/auth/` |
| Each MongoDB user has the rights it needs, and no other | `task test:mongo:roles:llm-gateway`; needs docker, no CI job runs it. A new collection or operation goes in `scripts/llm-gateway-roles.js` |
