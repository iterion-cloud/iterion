# Ops — the domain

| Leaf | Read it when |
|---|---|
| [runbooks.md](runbooks.md) | "How do I configure / operate / debug X" — the operational index. |
| [security-selfaudit.md](security-selfaudit.md) | Running the security bots on iterion itself. |
| [migration-runner.md](migration-runner.md) | Adding or running a data migration (`iterion migrate epoch`), checking the MFA fleet watch, first claim, enforcement activation and [policy recovery](../../cloud-admin-guide.md#plan-and-verify-mfa-policy), reading the v8 census preflight and its runbook, or a server or runner refused by its migration ledger. |
| [migration-ledger-majority.md](migration-ledger-majority.md) | The migration ledger's two twins and their contract; a migration run, a boot floor or the password hash sealing's arming on a replica set missing its majority. |
| [mongo-psa-harness.md](mongo-psa-harness.md) | A test that needs a replica set missing its majority (`task test:mongo:psa`): the PSA variables, replication stalls, election and degraded operation. |
| [dependency-surface.md](dependency-surface.md) | Measuring the third-party LOC the server binary actually links (`task deps:closure`) — before proposing to touch go.mod. |
| [CI image pipeline](../../ci-pipeline-topology.md) | Image publication, workflow staging isolation and partial retries. |
