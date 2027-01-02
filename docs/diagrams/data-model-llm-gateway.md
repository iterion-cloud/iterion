# Data model — the LLM gateway's ledger

Thirteen collections in a database of their own: what the gateway serves and to whom, what each call may cost, then what it did, and what was used by day.

> Drawn from the code of the change that adds the service ([#4820](https://github.com/iterion-cloud/iterion/issues/4820)), on main at `7f58017b5`; how this page is kept true: [README](README.md).

## Block 1 — an attempt and the budgets it counts against

```mermaid
erDiagram
  gateway_attempts {
    string _id PK "random, letters and digits: it names a field of the holders"
    string state "open | sent | closed"
    datetime at "the call's instant, on the database's clock"
    datetime due "when the sweep closes the attempt, or removes it once closed"
    string[] holders FK "gateway_holders._id, global always among them"
    object[] windows "p period, k key, e end: the windows of at"
    string model "public model name"
    int64 held "micro-euros: the most the call can cost"
    int64 amount "micro-euros counted, final once closed"
    bool estimated "nobody reported the amount"
    int64 reported "a usage learned after the closing, never counted"
    object terms "provider, upstream, target digest, prices, failures_unbilled: frozen before the call"
    object usage "tokens: input, cached, output; absent when nobody reported them"
    int status "the provider's HTTP status"
  }
  gateway_holders {
    string _id PK "global | org:<org> | team:<team> | member:<team>/<user> | key:<key>"
    int64 rev "raised by each decision, never by a call; an edit names the one it read"
    object limits "micro-euros per day | week | month | total, absent = no limit"
    object stops "paused | ending-<end> | removed | account | inactive | unset: at, by; any of them refuses every call"
    string[] models "public names allowed, absent = all"
    object quotas "calls_minute | searches_day: the most calls in a time, absent = no quota"
    object n "per minute or day of a quota it has: n calls made, e end"
    object w "per window key: s spent, h held, t top-up, e end"
    object holds "per attempt id: a amount, w window keys"
    datetime cutoff "end of the latest window whose amounts were removed"
  }
  gateway_probe {
    string _id PK "'probe'"
    int64 n "raised to ask whether a majority acknowledges writes"
  }
  gateway_settings {
    string _id PK "'ledger'"
    string zone "where the budgets' days start, written once"
    int64 n "raised by each process that asked a majority to keep it"
    bool lasting "a majority had the zone: a later start only reads"
  }
  gateway_attempts }o--|{ gateway_holders : "holders[] - each holds, then counts, the call"
```

- The database is the gateway's own. It shares nothing with the database the other pages draw, and `<org>`, `<team>` and `<user>` are ids of that other one: no field here can be joined to it.
- iterion keeps one word of it on its side: the `llm_gateway` family of `platform_settings`, written when a gateway is connected for the first time.
- `gateway_attempts` is the authority. A holder's `holds` and `w` follow it, and the sweep repairs them from it.
- `stops.unset` is on a holder that another stop created: nobody opened it, and only an administrator's settings lift it.
- `stops.ending-<end>` is on a holder while iterion ends the access, one per end: it is replaced by the reason, or lifted.
- A holder counts all four windows of a call, limited or not: a limit set in the middle of a month applies to what the month already spent.
- `gateway_holders.w` keeps a window's amounts for a week after its end, then drops them and raises `cutoff` in the same write.
- `gateway_holders.n` counts only for the quotas the holder has, and a sweep removes each count once its time is over by ten minutes. No cutoff protects it: it bounds a pace, not money.
- `gateway_attempts.due` is no expiry index: a record goes 90 days after its call, and only once no holder has a hold for it.

## Block 2 — what the gateway serves, and to whom

```mermaid
erDiagram
  gateway_providers {
    string _id PK
    int64 rev "of the entry, here and below: an edit names the one it read"
    string name
    string base_url
    bytes sealed "the provider's key, bound to _id and base_url"
    string last4
    bool enabled
    string[] orgs "organizations it serves, absent = all"
    bool failures_unbilled "the administrator's word that a 5xx costs nothing"
  }
  gateway_models {
    string _id PK "public name"
    int64 rev
    bool enabled
    object[] targets "provider, upstream, window, max_output, output_field, efforts, images, allowance, prices, certified"
  }
  gateway_keys {
    string _id PK
    int64 rev
    string name
    string request "drawn by the client: one key per team and request"
    object[] digests "sum: SHA-384 of a secret, unique over all keys; until"
    string last4
    string org
    string team
    string member "or bot, one at most"
    string bot
    object disabled "at, by; absent = on"
    object revoked "at, by; for good"
    datetime expires
    datetime created
    string by
  }
  gateway_suspensions {
    string _id PK "digest of the target"
    string model
    string attempt FK "gateway_attempts._id, the call that passed its bound"
    int64 writes "raised by another overrun and by each repetition: whoever lifts it names the count they read"
    datetime at
  }
  gateway_certifications {
    string _id PK "public name: the last certification of the model"
    int64 rev
    string token "the run; a server that finds another one lost its lease"
    string digest "the target it runs on"
    string provider
    string state "running | passed | failed | interrupted"
    datetime lease "running past it was interrupted"
    int done "calls made, of calls"
    int calls
    int64 spent "micro-euros, of most"
    int64 most
    string why
    datetime started
    datetime ended
    string by
  }
  gateway_rate {
    string _id PK "'rate'"
    int64 rev
    int64 usd "millionths of a dollar for one euro"
    datetime at
    string by
  }
  gateway_certifications |o--|| gateway_models : "_id"
  gateway_models }o--|{ gateway_providers : "targets[].provider"
  gateway_suspensions |o--o{ gateway_models : "targets[].certified"
  gateway_keys ||--o{ gateway_holders : "org, team, member and _id name the holders"
```

- The gateway reads these on every call and keeps no copy, but `gateway_certifications` and `gateway_rate`: they are the administration's, and its user alone writes them. It writes one of them: a suspension, which only the administration removes.
- `gateway_suspensions` holds one entry whose digest is all zeros: the gateway writes it when it starts, to prove that it may.
- `targets[].certified` is the digest of the target as it was certified. A target whose address, window, output cap, efforts or allowance changed since serves nothing until it is certified again, nor does one that a later certification found out, which empties it.
- A price that is absent is unknown, and the target serves nothing; zero is a price somebody wrote.

## Block 3 — what was used

```mermaid
erDiagram
  gateway_usage {
    object _id PK "day, org, team, member, key, model, provider: the ones of the calls' records"
    int64 calls "those that reached a provider"
    int64 failed "refused or failed, and free"
    int64 input "tokens, cached included"
    int64 cached
    int64 output
    int64 amount "micro-euros the budgets counted"
    int64 estimated "calls whose usage nobody reported"
    int64 estimated_amount "their part of amount"
    int64 corrected "what a cost learned too late adds to amount"
  }
  gateway_usage_counts {
    string _id PK "'last'"
    datetime at "when the calls were counted last"
  }
  gateway_usage_trials {
    string _id PK "gateway_certifications.token"
    string model
    string provider
    string day "it began in"
    int calls
    int64 spent "micro-euros, in no budget"
    bool over "false while it runs, or once its server is lost"
  }
  gateway_attempts }o--o| gateway_usage : "added up by $merge"
  gateway_certifications |o--o| gateway_usage_trials : "token"
```

- iterion's administration alone reads and writes these, every five minutes on one replica. A call waits for none of them, and no budget is judged on them.
- A row is written whole each time its day is counted. It outlives the records it comes from: 25 months.
- `member` is empty for a key of the team or of a bot.

## Collections

| collection | package | document struct | tenant field (values) | unique / TTL indexes | twin |
|---|---|---|---|---|---|
| `gateway_attempts` | `pkg/llmgateway/ledger` | `Attempt` | none — `holders` names the org and the team | none unique; no TTL (`state_due` paces the sweep) | `memory-only` |
| `gateway_holders` | `pkg/llmgateway/ledger` | `Holder` | none — `_id` names the org or the team | none unique; no TTL (`holding`, partial, lists those with a hold) | `memory-only` |
| `gateway_probe` | `pkg/llmgateway/ledger` | — | none — one document | none unique; no TTL | none: the memory store has no majority to ask |
| `gateway_settings` | `pkg/llmgateway/ledger` | — | none — one document | none unique; no TTL | none: one process of memory has one time zone |
| `gateway_providers` | `pkg/llmgateway/catalog` | `Provider` | none — `orgs` names those it serves | none unique; no TTL | `memory-only` |
| `gateway_models` | `pkg/llmgateway/catalog` | `Model` | none — the platform's | none unique; no TTL | `memory-only` |
| `gateway_keys` | `pkg/llmgateway/catalog` | `Key` | `org`, `team` | `digests.sum` unique, `team` + `request` unique when there is one; no TTL (`team_id`, `org_id` list them) | `memory-only` |
| `gateway_suspensions` | `pkg/llmgateway/catalog` | `Suspension` | none | none unique; no TTL | `memory-only` |
| `gateway_rate` | `pkg/llmgateway/catalog` | `Rate` | none — one document | none unique; no TTL | `memory-only` |
| `gateway_certifications` | `pkg/llmgateway/catalog` | `Certification` | none — the platform's | none unique; no TTL | `memory-only` |
| `gateway_usage` | `pkg/llmgateway/usage` | `Line` | `_id.org`, `_id.team` | none unique but `_id`; no TTL, each count removes the days past 25 months (`day`, `org_day`, `team_day` read them) | `memory-only` |
| `gateway_usage_counts` | `pkg/llmgateway/usage` | — | none — one document | none unique; no TTL | `memory-only` |
| `gateway_usage_trials` | `pkg/llmgateway/usage` | `Trial` | none — the platform's | none unique; no TTL, each count removes those past 25 months | `memory-only` |

## Related

- [ADR-196](../adr/196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md) — why a call holds its bound, and the order of the writes.
- [llm-gateway.md](../agents/backends/llm-gateway.md) — what must stay true when this code changes, and how to prove it; [its administration](../agents/backends/llm-gateway-administration.md), [what was used](../agents/backends/llm-gateway-usage.md).

## Sources

- [ledger.go](../../pkg/llmgateway/ledger/ledger.go) · [types.go](../../pkg/llmgateway/ledger/types.go) · [windows.go](../../pkg/llmgateway/ledger/windows.go) · [sweep.go](../../pkg/llmgateway/ledger/sweep.go) · [mongo.go](../../pkg/llmgateway/ledger/mongo.go) · [zone.go](../../pkg/llmgateway/ledger/zone.go) · [usage.go](../../pkg/llmgateway/usage/usage.go) · [mongo.go](../../pkg/llmgateway/usage/mongo.go)
