# Data model — the LLM gateway's ledger

Three collections in a database of their own count what each LLM call may cost, then what it did.

> Drawn from the code of the change that adds `pkg/llmgateway/ledger` ([#4820](https://github.com/iterion-cloud/iterion/issues/4820)), on main at `cf2cbb3aa`; how this page is kept true: [README](README.md).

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
  }
  gateway_holders {
    string _id PK "global | org:<org> | team:<team> | member:<team>/<user> | key:<key>"
    object limits "micro-euros per day | week | month | total, absent = no limit"
    bool paused
    string[] models "public names allowed, absent = all"
    object w "per window key: s spent, h held, t top-up, e end"
    object holds "per attempt id: a amount, w window keys"
    datetime cutoff "end of the latest window whose amounts were removed"
  }
  gateway_probe {
    string _id PK "'probe'"
    int64 n "raised to ask whether a majority acknowledges writes"
  }
  gateway_attempts }o--|{ gateway_holders : "holders[] - each holds, then counts, the call"
```

- The database is the gateway's own. It shares nothing with the database the other pages draw, and `<org>`, `<team>` and `<user>` are ids of that other one: no field here can be joined to it.
- `gateway_attempts` is the authority. A holder's `holds` and `w` follow it, and the sweep repairs them from it.
- A holder counts all four windows of a call, limited or not: a limit set in the middle of a month applies to what the month already spent.
- `gateway_holders.w` keeps a window's amounts for a week after its end, then drops them and raises `cutoff` in the same write.
- `gateway_attempts.due` is no expiry index: a record goes 90 days after its call, and only once no holder has a hold for it.

## Collections

| collection | package | document struct | tenant field (values) | unique / TTL indexes | twin |
|---|---|---|---|---|---|
| `gateway_attempts` | `pkg/llmgateway/ledger` | `Attempt` | none — `holders` names the org and the team | none unique; no TTL (`state_due` paces the sweep) | `memory-only` |
| `gateway_holders` | `pkg/llmgateway/ledger` | `Holder` | none — `_id` names the org or the team | none unique; no TTL (`holding`, partial, lists those with a hold) | `memory-only` |
| `gateway_probe` | `pkg/llmgateway/ledger` | — | none — one document | none unique; no TTL | none: the memory store has no majority to ask |

## Related

- [ADR-196](../adr/196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md) — why a call holds its bound, and the order of the writes.
- [llm-gateway.md](../agents/backends/llm-gateway.md) — what must stay true when this code changes, and how to prove it.

## Sources

- [ledger.go](../../pkg/llmgateway/ledger/ledger.go) · [types.go](../../pkg/llmgateway/ledger/types.go) · [windows.go](../../pkg/llmgateway/ledger/windows.go) · [sweep.go](../../pkg/llmgateway/ledger/sweep.go) · [mongo.go](../../pkg/llmgateway/ledger/mongo.go)
