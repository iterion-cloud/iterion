# ADR-196 — The LLM gateway reserves the most a call can cost before it leaves

- **Status**: Accepted — the operator approved the design on 2026-12-29, and the same day added the separation of organizations, the `gateway_admin` role and autoscaling. Built: S1, the ledger ([`pkg/llmgateway/ledger`](../../pkg/llmgateway/ledger/ledger.go)), S2, the service ([`cmd/iterion-llm-gateway`](../../cmd/iterion-llm-gateway/main.go)), and S3, its administration ([`pkg/llmgateway/admin`](../../pkg/llmgateway/admin/admin.go)).
- **Date**: 2026-12-29
- **Deciders**: jo (the need, the constraints, the approval), Claude (the design), codex gpt-6-astra (the interface), codex gpt-6-sol (the adversarial reviews of the plan and of this record)
- **Amended by**: [ADR-198](198-the-llm-gateway-searches-the-web-and-bounds-how-many-calls-are-made.md)
- **Relates to**: [ADR-078](078-config-editor-role-sso-team-scoped-access.md) (a role outside the ladder) · [ADR-131](131-tenant-gateway-credential.md) (the tenant gateway key) · [ADR-139](139-language-stays-go-sidecars-for-the-rest.md) (iterion stays Go) · [ADR-155](155-reserved-capacity-is-a-durable-allocation.md) and [ADR-167](167-a-shared-gateway-bounds-its-alive-runs-through-the-run-admission-ledger.md) (reserved capacity, run admission) · [ADR-163](163-the-gateway-price-feed-syncs-into-the-database-and-rides-the-ipc.md) and [ADR-166](166-model-capabilities-ride-the-price-feed.md) (the price feed) · [ADR-175](175-the-org-is-the-envelope-of-budget-and-capacity.md) (the org's caps)
- **Serves**: [#4820](https://github.com/iterion-cloud/iterion/issues/4820)

iterion gets its own LLM gateway: a small Go service that issues keys, holds
budgets and forwards OpenAI-compatible calls to the providers an operator
connects.

## Context

An operator who buys open-weight inference directly from a cloud provider
needs four things the provider does not give:

- **A key per team, per member and per bot, in any number.** Scaleway caps an
  organization at 100 API keys and 100 applications by default.
- **One budget that stops spend before it happens**, across every team and
  every provider.
- **Quotas per key, per member, per team and per organization**, over a day, a
  week, a month or the life of the key.
- **Usage measured per key**, in the currency of the invoice.

iterion does not give them either. A tenant can hold its own gateway key
([ADR-131](131-tenant-gateway-credential.md)), but iterion's cost caps read
spend that is already reported: they deny the next launch and let the runs in
flight finish. They also see only the calls iterion makes, not those of a
member's editor or script.

The operator set two more conditions: the tool is open source without a
commercial edition holding back what is needed, and it stays simple to use.

## Options considered

- **Provider keys, no gateway.** No service to run. Ruled out by the key count
  and by the missing global stop.
- **An open-core gateway** (LiteLLM, Bifrost, Portkey, LLM Gateway;
  agentgateway for its budgets in currency). Ruled out by the operator's
  licence condition.
- **Otari** (Apache-2.0). The one existing tool that meets the conditions. It
  is a large Python code base with its own accounts, database and console, next
  to those iterion already has. It is the fallback if this service proves
  harder than expected.
- **Kaeso** (MIT), **OpenGateLLM** (MIT), **Agent Router** (Apache-2.0). Ruled
  out in turn by three extra databases for a young project, by the absence of a
  budget in currency, and by quotas in tokens charged after the call with no
  key management.
- **A service in this repository, in Go.** Sealing, the MongoDB twins, the
  guarded dialer, the roles, the audit log and the studio exist. **Chosen.**
  Rust was considered: the provider's latency dominates a call, and every piece
  above would be written again, against ADR-139.

## Decision

1. **A separate process.** `cmd/iterion-llm-gateway`, its own image without a
   shell, two replicas or more. A test holds the list of the packages of this
   repository it links: neither `pkg/server` nor `pkg/runtime`, and none that
   imports `os/exec` (the MongoDB driver does, for a feature the gateway does not
   use). It serves
   `POST /v1/chat/completions`, `GET /v1/models`, `GET /v1/usage` (a key reads
   its own usage) and `/healthz`, with `/metrics` on an internal port. It has
   no administration route.

2. **No second account system.** A key belongs to a team, and optionally to one
   of its members or bots. Administration goes through the iterion server, with
   its accounts, roles, audit log and second factor. The gateway knows only
   keys: nobody signs in to it, so iterion does not become an identity provider.

   Rights follow the roles iterion already has. The super-admin administers every
   organization. The admins of an organization administer theirs and no other. The
   admins of a team manage its keys. One role is added for someone who holds none
   of these: `gateway_admin`, over the whole platform or over one organization.
   Only the super-admin grants or withdraws it. Like `config_editor` (ADR-078) it
   is outside the role ladder and gives no other right in iterion. Over the
   platform, it is a field of the account, which owes the second factor a
   super-admin owes. Over an organization, it is a field of the membership, which
   owes what an admin of the organization owes: it ends with it, and a member who
   returns has to be given it again.

   One function judges every request, on what iterion says at that moment. It is
   asked again right before the gateway's database is written. That is another
   database than iterion's, so a request admitted in the very instant its author
   loses the right can still be made; the audit log has it. What belongs to another
   organization or team answers 404.

   A member issues keys of their own only if their team lets its members, which it
   does not by default. A key can outlive the session that issues it. Receiving a
   new bearer, on creation or rotation, therefore takes a session.

   **An agent may administer bot keys without receiving a bearer.** Only a new,
   dedicated team token explicitly issued for gateway provisioning can perform
   this operation without a session. Existing personal access tokens gain no
   rights. The server checks both team and gateway administration at use time.
   Team pins, second-factor policy and audit still apply. The server chooses its
   configured gateway, never a caller's URL, and restricts the credential to one
   catalog bot and one repository. The key permits one model. Only the two record
   IDs leave the server. No local file or per-operation approval is needed.
   This is a durable spending decision under the team's budgets, not a way to
   export a key, issue a personal key or grant a gateway-only administrator
   vault access. Revoking the agent token stops new provisions, not existing bots.

   A team may also set the limits that a new member starts with. They are copied when
   the member's budget opens, at their first key, so that one write still judges each
   budget: a later change moves nobody, and what an administrator decided for a member
   before stays.

   Removing a member, disabling an account, or suspending or deleting a team or an
   organization takes three steps. A stop of its own closes their holder in the
   gateway's database; iterion writes the change; the holder is then *settled*:
   iterion is read again, and the stop is replaced by the one its answer asks for,
   or lifted if the change was not made. Every call asks its holders, so one write
   stops all the keys, and a key issued at the same moment with them. An end with
   several holders closes them all before the first change: an account in each of
   its teams, a member in each team of the organization they leave. If a holder
   cannot be closed, by a majority even in decision 6's degraded mode, the removal
   fails, says so, and changes nothing.

   Settling answers an administrator who opens the access again while the member
   leaves. An opening reads the holder, then iterion, then writes at the revision
   it read: whoever still saw the member there finds a conflict, or is closed
   after. A member who returns stays closed until an administrator opens the
   access. A team, an organization or an account that is active again is opened by
   that act, and a holder that never had an access gets none from it.

   Two ends of one access at the same time have a stop each, so the first to settle
   does not open what the other is closing. A process that dies between the steps
   leaves its stop: the access is closed, whatever iterion holds. A periodic reconciliation, on one replica,
   settles every holder. It closes what any path left open, lifts only what
   iterion's own state had put, and removes the holders of a team or an
   organization that is no more.

   Three ends do not wait for the gateway: the erasure of an account, which is a
   legal duty, taking back a grant that was just made, and the rest of a removal
   that has begun. They close what they can at once, go on, and the reconciliation
   does the rest. An organization that is purged leaves the gateway first, while
   its teams can still be named.

   iterion remembers in its own database that a gateway was connected. From then
   on, a server that does not know the gateway's address, or cannot reach it,
   refuses these removals instead of leaving keys behind. Before, nothing changes
   in iterion. A super-admin can make it forget the gateway, once the whole
   gateway is paused; an opening writes the mark again, so no interleaving of the
   two leaves a gateway that lets calls leave and that iterion does not know. When
   the gateway's database is lost, their word replaces the check.

3. **One document per holder carries limits and amounts together.** The holders
   are `global`, an organization, a team, a member within a team, and a key. A
   member's key has those five; a key owned by the team or by a bot has four. As
   in ADR-175, a limit is a ceiling and promises nothing: the limits of an
   organization's teams may add up to more than its own. The document holds
   the limits, the pause, the allowed models, the amounts per window and the
   holds in flight. One conditional update judges all of it and records the
   hold, so a lowered limit or a pause cannot race an admission. A lowered limit
   refuses new calls and leaves started ones alone. A key's holders are asked in
   parallel, and the call leaves only if all of them hold it. A multi-document
   transaction was measured and rejected ([Measurements](#measurements)).

4. **A hold is an upper bound the target enforces, not an estimate.** A
   provider refuses a call whose input and output together exceed the model's
   window. So:
   - input holds one token per byte of the messages, the tools, the tool choice
     and the output format, plus an allowance declared for the target (what its
     template and its server add), plus what a template can add by
     writing the request again in its own way: spaces around the brackets and
     commas of a schema, a number such as `1e15` written in full, characters that
     normalize into several, the name of a function beside each result. It never
     holds more than the window; a call with an image holds the whole window, and
     is refused on a target that bills images outside it;
   - output holds the cap the gateway writes in the field the target reads
     (`max_tokens` or `max_completion_tokens`), reasoning included; `n` above 1
     is refused. Without a cap from the client it is the model's largest output;
     a cap above that is refused, never reduced in silence.

   The two parties must also read the same request. The gateway refuses a key that
   appears twice, at any depth, and every field it does not know: some multiply
   the bill (`best_of`), and some servers guess what a part of a message is when
   its type is missing.

   A target serves only once every meter its provider bills has a price, and
   after a certification that sends it hostile inputs, a capped call at each
   effort and one call past its window, and compares the reported usage with the
   hold. Each hostile text goes in two sizes: what the second uses more must stay
   within what is held more, since a fixed allowance would hide a tokenizer that
   takes some characters apart. It goes in each place where a client writes a
   text, since a template may write each in its own way; the gateway takes only
   names and ids that no template escapes. The smallest shapes the gateway takes
   go too, alone, repeated and all together: the bytes of a larger probe would
   hide what a server adds of its own. No certification tries every combination
   of a place, a form and a character: a server that singles out one it did not
   try can pass a budget once, by what that call used above its hold. The budget
   guarantee is as good as that certification and those prices: a tariff the
   provider raises without the administrator following is outside it. Usage
   above a hold, or above the bound in tokens, is settled as reported, raises an
   alert and takes the target out
   of service. The attempt freezes the target, its prices, the exchange rate and
   whether failed calls are billed; settlement uses those.

5. **Closed when in doubt.** An unreachable ledger answers 503 and no call
   leaves. A model without a price is not served; free is a price of zero that
   an administrator writes. This is the rule #3245 already records for a
   guaranteed monetary cap.

6. **Holds are acknowledged by a majority, and a lost secondary does not stop
   the service.** A primary-secondary-arbiter set has no write majority without
   its secondary.
   When it is lost, the gateway answers 503 for 15 to 25 seconds: an isolated
   primary has stepped down by then (MongoDB's default election timeout is 10
   seconds). If the primary still answers, the gateway continues at `w: 1`, raises
   an alert, and returns to the majority as soon as the secondary does. The delay must stay
   above the set's own election timeout. In this mode an election before the
   secondary has caught up, because the primary died or was cut off in its turn,
   rolls back the amounts written since, and that much can be spent again: the
   operator accepts this double failure. A `strict` setting refuses every call
   instead.

7. **A budget refusal is a 402** with `type: budget_exceeded`, the limits that
   block, the amount required, the amount available and the reset date. claw
   reads it as a spend ceiling: a declared fallback route is tried, otherwise
   the run parks and is probed hourly. A 429 `insufficient_quota` would be
   retried. A direct provider key left in a team's routing bypasses the global
   budget, so the migration ends by removing those keys.

8. **No content is kept.** Prompts and answers go to the selected provider and
   back to the caller, and reach no log, record or metric. Provider errors are
   rewritten into safe codes and messages, since a provider can quote the
   request. A context overflow carries `context_length_exceeded` in the error's
   `message`, on an HTTP error as in a stream: claw compacts on the text of the
   error, not on its code field.

9. **Separated storage.** The service has its own database and its own sealing
   key ring. Its MongoDB user reads configuration and keys, and writes only
   holders, call records and suspensions: it can take a target out of service,
   and only the administration puts it back. The index that keeps two keys from
   sharing a secret is created by the administration too, which has a user of its
   own ([`scripts/llm-gateway-roles.js`](../../scripts/llm-gateway-roles.js)
   holds the rights of both). The gateway writes a
   suspension of no target when it starts, and does not start if it may not: a
   missing right would otherwise show on the day a target overruns. It cannot read any other iterion data. A
   compromised gateway holds the provider key, so no internal quota stops it:
   the second line is a budget set at the provider, on a dedicated project.

   The database remembers the time zone its days are cut in. A process
   configured with another one does not start: it would open a second window
   beside the one that holds what was spent.

10. **Accounting is in euros before tax**, in integer micro-euros, at the price
    of the target actually called. Every amount, held or settled, is rounded up.
    A price published in dollars is converted at a rate that is written, dated
    and shown.

11. **iterion learns each public model.** iterion resolves price, window and
    efforts by exact id. Turning a model on therefore first writes its entry in a
    `declared` price feed of the platform, which is the gateway's own and comes
    first. That entry answers whole, so it states all that the gateway knows: window,
    output cap, efforts, images, and the input, cached input and output prices in
    dollars, at the rate of decision 10, rounded up. A free price is stated as a
    millionth of a dollar per million tokens: a feed reads zero as a price nobody
    knows. A model with several targets declares the
    smallest window and output cap, the common efforts and capabilities, and the
    highest of each price. The reconciliation writes the feed again when somebody
    edited it. An organization or a team that declares the same name in a feed of its
    own keeps its word, which changes no budget of the gateway.

    A model is created off, and is turned on once its provider is, its three prices
    and the rate are known, and its certification passed. While it is on, only its
    prices change. A run keeps the entry it was launched with, so a
    public name does not lose capability: a change that shrinks its window, its
    output cap, its efforts or its capabilities asks for a new name, unless the
    administrator forces it.

    A certification runs in the iterion server, since the gateway may not write the
    catalogue. The server therefore has the gateway's sealing keys, which it also
    seals a provider's key with. What a certification may cost is computed first,
    and the request carries the most that is allowed. It counts in no budget of the
    gateway. The server that runs it holds a lease; if that server dies, the
    certification is shown as interrupted, and an administrator starts another. One
    that measures a call above its bound takes back what an earlier one proved, and
    the model serves nothing until another passes; one that could not measure, since
    the provider was down or the server left, takes nothing back.

    The gateway is the authority for its budgets.
    iterion's caps keep their own count, and a price change reaches them at the
    run's next launch or resume.

12. **A public HTTPS address.** ADR-131 accepts nothing else for a tenant key,
    and members call from outside the cluster. The ingress must not buffer, and
    its timeouts must exceed the longest call. The gateway bounds how many
    connections and calls it carries; how many one client may open is the
    ingress's to bound.

13. **Replicas follow the load.** Any replica serves any call, since all state is
    in the database. What fills a replica is its open streams, which wait more
    than they compute. The chart offers two ways to scale, one at a time: KEDA on
    the calls running per replica, or, on a cluster without KEDA, a
    HorizontalPodAutoscaler on memory and CPU. There are never fewer than two
    replicas. One that is removed takes no new call and stays until its streams
    end, up to the longest call. One that is full answers 503 with `Retry-After`
    before it writes anything, and counts it.

    More replicas carry more streams, not more new calls per second: that limit
    belongs to the database. A call with five holders costs it 13 writes, two of
    them on the global holder. So each process sends a bounded number of
    operations at once, and an operation that waits for its turn is not taken for
    a database that does not answer
    ([Measurements](#measurements)).

14. **An option of the iterion chart**, off by default and deployed with iterion.
    The gateway keeps its own image digest, service account, secrets, network
    policy and database user, and no right on the cluster's API. A release of
    iterion restarts it only when its digest changes. The server and the gateway
    then roll together in no given order, so each accepts what the version before
    it wrote, and a new stored state is activated only once every replica can
    read it.

### The path of a call

Authenticate by the unsalted SHA-384 digest of a 256-bit random secret, read
from the database on each call, so a revocation is immediate. Refuse a body with
a duplicate JSON key: the gateway and the provider could read two different
caps. Resolve the target and compute the bound. Freeze one instant, aligned on
the database clock: the holds and the settlement carry the windows of that
instant. A top-up names the window it applies to, read on the same clock. A
window's amounts are kept for a week after it ends: clock skew between the
members of the replica set can put a call back in the window that just ended,
and its limit must still apply. The write that removes them also raises the
holder's cutoff to the end of the latest window removed, and a hold is refused
on any window that ended at or before the cutoff: a spent window never reopens,
whatever the clocks do. While the database clock and its own differ by more than
a minute, the gateway answers 503 and removes nothing.

One durable record per attempt is the authority. An attempt is one call to one
target; a fallback is a second attempt with its own id. A refusal that a plain
read of the holders already shows ends there, without a record: a blocked key
that insists writes nothing on the documents every call shares.

1. Insert the record, `open`, with the held amount, the holders and the frozen
   terms.
2. Hold on each holder, in one write per holder that adds the hold and its
   amount together, and matches only if the holder has no hold for this attempt.
   The gateway never issues it again. The driver's own retry is deduplicated by
   the server; any other unclear answer abandons the attempt.
3. Move the record from `open` to `sent`. The call leaves only if this
   conditional write wins.
4. Move the record to `closed`, once, with the amount to count. A closed amount
   never changes.
5. On each holder, replace the hold by the closed amount, in one write that
   matches only while the hold is there.

Steps 4 and 5 come before the client reads the end of its answer. An agent sends
its next call at that moment, and a budget that still showed the held amount would
refuse it. The end waits five seconds at most, then the settlement goes on alone.

There is no separate release path: a refused or abandoned attempt closes at
zero. Every replica sweeps, and each write above is conditional, so two sweeps
or a sweep and a slow pod produce one result. The sweep closes a record left
`open` for too long at zero, since that call can no longer leave, and a record
`sent` for longer than the longest call at the held amount. Then it walks the
holds themselves and settles every hold whose record is closed. Only an attempt
whose holds were all acknowledged can leave, so a hold that lands late belongs
to an attempt closed at zero: it lasts one sweep and counts nothing.

The sweep, never an expiry index, removes a closed record after 90 days, and only
once none of its holders has a hold for it. A hold whose record is gone therefore
belongs to an attempt already settled: the sweep drops it at zero and raises an
alert.

A call lasts 30 minutes at most by default. What each outcome closes at:

| Outcome | Amount |
|---|---|
| The provider reports the usage, whatever the status | That usage, at the frozen prices |
| The client leaves during the stream | The same: the gateway reads to the end, within the call's limit |
| A holder refuses, or the provider refuses the call (4xx) without usage | Zero |
| The provider refuses the call with an answer that may hold a usage nobody can read | The held amount, marked estimated |
| The provider fails (5xx) | The held amount, marked estimated, unless the attempt's frozen terms say failed calls are not billed |
| No connection to the provider could be opened | Zero |
| The connection drops after that, or usage is missing | The held amount, marked estimated; no usage is invented in the answer, because claw would compact on it |
| The pod dies, or cannot write before the sweep | The held amount, marked estimated |

An estimate is never corrected in the holders, so it counts too much rather than
too little. Usage learned afterwards is kept beside the record for the
reconciliation with the invoice, and an administrator can grant a top-up.

A fallback to another target happens only before the first byte is returned.

### What belongs to an organization

One gateway and one database serve every organization of the platform, and each
one is separate there. The border is the organization each iterion team already
belongs to. "The platform" below is the super-admin, or a `gateway_admin` of the
whole platform.

| What | Who it belongs to |
|---|---|
| Access | Closed until the platform gives the organization a budget: the ledger refuses a call that names a holder it does not know |
| Budget, pause, allowed models | Each organization has its own, under the global budget. Its teams share it, then their members and keys |
| Keys | A team, hence one organization |
| Usage and call records | An organization sees its own only |
| Administration | An organization's admins, or its `gateway_admin`, set the limits of its teams, members and keys, and pause them. The platform sets the organization's own budget and allowed models |
| Providers, prices, public models | The platform, which chooses the organizations each provider serves |

A key keeps the organization its team had when it was issued. Nothing in iterion
moves a team to another one, but the migration that created the organizations,
which refuses to run once a gateway was connected. Were a team moved all the same,
the reconciliation turns its keys off, and new ones count where it is; what it
spent before stays with the organization it left.

Set aside:

- **A gateway or a database per organization.** It isolates more, but each is one
  more service to run, and no budget would cover them all. An organization that
  must be alone can have a gateway of its own.
- **iterion as an identity provider for a separate console.** Only this gateway
  would use it, and it would put an authorization server on the Internet. The
  question returns when several applications want to sign in with iterion, or when
  someone without an iterion account must use the gateway.
- **Accounts in the gateway.** Someone removed from iterion would keep access
  until somebody thought of the second list.
- **A provider account per organization**, billed to it. Not built, and nothing
  here prevents it: a connection would name the organization it serves.

### What was used

The records of the calls answer "who used what", for 90 days and one call at a time.
The platform, an organization, a team and a member each read the days of theirs: the
calls, their tokens and what they cost, by person, key, model or day.

- **Added up beside the path of a call.** A call writes nothing more, and the budgets
  read nothing of it. Every five minutes, the one replica of iterion that reconciles
  the gateway has its database add the closed records up by day, into one row for each
  key, model and provider, with the organization, the team and the member the call
  counted against then. The index of the sweep finds the records of a day, since a
  closed one is due 90 days after its call.
- **Counted again whole, a day at a time.** It writes the rows of today and of the days
  from three before the last count over what they were. A count that stops, runs twice or
  is late loses nothing: the next one goes on from the last day that ended, or from the
  oldest call that is still under way. A cost learned after the end of a call comes in. A day
  whose records begin to go is never counted again. A report read during a count may have
  some rows of before and some of after: each is true, and the total is always the one of
  its lines.
- **The day of the budget.** A call counts in the day that its own record names, so the
  total of a day is what the budgets counted in it, whatever the time zone and the hour
  that changes.
- **Not the authority.** A limit is judged on the holders alone. The report says when it
  was counted, which part of it is estimated, and what was learned too late.
- **Kept 25 months**, to compare with an invoice that comes late, and by ids only: a
  name is read when the report is, and goes with what it named. A purged organization
  leaves its rows, which the total of the platform needs. An organization that a team left
  still reads what the team spent in it, by ids alone.

The certifications cost money too, in no budget. Each one's cost is kept, and the
platform's report has it beside the total: without it, the comparison with the invoice
would never fall right.

Set aside: a sum kept up to date by each call, which adds a write to the path everybody
waits for and is wrong for good after one that is lost; reading the records at each
question, which costs a second for a hundred thousand of them and forgets after 90 days;
an analytical database, one more service for a few thousand rows a day.

### The interface

The studio gains one **Gateway** entry per role: the platform console (budget,
alerts, organizations, connections), the organization page (what is left, limits
and usage of its teams), the team page (keys, usage, limits per member and per
key) and the account page (what is left, own keys, a ready-to-paste example).
Every budget shows spent, held and available. A refusal names the limit that
blocks. A top-up applies to the current period and leaves the recurring limit
alone. Keys the gateway issues are **Gateway keys**; the existing **API keys**,
which a team supplies to iterion, become **Provider keys**. `iterion remote
gateway` uses the same words.

## Relation to the other ledgers

ADR-155 designed a general capacity ledger, and the operator decided on
2026-11-24 not to build it: run slots stay in `store.CredSlotStore`, which
ADR-167 extends. This record does not reopen that decision. It counts euros per
call in another service, and iterion never reads its holders. An organization's
budget here is not its monthly cost cap of ADR-175 either: that one is in dollars
and judges the next launch, this one is in euros and judges each call. The gateway
does not replace #3254 either: a call that waits consumes the duration of its run, so
bounding concurrent runs stays iterion's work. The gateway has no waiting queue;
a provider's 429 goes back to the caller.

## Witnesses owed

Each guarantee ships with its witness, seen red on the defect it guards.

| Guarantee | Witness |
|---|---|
| Concurrent calls never exceed a limit | Property test on a real MongoDB, with a read-then-write control that does |
| A lowered limit or a pause applies to the next call | Change during a burst |
| A call settles once, and its holders agree | A killed process and a stall between each pair of writes, lost acknowledgements, an election, two sweeps racing slow pods, with every record closed and every holder checked against its own limit; controls without the departure fence, without the walk of the holds and with an unconditional settlement |
| One MongoDB failure loses no amount | The primary-secondary-arbiter bench (`task test:mongo:psa`): secondary stopped, primary stopped, primary isolated |
| No call leaves without a hold | A counting fake provider, with the ledger down |
| The bound holds | The certification of decision 4, run against each target |
| A certification costs what was allowed, and one server runs it | A cost computed before the first call; a lease that lapses, is taken or outlives its server, on a clock of the test |
| iterion counts at the prices the gateway serves | Edits of the platform's feeds undone, two administrators at once, a free price, the entry read as iterion reads it |
| Windows are right | Midnight, month end, both clock changes, a skewed pod clock, a primary whose clock is more than a week ahead, then behind |
| A revoked, expired or orphaned key is refused | Revocation during a burst; every interleaving of a departure, with a death after each of its steps, and an opening; the same departure in a transaction of iterion, given up then made, on a real MongoDB |
| No end of an access forgets the gateway | A list of every write of iterion's identity store: each is heard by the gateway, or says why not |
| A team or an organization never reads, uses or changes what belongs to another | Isolation suite over every administration route |
| An organization's admin or `gateway_admin` reaches no other organization, never raises the budget of their own and never grants the role | The same suite, with each role on every route |
| An overload is not taken for a lost database | Writes that wait for their turn; more callers than the database serves, with 1 to 8 replicas |
| No content or secret leaks | Unique markers in prompt, answer, key and provider error, searched in every output, the answer to the client included |
| claw reacts as described | End to end: 402 parks and resumes, 503 retries, overflow compacts |
| A rollout or a scale-in cuts no stream | Rolling update, then the removal of a replica, during long streams |

## Measurements

Two benches on a throwaway three-node MongoDB 8.0 replica set, majority writes,
200 keys, 10 teams, one shared global holder, on one heavily loaded workstation.
They compare variants; they are not production figures.

**Transaction or conditional updates.** Three holders, holds only:

| Variant | 8 calls in parallel | 64 calls in parallel |
|---|---|---|
| One conditional update per holder | 70/s, p99 78 ms | 280/s, p99 128 ms |
| One transaction | 77/s, p99 131 ms | 117/s, p99 3.4 s |

**The protocol above.** All its writes, with three or four holders, before the
organization became one more, held in parallel with the others; the delay is what
the gateway adds before the call leaves:

| Holds | 8 calls in parallel | 64 calls in parallel |
|---|---|---|
| In sequence | 70/s, p50 51 ms, p99 74 ms | 232/s, p50 115 ms, p99 192 ms |
| In parallel | 69/s, p50 34 ms, p99 54 ms | 276/s, p50 65 ms, p99 143 ms |

A simulation then gave each step a 2% chance of abandoning the attempt and a 2%
chance of stalling it past every timeout, with two concurrent sweeps and a
synthetic bill. With a global limit reached (628 of 697 refusals in sequence,
996 of 1,039 in parallel) and without one, the global count never went over the
limit nor under the bill, and all 261 holders ended equal to their records with
nothing left held. Each control broke: without the departure fence, 14 and 20
holders disagreed with their records; without the walk, holds stayed; with an
unconditional settlement, both, and the count passed the limit.

**Failures of a real set.** The ledger itself, eight callers in a loop, on a
primary-secondary-arbiter set whose members are killed or cut off
(`task test:mongo:psa:llm-gateway`):

| Failure | Calls refused after | Then | Billed | Counted |
|---|---|---|---|---|
| Secondary killed | 2.5 s | primary trusted alone 18 s later; majority back 5 s after the restart | 9,427 | 9,427 |
| Primary killed | 1.1 s | new primary trusted alone 27 s later; majority back 5 s after the restart | 10,698 | 10,698 |
| Secondary killed, then the primary while trusted alone | 2.1 s | the primary, back alone, trusted 37 s after its restart; majority back 3 s after the secondary's | 8,684 | 9,022 |
| Primary cut off together with the gateway, 25 s | under 3 s | never trusted; majority back 12 s after the cut ends | 2,304 | 2,330 |

What is counted above the bill is the held amount of calls whose answer was lost
with the primary. In the last case, a control that trusted the primary after one
second admitted 38 calls, and the election removed the records of all 38.

**A holder with many running calls**, whose document grows by some 115 bytes
each: one hold takes 10 ms with 1,000 of them, 13 ms with 10,000, 29 ms with
50,000 and 69 ms with 90,000. Near 140,000 the document is full, and the calls
of that holder are refused until others end.

**More replicas.** The ledger on a primary-secondary-arbiter set, each replica
with its own client and sweeps, 2,000 calls admitted and settled as fast as they
go, all on the same global holder. The provider's time is not simulated, so the
callers here are calls being admitted, not calls running:

| Callers | Replicas | Calls per second | Delay before the call leaves | Refused as busy, per call |
|---|---|---|---|---|
| 64 | 1 | 111 | p50 0.4 s, p99 0.7 s | 0 |
| 64 | 4 | 121 | p50 0.2 s, p99 3.1 s | 0 |
| 64 | 8 | 143 | p50 0.2 s, p99 1.1 s | 0 |
| 512 | 1 | 103 | p50 0.6 s, p99 1.6 s | 35 |
| 512 | 4 | 188 | p50 1.2 s, p99 1.7 s | 8 |
| 512 | 8 | 145 | p50 2.1 s, p99 4.5 s | 0 |

The figures move from one run to the next with the load of the workstation, but
the ceiling stays between 100 and 190 calls a second whatever the number of
replicas. With calls that last 20 seconds, 100 a second are 2,000 running at
once. Without the bound on operations, 512 callers on four replicas made writes
wait past their time: the ledger took that for a lost majority and refused calls
that the database could have served. Of about
1,100 holds a second on 256 documents, 700 remain on a single one, and sending
them in groups of up to 256 did not go past 1,150: the cost is the write itself.

**The whole service.** Streamed calls of a fifth of a second through one or four
gateways, on the same kind of set and workstation: with 8 calls at once the first
word comes 66 ms later than from the provider (p50), and with 64 on four replicas
157 ms later. The ceiling is the same as the ledger's: 119 calls a second for 64
callers on four replicas, 142 for 512.

Not measured yet: the delay and the ceiling on a production database, which the
pilot must accept.

**A real provider** (2026-12-31, `task test:live:llm-gateway`).
`deepseek-v4.1-flash-1214` at Scaleway, with a window of 256,000 tokens, an output
of 32,000, the efforts low, high and max, no image, and an allowance of 2,000
tokens and 32 for each item. It passed its certification: 534 calls, 0.077 € at
the published prices, in about seven minutes with the run. A claw run then went
through the gateway: 13 calls, 0.034 €, none estimated, none above its hold, and
the team charged with their sum. It passed again with images.

**The whole path, before the same provider** (the same day): the gateway's image,
without rights, and the iterion server, on a MongoDB with the two users of decision
9. From the command line and a session: the budget, the rate, the provider, the
model, its certification (536 calls, 0.067 €, with an allowance of 500 tokens and 16
for each item), a team's key and an iterion run. Then:

- a gateway asked to leave carried its stream to the end, while another took the
  new calls;
- 12 calls at once, for a budget that could hold two: two left, ten were refused;
- a gateway killed in a call: the other one counted its whole hold once it was due;
- the database stopped: 503, and no call left;
- no log and no dump of the databases held the provider's key nor the team's;
- a backup restored: a key revoked since worked again, until it was revoked again
  before the gateway started. The backup guide says what else to do.

The provider's bill has not been compared: the pilot does it.

**What was used**, on one MongoDB 8.0 node that writes to the disk of a loaded
workstation: a million calls over 89 days, of 200 people with 3 keys and 2 models each,
which make 62,000 rows and 35 MB with their indexes.

| What | Time |
|---|---|
| The first count, of every day | 36 s |
| The one of every five minutes, 45,000 calls | 2 to 5 s |
| A month of the platform, by model or by key | 50 to 120 ms |
| Three months of it, by key, day and model: 62,000 lines | 2 to 3 s |
| A month of a team, by key | 9 ms |

## Consequences

- One more service to run, monitor and restore, exposed on the Internet.
- A hold is larger than the final cost, so a small budget admits few concurrent
  large calls. With a 256k-token window, a 32k-token output cap, €0.60 per
  million input tokens and €1.80 output, the largest call holds about €0.21:
  €5 a day admits some twenty of them at once.
- New calls per second are bounded by the database, for all organizations
  together. When the pilot or a later alert shows that bound near, the first
  answer is a faster database, the second a gateway of its own for the largest
  organization.
- A provider outage that answers 5xx consumes budget at the held amounts until
  the connection declares failed calls unbilled. The pilot settles that question
  against the invoice, and checks that a refused call (4xx) is not billed.
- Each call waits for three rounds of writes before it leaves, acknowledged by a
  majority except in decision 6's degraded mode.
- With two failures in a row, amounts counted since the first can be lost.
- Windows follow the machines' clocks. If the database and the gateway jump
  forward together, the next window opens early. Its spend still counts against
  that window when its time comes, and the longer windows still apply. This is
  accepted; the clocks are the infrastructure's to keep.
- MongoDB deduplicates a retried write for the life of its session, 30 minutes by
  default. A hold delayed beyond that, landing after its attempt was settled, is
  settled again by the next sweep and counts the attempt twice. The count is then
  too high, never too low, and this is accepted.
- Restoring an old backup would reopen spent budget, and bring back what was revoked
  or found out since. The restore procedure stops the gateways, restores, does again
  what iterion's journal lists, certifies the models again, lowers the limits by the
  usage read at the provider, then starts the gateways; it is rehearsed before the
  pilot.
- A public model name is an alias iterion prices only because the gateway
  declares it. #3881 covers the same gap for third-party gateways.

Out of the first version: response caching, content filtering, plugins, the
Anthropic and Responses APIs, invoicing, budget shares guaranteed to a member, and
provider accounts per organization. Embeddings are the likely first extension.

## Delivery

| Slice | Content |
|---|---|
| S1 | Attempt records, holders, limits, windows, sweep, degraded mode |
| S2 | The service with one provider, its drain and its load metrics; full claw runs against a scripted provider, then against the real one |
| S3 | Administration API, the `gateway_admin` role, CLI, price-feed declaration, keys of removed members, budgets of deleted organizations |
| S4 | Studio, with the pages of the platform, the organization, the team and the account |
| S5 | Image, the chart's option, ingress and a claw run through its public HTTPS address, autoscaling (KEDA or HorizontalPodAutoscaler), metrics, alerts, rehearsed restore; a one-week pilot on one team, reconciled with the invoice |
| S6 | Several targets per model, ordered fallback |
| S7 | Migration of the teams, removal of direct provider keys |

Nothing changes in production before S5.
