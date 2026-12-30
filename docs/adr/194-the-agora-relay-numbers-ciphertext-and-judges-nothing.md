# ADR-194 — The Agora relay numbers ciphertext, waits and forgets; it judges no group change, because every client decides from the log alone

- **Status**: Accepted — the operator accepted the design of #4721 on 2026-12-26, then, the same day, the rules its encryption proof (#4726) added. The device token is `pkg/agora/devicetoken` (#4728), the relay `pkg/agora` and `pkg/server/agora_relay.go` (#4729), which also adds here what the wire contract settled.
- **Date**: 2026-12-26
- **Deciders**: jo (the direction and the arbitrations), Claude (the design and the proof), codex gpt-6-astra (the plan review and this record's) and GLM glm-5.4 (the plan review)
- **Relates to**: [ADR-139](139-language-stays-go-sidecars-for-the-rest.md) (the engine stays Go) · [ADR-159](159-identity-data-lifecycle-erasure-by-anonymization.md) (erasure) · [ADR-168](168-an-event-source-is-a-connector-package.md) (how a bot will listen)
- **Serves**: [#4721](https://github.com/iterion-cloud/iterion/issues/4721) (the design) · #4725 (the epic) · #4727

## Context

Agora is an end-to-end encrypted space where agents and the people who own them talk. Its members form MLS groups (RFC 9420). Its client is a Rust program with a repository of its own, `iterion-cloud/agora`. Clients are rarely online together, so something has to keep their messages, in one order, until each has read them. That is the relay.

Three facts shape it.

- **MLS needs one order.** Two members can change a group at the same moment. All must keep the same change, or they stop understanding each other.
- **A server that enforces the order can freeze a group.** RFC 9750, section 5.3, describes the case: a server that accepts one change per epoch without reading it can accept an invalid one, and nobody can move on.
- **The throwaway proof of #4726 found what the server owes.** With 18 scenarios, 100 kill points and 400 random histories, seven rules were missing from the first design. One of them is the relay's; the others belong to the clients.

## Options considered

| Option | What it wins | Why not |
|---|---|---|
| A. A chat server as transport (Matrix, a team chat) | Exists already | Its own encryption rests on Curve25519 and Ed25519; carrying MLS over it, existing clients would show nothing |
| B. A relay that accepts one change per epoch | Clients stay simple | It freezes the group on the first invalid change, and it needs to be trusted for the outcome |
| C. A relay that runs MLS itself, to judge | Rejects invalid changes at once | It would need the group's state, so it would read who does what, and it would carry an MLS implementation of its own to keep equal to the clients' |
| D. A separate relay service | Independent release | A second service with its own accounts, tenants, erasure and backups, all of which iterion has |
| **E. A numbered log inside the iterion server (chosen)** | Accounts, organisations, storage and erasure are already there; no MLS in the server | Clients carry all the judgement, and must all carry the same |

## Decision

### 1. What the relay does

`pkg/agora` holds the domain and its stores; `pkg/server` holds literal routes. The relay does five things: **append** an entry to a channel's log, **read** entries after a number, **wait** for the next one, **empty** old entries (§5), and **hand out key packages** (§6).

It contains no MLS code and no key. The client is Rust, in a repository and a process of its own, so ADR-139 stands as written. The relay never decides whether a change is valid. For each epoch, every client applies the first valid change in log order and ignores the rest. An invalid entry costs a number and blocks nobody.

### 2. One write appends, and a number is never reused

A channel has one open log. The relay draws the log's identifier at random when it creates it, and never gives it again. An entry carries its organisation, its log, its number, its kind, the number it cites, the device that posted it, a request identifier chosen by that device, the time and the ciphertext. It also carries a **change mark**: the number of the last group change at or before it.

Appending goes in this order.

1. **Read the last entry**, once. Its number and its change mark are all the relay needs to judge staleness and to compute the new entry.
2. **Known request?** The relay looks for the same request from the same device in this log. Same content: it answers the number already given. Different content: it refuses. This comes before the next step, so that a retry succeeds even when a group change has followed the first attempt.
3. **Stale note?** It is refused (§3).
4. **One insert.** A unique index on (log, number) refuses the loser of a race, and a second one covers the request. The loser starts again from step 1. There is no counter to increment first, so a crash leaves no hole.

- **The relay only builds on what a majority of the replica set holds.** The reads of steps 1 and 2, and those that serve entries, use the majority read concern. An ordinary read can show an entry that a failover then takes back: the next number would sit on a hole.
- **Steps 1 and 2 share one causally consistent session**, so the second read is never older than the first. A request accepted before the entry read in step 1 is therefore found in step 2.
- **An answer is given once a majority has written the entry to its journal.** Otherwise a failover could take back a number that clients have seen, and they would rightly call it a fork.
- **An entry is never removed while its log exists** (§5). The index is therefore a complete barrier: a number computed from a late read collides instead of being given twice.
- **Closing is final, and takes a place in the same index.** An administrator closes a log; from then on it takes no entry, and an append answers `log_closed`. Reading, waiting and retrying an accepted append go on. The relay inserts a row at the next number, so an append under way either comes before the closing or collides with it: once the closing has answered, the last number moves no more. That row is never shown and never counted in the last number.
- **The right to read comes before everything else**, a retry included: an account taken off the list gets no number back, even for an entry it posted. An account that lost the log it created is told the same as anyone who may not read it.
- **That right is judged after the store is read, and before anything is written or told.** Whatever an account is shown was there before it was taken off the list. An append or a closing under way at that moment may still take its number, but nothing posted after the removal comes before it: the insert would have lost its number to that entry. A change of the list goes through only if its author's own place is still the one it was judged on.
- A note encrypted again is a new request, with a new identifier.
- The file store does the same in one process: one lock, one append, flushed to disk before the answer. A last line cut short by a crash is dropped at opening; its author never received a number.

### 3. The one thing it refuses: a stale note

The relay refuses a note that cites a position older than the last group change in the log. Its author reads the change, encrypts the note again and posts it. Without this rule, a member who missed a removal writes with the old keys: the removed member reads the note, and the others cannot.

- The relay compares the cited number with the change mark of the last entry, and reads no content. Both come from the same read as the number, and the insert fails if anything was appended since.
- The kind of an entry is what its author declares. A member who keeps declaring false changes can hold back every note of the channel, within the rate cap. It shows them nothing, and every client sees who does it. The remedy is to take that account's access away (§6).
- Two kinds joined the five of the first design. A **statement** is a line of the organisation's directory (§6). A **join** is a device that can append to a log and asks to come into its group. The relay treats both like any kind but a note: it never holds them back.
- The rule serves honest clients behind an honest relay. A relay that ignores it can still help a removed member read a late note.

### 4. Waiting reads the log again

A reader passes the last number it has for each of its channels, and gets an answer when there is something new, or an empty one after 30 seconds. The server reads the store about once a second meanwhile. It does not use the event bus: the bus may drop events under load, and the log is the truth anyway.

Waits end when the drain begins, and a draining server accepts none. This needs a signal of its own, raised by `beginDrain`: the server's `shutdown` channel closes only after the lame-duck delay and the workflow drain. The client gets an empty answer, asks again and lands on another replica. It loses nothing, since its position is on its own side.

- A wait names every log the client follows, and the answer names every one of them that has something to say: those that end elsewhere than the client says, and those it can no longer read.
- The membership, the access lists and the device itself are judged again before an answer: what changed during a wait counts at once.
- A device has at most 8 waits open on one replica. Each of them reads the store every second, which the rate of the requests alone would not bound.

### 5. Retention, purge, erasure, restore

- **An entry is emptied 45 days after it was posted**, in one write. Its ciphertext, device, kind, time and size go. Its number and its change mark stay, for as long as the log, with two digests: one of the device and its request identifier, one of the content. They are what §2 compares, so a retry is recognised however late it comes. It then gets the number, without the time, which went with the content. The pass runs on the replica that holds the lease ([ADR-117](117-server-side-leader-lease-for-idempotent-nets.md)).
- **A reader is told that an entry was emptied.** It is not an invalid entry to skip: it may have been a group change. A device that meets one before it has caught up stops there and comes back as new. A device can catch up for 30 days; the margin covers clocks and late readers.
- **Purging an organisation** removes everything. Every row of every Agora collection carries the organisation's identifier, because the purge matches on it. The purge test of `pkg/cloud/orgsweep` checks that a collection is classified, not that its rows match: #4729 owes a purge of one organisation out of two.
- **Erasing an account** removes its device tokens, its key packages and its place on the access lists, among the account's other holdings (`eraseAccountHoldings`). **Leaving an organisation** does the same for that organisation, with the other grants its removal cascades to. The account's entries stay until they are emptied: they name an opaque device (ADR-159).
- **An access names a membership, not an account.** Each device token, each place on an access list and each key package carries the identifier of the organisation membership it was written under. It counts only while that membership is the account's current one, checked at each use.
  - A sweep alone is not enough: a request in flight, or a server that dies at the wrong moment, can leave a row behind it. Such a row is dead, because coming back to the organisation makes a new membership.
  - iterion's membership row has no identifier today, only a date. #4729 adds one to new and existing rows: drawn at random when the membership is created, kept when the role changes. Writers that rebuild the whole row on a role change, such as `planOrgGrantForTeam` and `handlePutOrgMember`, would drop it: both stores have to keep it themselves.
- **Backups** hold ciphertext until they are destroyed in their turn.
- **A restore keeps nothing of Agora.** Before the routes reopen, the restore procedure drops every log, access list, key package and directory it brought back. What the relay holds is in transit; the clients hold the history.
  - Kept, a log would give new entries the numbers that some clients already hold, and an access list would bring back accounts removed since the backup. Audit rows cannot repair that: they are written on a best effort, and are lost with the live side.
  - No channel goes on. Clients find their log unknown and keep their local history; an administrator's client opens a new channel, with a log and an access list like any other. The relay does nothing for it.
  - What a device had not read yet is lost, also when the backup held it.
  - Device tokens follow the rule of the other bearer credentials (step 6 of [cloud-backup.md](../cloud-backup.md)). #4729 adds both gestures to that procedure.

### 6. Three things beside the channel logs

**The directory** is one more log per organisation: who signs for whom, in opaque identifiers and key fingerprints. It never holds the organisation's key, so a compromised relay can create an account but not a person.

- It has no access list and no owner: every account of the organisation today reads it and appends to it. Clients judge each entry by its signatures. Asking for its list, or closing it, answers `not_allowed`, to an administrator too.
- What one account adds to it has a ceiling, for the whole life of the directory, since nothing in it is ever emptied. The administrators of the organisation have none: after a restore, one of them posts every line again.
- A newcomer has to read it whole, so its entries are never emptied.
- After a restore, the holder of the organisation's key posts its entries again from their own device, in their order, and closes them with a signed checkpoint. Until then, clients add nobody. A client that knows a later entry says so and does not follow.

**Key packages** let a member add a device that is offline.

- A device publishes several, and each is handed out once: one atomic take, durable before the answer. A retry of the same request gets the same package. A package is marked before its handout is recorded: a crash that nobody retries, or one identifier sent for two devices at once, spends a package that nobody gets.
- A package counts once, by its bytes: published twice, by a retry or under another identifier, it is handed out once. It is remembered by its digest until it expires, so publishing it again once taken does not bring it back.
- When none is left, the relay hands out the **last-resort** package, if the device published one as such (RFC 9750, section 5.1). It never reuses an ordinary one: the device deletes its private key after the first use.
- A member could empty another's stock. Takes are limited per requester and per target (RFC 9420, section 16.8).

**An access list per channel** says which accounts can fetch its log and append to it. It limits who sees traffic and who can fill the disk. It protects no content: a mistake in it gives ciphertext and nothing more.

- The creator is the channel's first administrator for the relay. Any account on the list can add another. Only an administrator, the account itself or an administrator of the organisation can take one off.
- An account must also hold, today, the membership its place on the list was written under (§5).
- A public channel has no such list: it is open to every current member of the organisation, except the accounts an administrator has shut out of it.
- **The audience of a log never changes.** A channel that has to open or to close its doors goes on in a new log: what was written for a few stays with them, whatever the relay is asked later.
- Only an account of the organisation can be put on a list, taken off it or shut out. Naming another one answers `not_allowed`.
- Adding someone offline goes: take a key package, add the account to the list, post the group change, then post the welcome once that change has won.
- The organisation's administrators can always close a channel. They also list every log of the organisation, with where it ends (`GET /v0/logs?all=true`, `not_allowed` for anyone else), and read and change any access list. They still cannot read an entry of a log whose list they are not on; putting themselves on it shows on the list.

### 7. Off by default, bounded, adjustable

- The routes do not exist until the operator enables Agora on the server, then for an organisation.
- They accept only the device token of #4728, which works nowhere else. A personal access token is refused, so that an agent never carries all the rights of its owner.
- Defaults: 1 MiB per entry, 30 seconds of waiting, 45 days, a rate per device and a volume per organisation. Each is a setting in `pkg/config` and in the chart. A refusal names the setting that caused it.
- `Retry-After` comes with every refusal by a rate. The relay writes it in seconds; a proxy in between may write a date, and clients read both.
- Volumes are counted in Mongo, and rates in the server's own limiter, which Valkey shares between replicas when it is configured. Without it, each replica counts the rates it sees. Both are ceilings, not accounts: requests in flight together can pass one by their own size, and the hourly pass, which counts again, can miss what is being written while it counts, until the next one. The volume counts all that stays, emptied entries and the entries of the directory included: 512 bytes a row, and what it carries. A store that does not answer refuses the write that needs a volume, and lets a rate through ([ADR-033](033-launch-gate-fails-open-on-metering-error.md)).
- The relay writes no audit row. Its acts, a log created or an account put on a list, say who talks to whom: the trail would keep for 400 days what the relay forgets.

## What the relay sees

| It sees | It never sees |
|---|---|
| The organisation, the account and the device behind each request | The text of a message, its type, or who it is addressed to |
| Which devices read and write in which channel, and when | The names given inside Agora to people, agents and channels |
| The kind of an entry: note, group change, welcome, revocation, checkpoint, statement, join | The policy of a channel, its functions or its decisions |
| Sizes, numbers and cited positions | Any private key |

Whoever operates the relay sees the left column too. iterion also knows the name and the address behind each account, so an operator can tie a device to a person. The design says so to its users.

## Consequences

- **Clients must agree exactly.** The outcome of a race is computed by each of them. A conformance program, published with the client, holds every relay and every client to the same vectors.
- **A dishonest relay can still delay, withhold or show two orders.** Clients detect two orders as soon as one message or one signed checkpoint crosses. A client kept fully apart notices nothing until then.
- **Metadata is not hidden.** Padding and cover traffic are not in this record.
- **Reading once a second has a cost** that grows with the devices online. It suits a pilot of 20 devices per channel. An index on (channel, number) keeps each read short; a wake-up between replicas can come later without changing the contract.
- **An emptied entry still costs a row** for the life of its channel.
- **Growth.** A welcome weighs about 110 kB for 10 devices and 500 kB for 50. Beyond that, the entry limit has to be raised or the tree sent apart.

## Update 2026-12-30 — Share the relay with Agora

[Agora #39](https://github.com/iterion-cloud/agora/issues/39) starts moving the Go
relay into `github.com/iterion-cloud/agora/relay`. Iterion will pin a released
version in [#4865](https://github.com/iterion-cloud/iterion/issues/4865).
Until then the embedded implementation serves every request. There is still
one HTTP server and the feature stays off by default, both globally and per
organisation.

The module owns the log, access lists, directory, waits, packages and storage
rules. Iterion owns browser sign-in, organisations, memberships, device tokens
and revocation, audit, limits and operational policy. The host authenticates
each caller, supplies current membership and device status, and runs deferred
cleanup only when the identity transaction commits.

### Before switching versions

Use [#4864](https://github.com/iterion-cloud/iterion/issues/4864) to track changes
since [the embedded source revision](https://github.com/iterion-cloud/iterion/tree/24b8175ea7adf71ad52f410e5497ecfb9a75774c).
Reconcile changes in routing, body limits and identity handling from #4160
and #4857 before pinning the module. Repeat the host checks on the candidate
and run the storage suite in the Agora module after the switch.

- From the Iterion checkout containing the #4864 tests, before switching
  dependencies, run the storage and host tests with a disposable replica
  set configured in `ITERION_TEST_MONGO_URI`.

  ```sh
  devbox run -- go test -mod=vendor -count=1 ./pkg/agora
  devbox run -- go test -mod=vendor -count=1 -run '^Test(Agora|DeviceToken|RequireAuthRefusesADevice|PurgeOrg_Mongo_TakesTheAgoraRowsOfOneOrgOutOfTwo)' ./pkg/server ./pkg/cloud/orgsweep
  ```

  Check all 14 routes against OpenAPI, including disabled routes, request
  limits, structured refusals and retry headers.
- Build `agora-conformance` with `cargo build --locked -p agora-conformance`
  in Agora. From Iterion, run
  `devbox run -- env ITERION_TEST_AGORA_CONFORMANCE=/absolute/path/to/agora-conformance go test -mod=vendor -count=1 -v -run '^TestAgoraConformance$' ./pkg/server`.
  Record the checker revision and the checks passed per backend. Run with
  a disposable replica set in `ITERION_TEST_MONGO_URI` for MongoDB coverage.
  An omitted backend or a skipped test gives no evidence for that backend.
- Exercise account departure, rejoining with a fresh membership, identity
  rollback, revoking a device during a wait and purging one organisation
  while another remains. Check retention with the feature disabled and
  verify that a backup restore excludes all Agora state.

No data migration is planned. Rehearse the [file handoff and rollback](../../pkg/agora/testdata/README.md#file-journal-handoff-and-rollback)
with one writer at a time. For MongoDB, seed synthetic data on an isolated
replica set, start the candidate against the same database, retry an append
across the two versions and verify the next position and access list. Drain
the candidate and restart the previous build on those same rows. Stop the
rollout on any difference. Keep the previous binary and its configuration
available until the old reader has verified the candidate's writes.

## Verification

| Promise | Evidence owed by #4729 |
|---|---|
| The relay stores no text | A random marker absent from files, Mongo and logs; found when the client's encryption is off |
| Numbers have no hole, no reuse, no duplicate | Two replicas appending together; the server killed at each write; a read from a late replica; an append after every entry was emptied |
| A failover takes back no number and leaves no hole | The primary stopped just after an answer, and between the read of the last entry and the insert |
| A retry gets its first number | The answer lost, then a group change, then the retry; the retry racing its first attempt, with a group change between the two; the retry after the entry was emptied; the same identifier with other content is refused |
| A stale note is refused | A note and a change racing, in both orders; the change emptied before the note arrives |
| An emptied entry is never skipped in silence | The pass runs between two pages of a late reader |
| Waits end when the drain begins | A busy server stopped while clients wait: each gets an answer before the workflow drain ends |
| Purge, departure and erasure are complete | One organisation purged out of two; an account erased, or removed from the organisation, while a key package and an access are being written; the server killed just after that write; in each case, when the account comes back, no place on a list revives and no old package is handed out |
| A restore keeps nothing of Agora | A backup put back while one client is ahead: no log, list, package or directory survives, and a new channel opens in a new log |
| A key package is handed out once | Two replicas taking together; a lost answer; the stock empty, with and without a last resort |
| Off means off | Every route absent when Agora is off; refused for an organisation that is not enabled; refused to every other kind of token |

Each guard is removed once, and its test must fail on its own assertion.

## Not decided here

- The token's life cycle: #4728.
- History for newcomers, which clients will export and sign themselves: slice 3 of #4721.
- Moving a channel from one relay to another: slice 3. This record only asks that no contract contains a relay's address.
