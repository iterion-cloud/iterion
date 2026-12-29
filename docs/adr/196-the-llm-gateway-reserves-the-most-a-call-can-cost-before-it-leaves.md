# ADR-196 — The LLM gateway reserves the most a call can cost before it leaves

- **Status**: Accepted — the operator approved the design on 2026-12-29; nothing is built.
- **Date**: 2026-12-29
- **Deciders**: jo (the need, the constraints, the approval), Claude (the design), codex gpt-6-astra (the interface), codex gpt-6-sol (the adversarial reviews of the plan and of this record)
- **Relates to**: [ADR-131](131-tenant-gateway-credential.md) (the tenant gateway key) · [ADR-139](139-language-stays-go-sidecars-for-the-rest.md) (iterion stays Go) · [ADR-155](155-reserved-capacity-is-a-durable-allocation.md) and [ADR-167](167-a-shared-gateway-bounds-its-alive-runs-through-the-run-admission-ledger.md) (reserved capacity, run admission) · [ADR-163](163-the-gateway-price-feed-syncs-into-the-database-and-rides-the-ipc.md) and [ADR-166](166-model-capabilities-ride-the-price-feed.md) (the price feed) · [ADR-175](175-the-org-is-the-envelope-of-budget-and-capacity.md) (the org's caps)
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
- **Quotas per key, per member and per team**, over a day, a week, a month or
  the life of the key.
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
   shell, two replicas or more. It imports neither `pkg/server`, `pkg/runtime`
   nor `os/exec`; a test on its import graph holds that. It serves
   `POST /v1/chat/completions`, `GET /v1/models`, `GET /v1/usage` (a key reads
   its own usage) and `/healthz`, with `/metrics` on an internal port. It has
   no administration route.

2. **No second account system.** A key belongs to a team, and optionally to one
   of its members or bots. Administration goes through the iterion server, with
   its roles, audit log and second factor. Removing a member, or suspending or
   deleting a team, first disables the keys in the gateway's database, then
   writes the change; if the keys cannot be disabled, the removal fails and says
   so. A crash between the two writes leaves a member whose keys are disabled:
   repeating the removal completes it, and nothing re-enables a key without an
   administrator. A periodic reconciliation covers any path that skips this
   order.

3. **One document per holder carries limits and amounts together.** The holders
   are `global`, a team, a member within a team, and a key. A member's key has
   those four; a key owned by the team or by a bot has three. The document holds
   the limits, the pause, the allowed models, the amounts per window and the
   holds in flight. One conditional update judges all of it and records the
   hold, so a lowered limit or a pause cannot race an admission. A lowered limit
   refuses new calls and leaves started ones alone. A key's holders are asked in
   parallel, and the call leaves only if all of them hold it. A multi-document
   transaction was measured and rejected ([Measurements](#measurements)).

4. **A hold is an upper bound the target enforces, not an estimate.** A
   provider refuses a call whose input and output together exceed the model's
   window. So:
   - input holds one token per received byte plus an allowance declared for the
     target (chat template, tools, output schema), and never more than the
     window; a call with an image holds the whole window, and is refused on a
     target that bills images outside it;
   - output holds the cap the gateway writes in the field the target reads
     (`max_tokens` or `max_completion_tokens`), reasoning included; `n` above 1
     is refused.

   A target serves only once every meter its provider bills has a price, and
   after a certification that sends it hostile inputs and a capped call at its
   highest effort, and compares the reported usage with the hold. The budget
   guarantee is as good as that certification and those prices: a tariff the
   provider raises without the administrator following is outside it. Usage
   above a hold is settled as reported, raises an alert and takes the target out
   of service. The attempt freezes the target, its prices, the exchange rate and
   whether failed calls are billed; settlement uses those.

5. **Closed when in doubt.** An unreachable ledger answers 503 and no call
   leaves. A model without a price is not served; free is a price of zero that
   an administrator writes. This is the rule #3245 already records for a
   guaranteed monetary cap.

6. **Holds are acknowledged by a majority, and a lost secondary does not stop
   the service.** A primary-secondary-arbiter set has no write majority without
   its secondary.
   For the first 15 seconds the gateway answers 503: an isolated primary has
   stepped down by then (MongoDB's default election timeout is 10 seconds). If
   the primary still answers, the gateway continues at `w: 1`, raises an alert,
   and returns to the majority as soon as the secondary does. The delay must stay
   above the set's own election timeout. In this mode an election before the
   secondary has caught up rolls back the amounts written since, and that much
   can be spent again: the operator accepts this double failure. A `strict`
   setting refuses every call instead.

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
   holders and call records. It cannot read any other iterion data. A
   compromised gateway holds the provider key, so no internal quota stops it:
   the second line is a budget set at the provider, on a dedicated project.

10. **Accounting is in euros before tax**, in integer micro-euros, at the price
    of the target actually called. Every amount, held or settled, is rounded up.
    A price published in dollars is converted at a rate that is written, dated
    and shown.

11. **iterion learns each public model.** iterion resolves price, window and
    efforts by exact id. Saving a model therefore also writes its entry in the
    platform's `declared` price feed. That entry answers whole, so it states
    everything: window, output cap, efforts, capabilities, and the input, cached
    input and output prices in dollars. A model with several targets declares the
    smallest window and output cap, the common efforts and capabilities, and the
    highest of each price. A run keeps the entry it was launched with, so a
    public name does not lose capability: a change that shrinks its window, its
    output cap, its efforts or its capabilities asks for a new name, unless the
    administrator forces it. The gateway is the authority for its budgets.
    iterion's caps keep their own count, and a price change reaches them at the
    run's next launch or resume.

12. **A public HTTPS address.** ADR-131 accepts nothing else for a tenant key,
    and members call from outside the cluster. The ingress must not buffer, and
    its timeouts must exceed the longest call.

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
target; a fallback is a second attempt with its own id.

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
| The provider fails (5xx) | The held amount, marked estimated, unless the attempt's frozen terms say failed calls are not billed |
| The connection drops after sending, or usage is missing | The held amount, marked estimated; no usage is invented in the answer, because claw would compact on it |
| The pod dies, or cannot write before the sweep | The held amount, marked estimated |

An estimate is never corrected in the holders, so it counts too much rather than
too little. Usage learned afterwards is kept beside the record for the
reconciliation with the invoice, and an administrator can grant a top-up.

A fallback to another target happens only before the first byte is returned.

### The interface

The studio gains one **Gateway** entry per role: the platform console (budget,
alerts, teams, keys, connections), the team page (keys, usage, limits per member
and per key) and the account page (what is left, own keys, a ready-to-paste
example). Every budget shows spent, held and available. A refusal names the
limit that blocks. A top-up applies to the current period and leaves the
recurring limit alone. Keys the gateway issues are **Gateway keys**; the
existing **API keys**, which a team supplies to iterion, become **Provider
keys**. `iterion remote gateway` uses the same words.

## Relation to the other ledgers

ADR-155 designed a general capacity ledger, and the operator decided on
2026-11-24 not to build it: run slots stay in `store.CredSlotStore`, which
ADR-167 extends. This record does not reopen that decision. It counts euros per
call in another service, and iterion never reads its holders. The gateway does
not replace #3254 either: a call that waits consumes the duration of its run, so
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
| Windows are right | Midnight, month end, both clock changes, a skewed pod clock, a primary whose clock is more than a week ahead, then behind |
| A revoked, expired or orphaned key is refused | Revocation during a burst; member removal with a crash between the two writes |
| A team never reads or uses another team's keys | Isolation suite over every administration route |
| No content or secret leaks | Unique markers in prompt, answer, key and provider error, searched in every output, the answer to the client included |
| claw reacts as described | End to end: 402 parks and resumes, 503 retries, overflow compacts |
| A rollout cuts no stream | Rolling update during long streams |

## Measurements

Two benches on a throwaway three-node MongoDB 8.0 replica set, majority writes,
200 keys, 10 teams, one shared global holder, on one heavily loaded workstation.
They compare variants; they are not production figures.

**Transaction or conditional updates.** Three holders, holds only:

| Variant | 8 calls in parallel | 64 calls in parallel |
|---|---|---|
| One conditional update per holder | 70/s, p99 78 ms | 280/s, p99 128 ms |
| One transaction | 77/s, p99 131 ms | 117/s, p99 3.4 s |

**The protocol above.** All its writes, with three or four holders; the delay is
what the gateway adds before the call leaves:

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

Not measured yet: killed processes, lost acknowledgements, elections, decision
6's degraded mode, and the delay on a production database, which the pilot must
accept.

## Consequences

- One more service to run, monitor and restore, exposed on the Internet.
- A hold is larger than the final cost, so a small budget admits few concurrent
  large calls. With a 256k-token window, a 32k-token output cap, €0.60 per
  million input tokens and €1.80 output, the largest call holds about €0.21:
  €5 a day admits some twenty of them at once.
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
- Restoring an old backup would reopen spent budget. The restore procedure
  pauses the gateway, restores, enters the usage read at the provider, then
  resumes; it is rehearsed before the pilot.
- A public model name is an alias iterion prices only because the gateway
  declares it. #3881 covers the same gap for third-party gateways.

Out of the first version: response caching, content filtering, plugins, the
Anthropic and Responses APIs, invoicing, budget shares guaranteed to a member,
and organization quotas. Embeddings are the likely first extension.

## Delivery

| Slice | Content |
|---|---|
| S1 | Attempt records, holders, limits, windows, sweep, degraded mode |
| S2 | The service with one provider; a full claw run in a sandbox, through a public HTTPS address |
| S3 | Administration API, CLI, price-feed declaration, keys of removed members |
| S4 | Studio |
| S5 | Image, chart, ingress, metrics, alerts, rehearsed restore; a one-week pilot on one team, reconciled with the invoice |
| S6 | Several targets per model, ordered fallback |
| S7 | Migration of the teams, removal of direct provider keys |

Nothing changes in production before S5. The gateway deploys first, the server
second, the studio last; a new stored state is activated only once every replica
can read it.
