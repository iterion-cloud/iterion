# The PSA harness — majority-dependent tests (`task test:mongo:psa`)

**Read it when** you change what the password-hash sealing does on a replica
set missing its majority: the key-id pins, the migration ledger's majority
writes and reads, the sealing arming's fallback, or the password-hashes
report ([ADR-190](../../adr/190-a-password-hash-is-sealed-under-the-secrets-key-ring-and-rehashed-at-login.md),
[migration-ledger-majority.md](migration-ledger-majority.md)).

A one-member `rs0` set (`ITERION_TEST_MONGO_URI`, CI's `mongo-conformance`
job) always has its majority. These tests need a set that can lose it, so
they are gated on their own variables and no CI job runs them:

| Variable | What it names | Tests |
|---|---|---|
| `ITERION_TEST_MONGO_PSA_URI` + `ITERION_TEST_MONGO_PSA_SECONDARY_URI` | a healthy primary-secondary-arbiter set, and a direct connection to its secondary: the test stops the secondary's replication itself (failpoint `stopReplProducer`, which needs `enableTestCommands=1`) | `TestPinsOnAPSASetWithoutItsSecondary`, `TestSchemaMigrations_ASwapNoMajorityAcknowledgesIsRefusedInTime`, `TestASealingApplyWithoutAMajorityArmsNoServer` |
| `ITERION_TEST_MONGO_PSA_DEGRADED_URI` | the primary of a set whose secondary is stopped and whose primary restarted into a new term: no majority read answers | `TestAPinnedBootOnADegradedPSASetAnswers`, `TestTheReportAnswersOnADegradedPSASet`, `TestAnArmedFleetArmsOnAPrimaryWithoutItsMajority` |

`task test:mongo:psa` ([`scripts/tests/mongo-psa.sh`](../../../scripts/tests/mongo-psa.sh))
builds each package's test binary, starts `iterion-psa-p-<run>` (priority
2), `iterion-psa-s-<run>` and `iterion-psa-a-<run>` (arbiter) on the
`iterion-psa-net-<run>` network — `<run>` the suffix of its own `mktemp`
work dir, so two runs never meet — waits for all three before
`rs.initiate` and runs three phases. First, `TestW2402PolicyOnPSA`
stalls replication and checks that a clean read can proceed but a
policy change, exemption or deadline cannot report success without
majority acknowledgement. It checks the original receipts after catch-up.
Next, `TestW2403W2603W2801RemovalElection` has the harness stop the
primary, elect the secondary and restore replication. A new client
must recover only committed operations and retry those rolled back.
Finally the harness stops the secondary and restarts the primary for
the degraded phase. The tests run in a
throwaway alpine container on that network, where the members' host names
resolve. On exit the run removes, by exact name, only what it created, then
its work dir once checked to be the one it made under `$TMPDIR`.

The image is `mongo:8` (`ITERION_PSA_MONGO_IMAGE` overrides it). The
degraded phase depends on the server version: on 8.0 a primary restarted
without its majority answers majority reads from the snapshot it last knew
committed instead of timing out, and the degraded tests, which write their
"committed" fixtures at `w:1` on that primary, then read none of it.

The LLM gateway's ledger has its own harness,
[`scripts/tests/llm-gateway-psa.sh`](../../../scripts/tests/llm-gateway-psa.sh)
(`task test:mongo:psa:llm-gateway`): its tests ask for a failure while calls
flow, and the script kills, restarts or isolates a member
([llm-gateway.md](../backends/llm-gateway.md)).

A mutant of these paths runs the same way: build the binary with
`go test -c -overlay <mutant.json>` and run it on the network.

The `iterion_exact` lane (`task test:exact`) provides no PSA set. Its skip
census lists a skip that names `ITERION_TEST_MONGO_PSA_*` without refusing it,
unless the reason also names Exact admission
(`internal/ciguard` `laneSkip`).
