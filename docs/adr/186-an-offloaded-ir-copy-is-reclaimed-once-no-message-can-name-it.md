# ADR-186 — An offloaded IR copy is recorded before it is written and reclaimed once no message can name it

- **Status**: Proposed — the operator chose a reaper past the DLQ on 2026-12-08 and the ledger over a listing on 2026-12-11; the record is accepted with its implementation.
- **Date**: 2026-12-11
- **Deciders**: jo (the reaper, the ledger), Claude (the design)
- **Amends**: [ADR-075](075-irref-fallback-for-oversized-cloud-queue-ir.md)
- **Serves**: #3867 (point 2) · chantier #3748

## Context

ADR-075 offloads a compiled IR to the blob store when its run message would
exceed the NATS `max_payload` (1 MiB by default); the message carries an
`IRRef` instead. Since that record's amendment of 2026-11-27 (#3835), every
publication writes its own object, a *copy*. The copy is keyed by the content
id `<run_id>-bundle-ir-<sha256>-<nonce>` (`store.IRContentLogicalID`), under
`ir/`. A redelivery of an earlier message thus still loads the program it was
published with. The incarnation-scoped layout, `run-data-v1/<scope>/ir/`, is
coded (`pkg/store/blob/ir_scope.go`) but no writer uses it yet.

Nothing reclaims a copy except the deletion of its run (`DeleteRunIR`), and
runs have no retention. A run whose IR is oversized adds a copy at every
publication — its launch, each resume, each retry — so the bucket grows with
publications, not with runs (#3867).

A copy has two readers, and both read it while a message that names it is
being delivered:

| reader | when |
|---|---|
| the runner (`loadWorkflow`) | a delivery of the message that names the copy |
| the capacity park's `FreezeProgram` (`pkg/runner/loop_capacity.go`) | the same delivery; the run's views then read the frozen program, another key family (`-bundle-program-`) |

A copy is therefore needed exactly as long as a message that names it can
still be delivered:

- in the run stream, up to `ITERION_NATS_MAX_AGE` (24 h) after its
  publication;
- in the DLQ, up to `ITERION_NATS_DLQ_MAX_AGE` (7 d) after the runner parks it
  there;
- in the run stream again after an operator's replay
  (`POST /api/admin/dlq/{seq}/replay`), which re-publishes the parked bytes,
  `IRRef` included.

The bucket's lifecycle rules were set aside on 2026-12-08: the chart does not
manage the bucket, and S3, MinIO and SeaweedFS support them unequally. Two ways
to find old copies remain, weighed under *Options considered*.

## Decision

1. **A ledger of copies.**
   - The collection `ir_copies` holds one document per copy:
     - `_id`: the content id;
     - `run_id`;
     - `storage_key`: the object's exact key, so the reaper deletes what was
       written wherever the layout put it;
     - `referenced_at`: the last time a message that names the copy started
       a life;
     - `reaping_at`: set when the reaper claims the copy.
   - The collection is indexed on `referenced_at`.
   - Only `mongo.Store` hosts IR blobs, so the ledger's twins are Mongo and an
     in-memory store for tests, under one contract suite.
2. **Recorded before written.**
   - The store records a content id before it writes the object, inside
     `PutIRBlob`, the seam every writer of a copy goes through.
   - A failed record fails the write, so the publication fails loudly, as it
     does on a failed PUT.
   - A record without an object costs the reaper one delete that finds
     nothing. That happens when the PUT failed after the record, or when the
     run was deleted.
3. **Re-referenced when a message starts a new life, and while it is held.**
   - The runner's DLQ park and the operator's DLQ replay set `referenced_at`
     to now on the copy their message names.
   - A runner holding a delivery re-references its copy every 12 hours for
     as long as it holds it: a long run or a warm hold (ADR-183, up to the
     operator's window) can outlast the retention, and a later park still
     reads the copy — the capacity and usage-window parks freeze the program
     from it.
   - The replay is refused (409, "resume the run instead, then discard the
     message") when the copy is reclaimed or claimed. The replay handler
     already answers with this kind of refusal for a message a runner would
     drop.
   - A park that cannot re-reference still parks, and logs and counts the
     failure: the replay's own check is the backstop.
   - The parks that re-reference are the ones a replay can follow: every
     archive of a delivery (`publishDeliveryArchive`) and the park on a
     final failed delivery. The park of a message refused on admission for
     its schema or epoch does not: the run is marked `DLQ_PARKED`, and the
     replay handler refuses that message already.
4. **Reclaimed by one elected reaper.** One replica holds the lease
   (`lease.Run`, as the gate sweeper does) and makes a pass every hour:
   1. it claims a due record — `referenced_at` older than the retention, and
      no live claim — by setting `reaping_at`, in one conditional write;
   2. it deletes the object at the recorded key, after checking that the key
      names this record's content id and nothing else;
   3. a missing object, or a deleted run, counts as done;
   4. it deletes the record.

   A failure leaves the claim, which a later pass takes again once the claim
   is stale. Each batch's claims carry the time they are made; a batch that
   reclaims nothing (the bucket or the database failing) ends the pass, and
   a pass whose term ends stops at the next copy. The claim reads the index
   `(referenced_at, _id)`, which serves its filter and its order, and the
   ledger's writes are acknowledged by a majority, like the other ledgers'. The two conditional writes close the race with a replay: the
   re-reference requires no claim, and the claim requires the record to be
   still due.
5. **Retention.**
   - The default is the run stream's `MaxAge`, plus the DLQ's `MaxAge`, plus
     one day, read from the NATS configuration the server runs with: nine
     days, with the defaults above.
   - `ITERION_IR_COPY_RETENTION` overrides it. A value shorter than the two
     queue windows starts the server with a warning, not a refusal.
   - `ITERION_IR_COPY_REAPER=off` stops the reaper; the ledger keeps
     recording.
   - Both are operator-grade (`ITERION_IR_COPY_` in `internal/envtrust`'s
     inventory): neither a stored bot var nor a project's dotenv can set
     them.
6. **The copies written before the ledger** are adopted once, by a
   super-admin call made after the deployment that ships the ledger:
   `POST /api/admin/ir-copies/adopt`.
   - It lists `ir/` a page at a time (5,000 objects, resumed with
     `?after=<next>`, so a call answers within a client's timeout), and
     records each content id with `referenced_at` set to its object's
     `LastModified` — now, for an object listed without one, never "due at
     once". It is idempotent and audited, a failed page included
     (`ir_copies.adopted`, `ir_copies.adopt_failed`).
   - Until it runs, those copies stay, as they do today.
   - A replay of a message whose copy has no record adopts the copy when its
     object exists: it records the copy first, then reads the object, so no
     reaper pass can take it between the two.
   - A registered data migration (`pkg/migrate`) was the first idea. The
     migration runner ships dormant in v7 (its step list is empty), and its
     seam reaches the database only, not the bucket: the first step would
     have woken the runner and widened its seam for a one-shot listing.

## Options considered

| | A — ledger (chosen) | B — full listing |
|---|---|---|
| how the reaper finds copies | it reads the due records | each pass lists `ir/`, and keeps the content ids whose `LastModified` is past the retention |
| cost of a pass | proportional to the copies due | today, one to three objects per run ever published (legacy IR, bundle snapshots, frozen programs, copies); once IR moves to the scoped layout, every run object (artefacts, attachments, files) |
| a replay | re-references the copy exactly | cannot extend a copy, since `LastModified` is fixed; refused once the copy is gone |
| new durable state | `ir_copies` and its twin | none |
| copies written before | one migration | handled by the listing itself |

**Why B loses.** B is cheaper to build, needs no migration, and costs nothing
at publication. But it is the less durable of the two:

- runs have no retention, so its listing grows with every run ever published;
- it expires with the scoped layout, which `ir_scope.go` already codes: from
  then on, a pass lists every run object;
- it relies on the object's `LastModified`, which a replay cannot extend.

The operator asked for the most durable approach (2026-12-11). B can still be
reached from A without loss: the content-id filter and the single-object
delete serve both.

**Also set aside:**

- **A sweep driven by the runs**, which would list the
  `<scope>/ir/<run>-bundle-ir-` prefix of each old run.
  - The `runs` collection has no index on `queued_at`.
  - Most old runs have no copy.
  - The ledger is the same idea, made exact.
- **Pruning at republication**, where a publication deletes the run's own
  copies past the retention.
  - It needs no election and no state.
  - But every run would keep its last copy until the run is deleted: a
    reduction of the promise, which the operator declined.

## Consequences

- **Storage.** Offloaded IR is bounded by the publications of the last
  retention window, plus the copies not yet adopted.
- **Publication.** Publishing an oversized IR costs one more Mongo write
  before its PUT. The small-IR path is unchanged.
- **A message that outlives its copy** fails explicitly (`IR_UNLOADABLE`, a
  resumable failure), and a resume publishes a fresh copy. This happens only
  when the re-references that should have kept the copy all failed — logged
  and counted (`iterion_ir_copy_reference_total{outcome="error"}`) — for a
  whole retention, or when the operator sets a retention shorter than the
  queue windows (warned at startup).
- **A new elected loop.** The reaper's lease (`ir-copy-reaper`) joins the
  server's lease registry. Two counters show whether it keeps up:
  - `iterion_ir_copy_reap_total{outcome}`: `reaped`, `refused` (a record
    naming a key that is not its copy's own object, left in place) or
    `error` (retried once the claim is stale);
  - `iterion_ir_copy_reference_total{site, outcome}`: the re-references at a
    park, during a hold and at a replay — `referenced`, `adopted`, `claimed`, `unknown` or
    `error`.
- **Deleting a run** deletes its objects (`DeleteRunIR`) and leaves its
  records, which the reaper forgets once due: its delete finds no object.
- **Docs.**
  - `docs/cloud-deployment.md` documents `ITERION_IR_COPY_RETENTION` and
    `ITERION_IR_COPY_REAPER`, and the queue retention variables name the
    copies they bound.
  - `docs/cloud-admin-guide.md` describes the replay's new refusal and the
    one-shot adoption.

## Witnesses owed

- **Ledger contract**, on both twins:
  - record a copy;
  - claim a due record;
  - refuse a re-reference against a claim;
  - take a stale claim again.
- **Publication:** a publication whose record fails writes no object.
- **Reaper:**
  - deletes a due copy;
  - spares a copy a replay re-referenced, a frozen program
    (`-bundle-program-`) and a bundle snapshot (`-bundle-<digest>`);
  - only one replica reaps.
- **Park:** a park re-references the copy its message names.
- **Replay:**
  - a replay re-references a live copy;
  - a replay of a claimed or reclaimed copy is refused with the resume hint,
    and nothing is re-published;
  - a replay of a copy written before the ledger adopts it.
- **Mutation:** each guard seen red by mutation.
