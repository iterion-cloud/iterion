# The administration of the LLM gateway

**Read it when** you change who has an access to iterion's LLM gateway
(`pkg/llmgateway/admin`), the providers and models it serves, or anything in iterion
that ends an access: a membership, an account, a team, an organization. The decision
is [ADR-196](../../adr/196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md),
decisions 2, 4 and 11; the service and its ledger are in [llm-gateway.md](llm-gateway.md).

| Where | What it holds |
|---|---|
| `pkg/llmgateway/admin/admin.go` | Opening an access, the life of a key |
| `budgets.go` | What an administrator decides on a budget, and forgetting the gateway |
| `models.go` | The providers, the public models, the exchange rate |
| `certify.go` | A certification, from its request to its record |
| `feed.go` | What iterion is told of the models that are on |
| `view.go`, `catalog_view.go` | What the routes answer and take, for the server and `iterion remote gateway` |
| `usage.go` | Who used what: [llm-gateway-usage.md](llm-gateway-usage.md) |
| `settle.go` | `Ending`, `Settle`, the reconciliation, the purge of an organization |
| `link.go` | The server's connection, and the mark that there is a gateway |
| `pkg/auth/gateway.go` | The writes of iterion that end an access, each between `Ending` and `Settle` |
| `pkg/auth/gateway_right.go` | `GatewayRight`, the one judge, and who gives the role |
| `pkg/server/llm_gateway_routes.go`, `llm_gateway_catalog_routes.go` | The routes: budgets and keys, providers and models |
| `pkg/server/llm_gateway.go` | The reconciliation, every five minutes on one replica |
| `scripts/llm-gateway-roles.js` | The rights of the two MongoDB users |
| `studio/src/components/Gateway/`, `studio/src/api/llmGateway*.ts` | What every page of the studio shows of a budget, a key, a provider and a model |
| `studio/src/views/` | The pages: `gateway/` for the platform, at `/admin/gateway` and, for who has the role alone, `/gateway`; `orgs/OrgGatewayTab.tsx`; `teams/tabs/GatewayTab.tsx`; `account/GatewayPanel.tsx`; `admin/users/GatewayRole.tsx` gives the role |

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
- **The default quota of a team is copied, never followed.** `OpenMember` gives a
  member's holder the team's `MemberLimits` and `MemberQuotas` when it opens it, and the
  ledger judges the member's own from then on: one write still decides each budget. An
  unopened member's view says them, and `Decide` starts from them for whoever decides
  first: a client may not know all of them.
- **A request without `quotas` keeps those there are.** An older CLI or an open tab
  replaces the limits without knowing them; an empty object removes them. A field
  added to what a request replaces needs the same.
- **One time zone per database.** `KeepZone` runs before `ledger.New`, in every
  process.
- **What must outlive an election is written with a majority, by who relies on
  it.** The mark and the time zone may be another process's write, read before a
  majority had it. `Install` and `KeepZone` write in their turn.
- **An edit names the revision it read; an emergency does not.** `Stop` and
  `StopKey` pass whatever the revision, and raise it: an edit in flight finds a
  conflict instead of erasing them.

## What must stay true of a route

- **`gatewayRight` judges, and `gatewayWrite` writes.** A handler finds its budget
  through a `gatewayFinder`, which asks the first and reads the organization of a
  team or a key from its own record, never from the request. `gatewayWrite` asks the
  right again right before the write, with the second factor the gesture owes, and
  audits it.
  `TestTheGatewayIsAdministeredByWhoDecidesAtEachLevel` tries every route with
  every role, from a session and with a bound token, and fails on a route it does
  not know.
- **`mfa.ManageGateway` is what `Manage` takes, or the gateway's role.** Exercised
  over the whole platform (`gatewayAuthority`), the action is the platform's:
  scope, category and second factor.
- **The role over an organization is a field of `OrgMembership` that only
  `SetOrgGatewayAdmin` writes.** An upsert keeps the one the row has, whatever its
  writer passes: a change of role neither gives nor takes it.
- **Whoever has the role is a privileged account.** `canAutoLink` never lets the
  identity provider of another organization sign in as them.
- **Views and audit rows are written field by field** (`view.go`). A record holds
  the digests of a key.
- **`Decide` is for whom iterion has.** It reads the holder, then iterion, then
  writes at the revision the administrator saw: the same three steps as any lift,
  since settings lift `unset`. A pause asks nothing of a holder that exists.
- **What opens the whole gateway writes the mark after it**, `Retire` looks again
  once it removed the mark: `TestARemovalNeverForgetsAnOpenGateway` plays them
  within each other. That write outlives the request (`remember`), and a process
  that died before it makes it when it connects again.
- **A write whose end nobody knows is audited too** (`unclear`): the gateway's
  database is not the one of the audit.

## What must stay true of a model

- **What a certification covers does not change under a model that is on**
  (`ErrModelOn`). `Target.Digest` says what it covers. The gateway compares it on
  every call, so a change that got through would stop the model, not the budgets.
- **A model that is on has its entry in the price feed `llm-gateway`**, the first of
  the platform's. `SwitchModel` declares, writes the model, then declares again.
  `declare` reads the feeds, *then* the models, and writes at the revision it read:
  whoever read older models loses. The reconciliation puts back what an edit of the
  platform's feeds took away.
- **A free price is declared as a millionth of a dollar.** A feed reads zero as a
  price nobody knows, and iterion refuses a cap on what it cannot count.
- **A certification runs on the server that took the request, under a lease**, and
  nothing starts it again: it costs money. Its calls stop before the lease can be
  another server's. What it proved is written if the model still has the same
  digest, whatever else changed.
- **A certification that measured an overrun takes back the one before**
  (`proxy.ErrOverBound`, `disprove`), even on a model that is on; one that failed to
  measure does not. `CertifiedAt` stays: it says that the name served, which is what
  refuses to make it smaller.
- **A provider's key is bound to its address** by its seal, and no view, audit row or
  error holds it. `proxy.Transport` never dials the link, whatever name leads there: a
  cloud serves its metadata on it.
- **`Unsuspend` names the overrun its administrator saw**: another that came since
  stays.

## What must stay true of a key

- **A creation that is repeated gives no secret.** The first was shown once and is
  kept nowhere, so the answer is `ErrExists`, with the key when the same person
  asks for the same owner, and a rotation gives another secret. Each attempt draws its own key id, hence its own holder: two
  requests never write the limits of one key.
- **A key learns nothing of the models it may not use.** A refusal that says which
  exist, or what they take, goes through `aboutModels`: a closed access, one
  nobody opened and a model that is not allowed answer the same whether the
  model exists or not.

## What must stay true of a page

- **What is on the screen is what a write carries.** A form keeps the revision it
  opened with. When the page reads another, the form shows it and asks before it
  saves over it. Every write reads the gateway again, refused ones included.
- **A lost answer is never a failure.** `gatewayFailure` says that it may have been
  done. A creation keeps its `request` until the server says that it made a key.
- **A secret lives in the state of its dialog**, which only its button closes: no
  query cache, no address, no storage, and not the example to copy either.
- **An empty list of models allows them all.** `readLimits` refuses a choice of none.
- **What costs money or stops runs asks first**, with the amount or the effect: a
  certification, a model or a provider that is turned off, a suspension that is
  lifted, a key that is revoked, a previous secret that is stopped before its time. A
  pause does not: one click undoes it.
- **A search and an order are over the whole list.** `useEveryPage` reads it to its end,
  and `FindList` draws fifty rows at once. A row with a form open on it stays: a key that
  ends meanwhile is still shown.
- **A page exists where `llm_gateway_enabled` says so**, and the address it shows is
  `ITERION_LLM_GATEWAY_ADMIN_PUBLIC_URL`.

## Prove a change

| What | How |
|---|---|
| The administration, in memory | `go test ./pkg/llmgateway/admin/` |
| A departure in a transaction of iterion, on two databases | the same, with `ITERION_TEST_MONGO_URI`; CI's `mongo-conformance` job runs it |
| Who decides where, the views, the audit | `go test -run 'Gateway' ./pkg/server/` |
| The pages | `pnpm exec vitest run Gateway` in `studio/`, and `e2e/auth/gateway.spec.ts` in a browser (`task test:e2e:auth`) |
| Every end is told, alone, in a transaction and in one that fails | `go test -run Gateway ./pkg/auth/` |
| Each MongoDB user has the rights it needs, and no other | `task test:mongo:roles:llm-gateway`; needs docker, no CI job runs it. A new collection or operation goes in `scripts/llm-gateway-roles.js` |
