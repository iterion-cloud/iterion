# Vectors of `agora.relay/0`

`relay.json` and `chain.json` are copies of `crates/agora-contract/vectors/` in
[iterion-cloud/agora](https://github.com/iterion-cloud/agora), at commit
`ee74af0784690e8746937e0dec9e2ed64879a634`. That repository defines the format:
a file here changes only by a new copy, with its commit written above.

`cursors.json` stays there: it judges a reader, and the relay is not one.

## File journal handoff and rollback

`journal-v0.jsonl` was produced by the file store in Iterion
`24b8175ea7adf71ad52f410e5497ecfb9a75774c`. All IDs, times and payloads
are synthetic. This fixture covers storage compatibility separately from
the wire vectors above.

Run these commands from this Iterion checkout with the candidate Agora
checkout at `../agora`. Keep the old checkout available until the upgrade
has been verified.

```sh
cmp pkg/agora/testdata/journal-v0.jsonl ../agora/relay/testdata/journal-v0.jsonl
devbox run -- go test -mod=vendor -count=1 -run '^TestFileCompatibility$' ./pkg/agora
devbox run -- go -C ../agora/relay test -count=1 -run '^TestFileCompatibility$' .
```

Each test builds a disposable file and checks the first seven lines against
the same baseline. The reader reopens those lines, checks the access grant,
retries creation and note 2, refuses a stale note and appends reply 3.
The last two lines contain the reservation and reply. Both writers must
produce the same nine lines byte for byte. Both readers then reopen the
full file and retry the reply without duplicating it. This checks rollback
without sharing a live file between processes.

Stop the writer before switching versions. For a rollback rehearsal, run
the Iterion command again after the Agora command. If the files differ or
reopening fails, keep the old writer and investigate before cutover.
