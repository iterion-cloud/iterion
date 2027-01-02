# ADR-198 — The LLM gateway searches the web, and bounds how many calls are made

- **Status**: Accepted — the operator asked for both on 2027-01-02. Built with this record: the quotas ([`quotas.go`](../../pkg/llmgateway/ledger/quotas.go)). The search follows.
- **Date**: 2027-01-02
- **Deciders**: jo (the need), Claude (the design), codex gpt-6-sol (the adversarial review of the plan)
- **Amends**: [ADR-196](196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md) — the gateway serves something else than a completion, and a holder bounds numbers of calls beside amounts
- **Relates to**: [ADR-072](072-web-search-capability-tiers.md) (SearXNG, then Firecrawl)

A key of the gateway gives its owner web search as well as models. An
administrator can bound how many calls a budget makes, whatever they cost.

## Context

The gateway serves people who work in an editor or a desktop agent. Two things
were missing once they started.

- **Search.** An open-weight model bought by the token searches nothing. The
  tool has to, and each one does it its own way: Sepia reads DuckDuckGo's page,
  which answered three searches out of three with a captcha; opencode sends the
  query to a third party, most of which want a key. The platform runs SearXNG
  for its bots, and it answered eight searches out of eight in 0.7 to 1.6 s.
  Nobody outside the cluster reaches it, and it has no authentication.
- **Pace.** Budgets are in euros. A script that loops spends its owner's whole
  budget before anybody sees it, and a search served at no cost has no limit at
  all.

## Options considered

For the search:

- **The gateway searches during a call** and gives the model the results, as
  LiteLLM's interception does. One request would make several calls to the
  provider, each with a longer prompt, under one hold: the bound of ADR-196
  would no longer be one. Ruled out.
- **SearXNG, or Firecrawl, behind an address of its own.** Neither has accounts,
  quotas or a count of who used what. Firecrawl opens any address it is given,
  from a network where the databases are. Ruled out.
- **A tool the client calls, served by the gateway with the same key.**
  **Chosen**: one secret for the user, and the pauses, closings and counts of the
  ledger apply as they are.

For the pace:

- **A limit per client address, at the ingress.** It knows neither the key nor
  the team. Ruled out.
- **A count in the memory of each replica.** It multiplies by the replicas and
  starts again with each. Ruled out.
- **A count in the document of the holder, judged by the write that already holds
  the call.** **Chosen**: no write is added, and two calls at once cannot pass it
  together.

## Decision

1. **A quota is a number of calls in a time.** There are two: calls per minute,
   and web searches per day. Any holder can have them, and a team can give them
   to its new members with its limits. Zero admits none.

2. **A holder counts only for the quotas it has**, from when it has them. The
   document of the platform's holder, which every call writes, grows by nothing
   until somebody gives it a quota.

3. **A count is never given back.** A call that failed counts, and so does one that
   another holder refused as it was being held. A quota bounds a pace, not money: a
   count can be too high, and after a clock that goes back or a restored backup a
   minute or a day of it can start again. ADR-196's cutoff does not protect it. A
   quota that is set while a call is being admitted judges the next one.

4. **Refused by a quota is a 429** with `rate_limit_exceeded` and a
   `Retry-After`. A budget in euros that refuses the same call comes first, as a
   402: waiting would not help. Nor does it under a quota of zero, which is a 403.

5. **A search is a call of the ledger**, of the kind `search`, for the reserved
   model name `web-search`. It holds its price, zero for SearXNG. A holder that
   lists the models it may call must list that name to search. A budget in euros
   that is spent still lets a free search leave; a pause does not.

6. **Two ways in, one path.** `POST /v1/search` for a tool that knows it, and
   `POST /mcp`, the Model Context Protocol without a session, for every other.
   The protocol is written here: its official SDK links `os/exec`, which the
   gateway must not carry. Tests drive it with the SDK's client, with and without
   the handshake that the 2026-07-28 revision removed.

7. **The gateway reaches the search engine at one address, set by the operator**,
   through a transport of its own that carries no key and follows no redirect. The
   providers' transport still refuses private addresses.

8. **Nothing of a search is kept.** The query goes to the engine in the body of a
   POST, out of its access log, and appears in no log, record or metric here.
   Results are bounded, and given as data that is not to be obeyed.

9. **Nothing found while engines are down is an error**, not an empty answer: an
   agent would conclude that nothing exists.

10. **iterion's own bots keep their direct access** to SearXNG (ADR-072), out of
    these quotas. An alert watches the instance they share.

## Consequences

- The queries of a search leave for public engines. The user guide says so.
- SearXNG depends on what those engines tolerate. When this was written, one of
  four still answered. Engines are an ordered list in the code, so that one with a
  key and a price can follow; which one is the operator's to choose.
- Quotas are set once every replica of the gateway and of the server has this
  version: an older gateway does not judge them, and an older server opens a new
  member without them.
- A client that does not know the quotas, and replaces the limits of a budget,
  leaves its quotas as they are.
- A quota on calls per minute costs throughput where every call writes, on the
  platform's holder: 175 calls a second instead of 194, for 64 callers on four
  replicas and the bench of ADR-196. Anywhere else it costs nothing that shows, and
  a holder without quota is written as before.

Out of this record: reading a page through Firecrawl, which waits until its pods
reach no internal service; response caching and content filtering, which
decision 8 of ADR-196 excludes.
