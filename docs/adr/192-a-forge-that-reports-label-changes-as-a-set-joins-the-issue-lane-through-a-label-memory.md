# ADR-192 — A forge that reports a label change as a whole label set joins the issue lane through a label memory, and its events are known by their bytes

- **Status**: Accepted — the operator chose it on 2026-12-18, between four roads put to it for #3387; implemented in the change that adds this record.
- **Amends**: [ADR-170](170-an-issue-trigger-is-a-re-armable-lane.md) — its §2 (how an event is known) and the "not decided here" item #3387
- **Date**: 2026-12-18
- **Deciders**: jo (the arbitration), Claude (the design and the implementation)
- **Relates to**: [ADR-172](172-a-forge-delivery-is-routed-by-the-subscriptions-its-integration-projects.md) (the spine router the lane now feeds from a third forge) · [ADR-049](049-forge-as-interchangeable-substrate.md) (GitHub/GitLab parity)
- **Serves**: [#3387](https://github.com/iterion-cloud/iterion/issues/3387) — the arbitration D25 of 2026-11-24 (route Forgejo's label events in the shared issue lane)

## Context

ADR-170 left one thing open: "Forgejo has no issue-label trigger; when it gets one, it joins this lane." The lane was built for two ways of saying which label an event added — GitHub's `labeled` event, which names the label, and GitLab's `Issue Hook`, which sends the before/after pair. The ticket, and the arbitration that chose to route rather than unsubscribe, assumed Forgejo sends what GitHub sends. The forges' sources say otherwise (Forgejo 18.0 stable, `54da0885`; Gitea main, `f91aeb05`; read on 2026-12-18):

- **There is no `labeled` action, and there never was** (none between Gitea 1.9 and today). A label change is one `label_updated` event — `label_cleared` when the last label was removed at once — whose payload carries the issue and nothing else: `IssuePayload{Action, Index, Issue, Repository, Sender}`. `Issue.Labels` is the resulting set. No field names the labels that were added or removed.
- **It is delivered under another subscription.** The event type is `issue_label`: a hook delivers it only when `HasIssuesLabelEvent` holds, i.e. when it subscribes `issue_label` or everything. The header value is `issues` for the opening and for every label change alike. The hook iterion provisioned subscribed `issues`, so it never heard of a label.
- **The delivery id names the delivery task, not the event.** A manual replay is `ReplayHookTask`: it copies the task's payload into a new one, and `CreateHookTask` mints a new UUID. Same bytes, new `X-Forgejo-Delivery`. ADR-170's premise — "the forge's own delivery id, which every redelivery carries again" — does not hold there.
- **A label change moves the issue's `updated_at`**, because the change is recorded as a comment (`UpdateIssueCols(…, "updated_unix")`), at second precision, in the instance's own zone.

So two questions have no answer in the payload: which labels did this event add, and is this delivery the same event as an earlier one.

The operator's constraint frames the decision: the trigger must work on a real forge, and it must never launch blind. On 2026-12-18 four roads were put to the operator. Wiring the GitHub shape alone would leave a real forge inert. Treating a first label event as "every trigger label present was added" would start a bot on the first unrelated label edit of every old issue that carries the trigger label — and on every label, with an empty allowlist. The operator chose the real forge, never blind.

## Decision

### 1. One handler serves one wire shape

`handlePRForgeIssues` handles the `issues` deliveries of GitHub and of Forgejo/Gitea: the same gates (label allowlist, hold labels, event and project allowlists), the same launch vars, the same spine router (ADR-172), the same trigger lane (ADR-170). A Forgejo issue's lane is keyed `fj|issue|`, by project path as GitHub's is; a spine target's bot-scoped chains and a rollback's reads derive from the same string (`legacyBaseString`). GitHub's and GitLab's answers, keys and card labels are the bytes they were before: the recorded legacy contract pins them.

### 2. The labels an event added are a difference against a remembered set

The server keeps a **label memory**: per issue under one webhook, the label set the forge last showed and the issue's `updated_at` at that event (`webhooks.IssueLabelStore`, a memory twin and a Mongo twin, one small document per issue, never expiring).

- Every `issues` delivery that carries the issue's label set and passes the webhook's event and project allowlists is remembered — the opening, an edit, a close, and each label change. An issue opened while the hook was installed is known before its first label change. The memory also keeps what the last event made the issue gain, and the last label change judged: the labels it added and the hash of its body.
- The added labels are the difference, in the issue's own order, between the set a label change shows and the remembered one. `label_cleared` adds nothing and empties the memory.
- A record is replaced only by an event whose `updated_at` is not older than the remembered one, compared as instants. A late delivery carries the issue as it was: remembered over a newer event, it would make a later change look like it added a label that never left. It moves nothing, and adds nothing. A stamp further ahead of the server than an hour is not read as a time — a clock gone wrong, or a forged delivery, would otherwise make every later change of the issue look older than one already seen.
- A delivery whose bytes are those of the last label change judged is its replay, and adds what that change added: Forgejo and Gitea redeliver nothing by themselves (a task is marked delivered before it is sent), so their manual replay is the retry a failed delivery waits for.
- When another event of the same second shows a change's resulting set first — the forge's edit form saves labels, assignees and milestone in one request, and its deliveries need not keep their order — the change adds what that event made the issue gain.
- The key of an issue's memory is bounded: a project path or a subject that makes it over 1024 bytes is not remembered, and the label change says so.
- A payload that names its label the way GitHub does (`labeled`, `.label`) is taken at its word, whatever forge sent it.

### 3. Never blind

- A label change on an issue no earlier issues event was remembered for **launches nothing** and says why: its previous labels are unknown, so which label it added cannot be known. The event is still remembered: the removal and the re-application that follow are a known pair, and the re-application launches.
- A label memory that cannot be read or written refuses the label change with `503` and a `launch_error` row, before anything is metered (ADR-170 §3). Any other issues event is not refused for the memory: one it cannot feed is not remembered, and the log says so — an opening launches or is filtered as if the memory did not exist.
- A label change that leaves the labels as the last event showed them, a trigger label among them, launches nothing and says what to do: the label was already there — at the opening, or through a removal whose delivery never arrived.
- A label present when the issue opens is not a label gesture. Without `auto_implement_on_open` the opening and the label change the forge sends right after it launch nothing, as on GitHub; with it, the opening is the trigger (the `opened` lane) and the label applied later is a trigger of its own.

### 4. An event is known by its bytes when the forge's delivery id names the task

`forgeDeliveryID` reads no id for Forgejo and Gitea. Their events are known by the SHA-256 of their body: a replay repeats it, and a second application of a label does not (`updated_at` moved). The lane's promises hold unchanged — a replay is one event whatever id it carries, and launches once.

A label change that adds no trigger label is not a trigger, so it never reaches a lane by itself. It is answered `200 filtered` with the reason it added nothing, or that the memory could not answer — unless a lane holds the claim made for these very bytes: the replay of a change that is no longer the issue's last one is answered with that lane's own answer to a redelivery (the duplicate on the direct lane, the carded answer on the board lane).

### 6. What the first adversarial round changed

An adversarial round on this change (2026-12-19) found four defects in the memory as first written; the decision above states the result, not the first draft.

- **A replay was inert after a failure.** The memory moved before the tail, so the replay of a delivery that failed afterwards showed the set it already held, added nothing, and launched nothing — on a forge whose manual replay is the only redelivery. The memory now keeps the last change judged (§2), and a replay takes the lane.
- **One forged delivery disarmed an issue.** A label change stamped in the year 9999 made every later real change look older than one already seen, for good — and it was remembered even for a project the webhook refuses. A stamp too far ahead is not a time, and the allowlists come before the memory.
- **Another event of the same second swallowed the change.** Delivered first, it was what the memory kept, and the change added nothing. The change now adds what that event made the issue gain; when that event was itself a first sight, nothing is guessed and the row says why.
- **The memory row was unbounded.** A signed delivery naming a huge project bought durable storage; the key is bounded.

### 5. The hook subscribes both

`issue_labeled` maps to `issues` **and** `issue_label` on Forgejo. A hand-created Forgejo/Gitea webhook needs *Issue label* ticked beside *Issues* for the label trigger.

## Consequences

- A label applied to a Forgejo or Gitea issue launches the bot, re-launches once the previous run ended, and never launches twice for one event. The lane's redelivery, re-application, absorption, supersede, no-run-claim, in-order race and unreadable-lane witnesses run on `forgejo` beside `github` and `gitlab`; the rest of its matrix is bound to a wire shape Forgejo does not have (delivery ids, resends whose bytes move).
- A webhook created by hand or through the API, with no `event_allowlist`, admits `issues` — as a zero-config GitHub webhook does. Behind a Forgejo/Gitea hook that already subscribes `issue_label`, it starts launching on labels when this record ships: on any label while `label_allowlist` is empty. Narrow `label_allowlist`, or remove `issues` from `event_allowlist`, first.
- One durable collection is added (`webhook_issue_labels`). It grows with the issues a webhook has seen, one small document each; it never expires on its own and the org purge sweeps it with the rest of a team's data.
- An integration provisioned before this record keeps its hook's event list — and so hears of no label — until its next provision that changes the bot set. There was no working Forgejo label trigger to migrate.
- `forgeIssueDelivery.event` names a no-id event by its body hash, as its contract always said; GitHub and GitLab deliveries carry an id, so their event ids do not move.

## Alternatives rejected

- **Wire the GitHub shape and stop there.** Fast, and inert on a real forge: no `labeled` event arrives, ever.
- **At a first sight, treat every trigger label present as added.** No friction on a fresh repository; on any repository with a history, the first unrelated label edit of each old issue carrying the trigger label starts a bot. With an empty label allowlist it starts one on the first label change of every old issue.
- **Stop subscribing `issues` on Forgejo and document the gap** (the triage recommendation the arbitration overruled).
- **Read the forge's issue timeline for the labels a change added.** Authoritative and stateless, but it rests on an undocumented encoding of "label added" inside timeline comments, costs an authenticated call per label event, and needs the forge up for a decision the payload can support.
- **Read `X-Forgejo-Delivery` as an event id.** A manual replay would be a fresh event and launch again.
- **Remember the set on delivery audit rows.** They expire after 90 days: an issue quiet for a season would be a first sight again.
- **Keep a "label left" marker per issue and label in the idempotency-key space.** It turns audit rows into a key-value store, and expires with them.

## Assumed limits (stated in `docs/webhooks.md`)

- The first label change ever seen for an issue that predates the hook launches nothing, even when it applies the trigger label: remove and re-apply it. One gesture, once per issue.
- Two label changes stamped in the same second are remembered in arrival order. A label removed and applied again within one second is read as its first application's replay, as on GitHub.
- A forged stamp less than an hour ahead of the server is read as a time: it makes the issue's real changes look older than an event already seen for at most that hour.
- The memory assumes every delivery arrived. One that iterion never received — refused before the handler, or lost in an outage; neither forge redelivers by itself — leaves it on an older set: a removal lost that way makes the re-application read as no change (the row says to remove and re-apply), a lost opening makes the first label change a first sight.
- The replay of a change that is no longer the issue's last one answers `200 filtered` on an integration whose issues lane routes by subscription: its claim sits under a bot-scoped chain that replay's answer does not walk. It launches nothing all the same; the replay of the last change takes the lane itself.
- Two deliveries of one issue handled at once: the older, judged after the newer is remembered, adds nothing — its label is already gone.
- A label renamed on the forge into a trigger label's name launches on the issue's next label change. On GitHub a rename emits no issue event.

## Not decided here

- Removing the first-sight gesture: a backfill of the open issues' labels at provision time, or a first-sight resolution through the forge's timeline.
- Walking the bot-scoped chains in the replay answer.
- Refreshing a provisioned hook whose event list the event map changed, on a no-op re-provision.
- A retention backstop for the memory of a webhook that is deleted: its records stay until the team's purge. Not now; the trigger is a webhook that has seen enough issues for it to show.

## Witnesses this record owes

`pkg/server/webhooks_forgejo_issues_test.go`: `TestForgejoIssues_TheFirstLabelAddedLaunches`, `TestForgejoIssues_OpenedWithTheLabelIsNoLabelGesture`, `TestForgejoIssues_OpenedWithTheLabelUnderTheZeroTouchLane`, `TestForgejoIssues_RemovedThenAppliedAgainLaunchesAgainOnceTheRunEnded`, `TestForgejoIssues_AnUnrelatedLabelChangeLaunchesNothing`, `TestForgejoIssues_TwoTriggerLabelsAddedAtOnce`, `TestForgejoIssues_AFirstSightLabelChangeIsNeverGuessed`, `TestForgejoIssues_ALateLabelChangeAddsNothing`, `TestForgejoIssues_AnUnreadableLabelMemoryRefusesRetryably`, `TestForgejoIssues_BoardLaneCardsOncePerApplication`, `TestForgejoIssues_TheSameLabelChangeDeliveredTwiceAtOnceLaunchesOnce`, `TestTriggerLane_ForgejoAReplayIsOneEventWhateverItsDeliveryID`, `TestSpineIssueLabel_ForgejoRoutesBySubscription`; of the first adversarial round: `TestTriggerLane_AReplayAfterAFailedDeliveryLaunchesOnce`, `TestForgejoIssues_AForgedFutureStampDoesNotDisarmTheTrigger`, `TestForgejoIssues_ARefusedProjectWritesNoLabelMemory`, `TestForgejoIssues_ANonLabelEventOfTheSameSecondDoesNotSwallowTheTrigger`, `TestForgejoIssues_ASameSecondTwinOnAnUnknownIssueIsNeverGuessed`, `TestForgejoIssues_AKeyTooLongIsNotRemembered`, `TestForgejoIssueLabels_AReplayAddsWhatTheChangeAdded`, `TestForgejoIssueLabels_OnlyASameSecondTwinLendsItsGain`. The lane's own matrix (`pkg/server/webhooks_trigger_lane_test.go`) runs its promises on `forgejo` beside `github` and `gitlab`; `pkg/server/forge_issue_labels_test.go` and `pkg/webhooks/issue_labels_test.go` witness the memory and its two store twins; `TestIssueLabeled_LegacyRouting_ByteIdentical` is the non-regression of the two older forges.
