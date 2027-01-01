# What was used through the LLM gateway

**Read it when** you change how iterion counts who used the
[LLM gateway](llm-gateway.md) (`pkg/llmgateway/usage`), what a record of a call holds, or
the pages and files that show it. The decision is
[ADR-196](../../adr/196-the-llm-gateway-reserves-the-most-a-call-can-cost-before-it-leaves.md),
"What was used".

| Where | What it holds |
|---|---|
| `pkg/llmgateway/usage/usage.go` | The rule: `cellOf` says where a record counts and for what, `first` which days to count again |
| `memory.go`, `mongo.go` | The two stores. `Mongo.counting` is `cellOf` in the words of the database |
| `pkg/llmgateway/admin/usage.go` | The count of every five minutes, the certifications, the views |
| `pkg/server/llm_gateway_usage_routes.go` | One handler for the four levels: who reads what, the names, the CSV file |
| `cmd/iterion/remote_gateway_usage.go` | `iterion remote gateway usage` |
| `studio/src/components/Gateway/Usage.tsx`, `usageReport.ts` | The page, the same at the four levels |

## What must stay true

- **Nothing of a call waits for it.** No write, no index and no read of the gateway is
  for the usage. The budgets never read it either.
- **What a budget counted is in the usage.** A record with an amount counts, whatever
  else it lacks. One without an amount counts if a provider answered it.
- **The rule is written twice, and compared.** A change of `cellOf` or of a field it
  reads goes in `counting` too: `TestTheDatabaseCountsWhatThePackageCounts` plays random
  records through both.
- **A day is counted whole, or not at all.** `first` never goes back to a day whose
  records began to go: a part of it would replace what the whole one was.
- **The day, the organization, the team and the member are the record's.** Neither the
  time zone of today nor where the team is now decides.
- **A total is over what its reader may see.** A token bound to a team narrows the query,
  not the lines. A team reads what it used in the organization it is in, and a member
  what they used themselves.
- **A line has ids, and its names are read with the report.** For who reads an
  organization, a team that left it has its id alone, and so do its people and its keys.
  An address stands for a missing name only while its owner is in the team, and never in a
  file.
- **Whoever names a key does not write a formula**: a cell of text that starts one gets
  an apostrophe.
- **A certification is kept before another takes its record** (`keepTrial`), or its cost
  would be lost between two counts. A later state is never replaced by an earlier one
  (`Trial.after`): the count writes what it read a while ago.
- **A call under way for days holds the count back** (`until`): its day is counted again
  until the ledger closes it, however long the call takes or everything was down.
- **A count that is cut goes on.** Each day that ends is remembered, or a first count
  longer than its time would start again for ever. It runs beside the reconciliation, which
  waits for iterion's identities.

## Prove a change

| What | How |
|---|---|
| The rule and both stores | `go test ./pkg/llmgateway/usage/`, with `ITERION_TEST_MONGO_URI` for the database's; CI's `mongo-conformance` job runs it |
| Who reads what, the names, the file | `go test -run 'Usage\|Report\|EachLevel' ./pkg/server/` |
| The rights of the database's user | `task test:mongo:roles:llm-gateway` |
| The page | `pnpm exec vitest run Gateway` in `studio/`, and `e2e/auth/gateway.spec.ts` in a browser |
