---
name: notify-webhooks
description: feed-watch delivery mechanics — Mattermost/Slack incoming-webhook payloads, Matrix (Tchap) room events, the webhooks secret map, dry-run, partial-failure semantics, troubleshooting a digest that did not arrive.
---

# Webhook delivery (deterministic notify step)

The digest is delivered by a tool node (no LLM): one HTTP POST per
configured sink to a Mattermost/Slack **incoming webhook**. Payload:

```json
{"text": "<message_markdown>", "channel": "#veille", "username": "Vigie", "icon_emoji": ":telescope:"}
```

- Mattermost accepts Slack-compatible incoming webhooks natively;
  `channel` override must be enabled on the Mattermost integration.

## Matrix rooms (Tchap)

Tchap has no incoming webhook and no service account: a bot is an
ordinary account (its email prefixed `bot-`, renewed by email like any
other) whose access token posts through the Matrix Client-Server API.
A sink whose `webhooks` entry is
`{"type": "matrix", "homeserver": URL, "access_token": TOKEN}` and
which names a room id (`"room": "!opaque:server"`, or `"!opaque"` for a
room of version 12 and later) gets one `m.room.message` per message:

```
PUT {homeserver}/_matrix/client/v3/rooms/{room}/send/m.room.message/{txnId}
Authorization: Bearer <token>
{"msgtype": "m.text", "body": "<markdown>", "format": "org.matrix.custom.html", "formatted_body": "<html>", "m.mentions": {} }
```

- **The room is unencrypted.** The bot holds no end-to-end keys; on
  Tchap create a « Salon public » or « Salon privé » (non chiffré), never
  the default « Salon privé sécurisé ». The bot account must have
  joined the room (invite it, then join).
- **One token, reused.** Obtained once by logging the bot account in
  (its own device); logging that device out revokes it. Tchap asks
  bots never to log in per call. A token outside the bearer-token
  alphabet (a pasted line break) is refused without being printed.
- **https only.** A plain-http homeserver is refused, since the token
  would travel in clear; loopback (`127.0.0.1`, `localhost`, `[::1]`)
  is admitted, and `FEED_WATCH_MATRIX_ALLOW_HTTP=1` admits any on a
  trusted network.
- **One rendering, vetted on its output.** The digest markdown is
  converted once (headings, paragraphs, lists — a numbered one keeps its
  first number —, bold, italic, code, links, quotes folded to one level,
  rules), every piece of text escaped: no raw HTML reaches the room. The
  node then reads back what it emitted and refuses the digest before
  anything is sent (`Matrix rendering REFUSED`) unless every link is a
  plain ASCII URL (non-ASCII percent-encoded, so the browser reads
  exactly that host) whose host — and the host of any URL nested in it,
  as in an archive link — is in the set `verify_message` allowed (item
  hosts, hosts nested in item URLs, the static references) or the run
  footer's own — the whole authority of every scheme in it a plain host,
  no other link start nested in it — and no text the room shows holds a
  link start a client could act on: any `scheme://` followed by an
  address, `mailto:`-like schemes, a slashless `https:` followed by
  anything but a blank, `:` or a short ASCII port number, a control
  character — code
  included. A link labelled with its own address shows that address.
  Refused, the queue is kept and the next digest is written anew.
- **The body is that rendering's text**, not the markdown: each link's
  address is written out between blanks, so a client without HTML (or a
  notification) shows the same links and no linkifier can glue anything
  to them.
- **No mentions.** The event carries an empty `m.mentions`: a member's
  display name or `@room` in a digest pings nobody.
- **Provenance** rides a `<details>` fold in the last message's HTML
  (Matrix has no Blocks); the run link stays in the text.
- **Pacing and retries** — one call per second, counted from the end
  of the previous call (`FEED_WATCH_MATRIX_PACE_SECS` overrides it,
  read only when a Matrix sink posts); a 429 waits the advertised
  `retry_after_ms`, else the `Retry-After` header (at most 3 times,
  30 s each), a 5xx or a network error is retried once. Every retry reuses the message's
  transaction id, which is derived from the run, so the homeserver
  drops a duplicate instead of posting it twice — a resumed run that
  replays a part is deduplicated the same way.
- **Size** — an event is capped at 64 KiB; a message whose event would
  exceed 60000 bytes fails the run BEFORE anything is sent. Lower the
  sink's `max_chars`.
- `username`/`icon_emoji`/`channel` never apply to a Matrix sink.

## Long digests are SPLIT, not cut

A digest above a sink's per-message budget is posted as **consecutive
messages**, each ending with a `_(i/n)_` marker. The channel is the
digest's only audience: pointing its readers at "the run artifacts" for
the missing half points them somewhere they cannot go.

- **Budget** — `max_message_chars` (var, default 14000: under
  Mattermost's own 16383-char post limit). A sink may override it with
  its own `max_chars` (a Slack channel wants less), and each sink is
  split to its own budget.
- **Boundaries** — blank-line blocks first, then lines, then a hard cut
  as a last resort. A digest entry is one line, so no entry and no link
  is ever broken in two. A section heading that would close a message
  travels to the next one instead, where its items are.
- **Ceiling** — `max_messages` (var, default 5, `0` = none) bounds one
  digest. It is reached only by an abnormal synthesis; the last message
  then carries the truncation notice, which is the only case left where
  a digest is cut at all.
- Incoming webhooks return no post id, so the parts **cannot** be
  threaded. They are ordinary consecutive posts; ordering comes from
  sequential blocking POSTs plus a 0.3s pause between parts (two posts
  created in the same millisecond can render out of order).
- A digest that fits is one message with **no marker** — unchanged.

## Resolution chain

`config sinks[].webhook` (a NAME) → looked up in the `webhooks` secret
(JSON map name → URL or Matrix object, mounted read-only as a file). A name missing
from the map fails the run loudly, listing the missing names. URLs
never appear in the repo, in prompts, or in logs.

## Failure semantics (by design)

- **dry_run=true** — payloads printed, nothing posted, run succeeds —
  except that a Matrix sink still vets its links: a digest it would
  refuse fails the dry run too, which is the point of trying it.
  The queue is NOT consumed and nothing is archived (only a delivered
  digest reaches commit_state), so the next real digest still sees
  every item.
- **no sinks configured** — not an error; the digest stays in the run
  artifacts (report-only mode). Queue kept, same rule.
- **partial failure WITHIN a sink** (parts 1–2 of 3 delivered) — that
  sink stops there: posting part 3 over a missing part 2 leaves a hole
  no reader can detect. It does not count in `delivered`, which means
  *sinks that got the whole digest*.
- **partial failure** (a sink did not get the digest whole — some parts
  refused, or one sink of several down) — the run **FAILS**
  (failed_resumable) and the queue is **not** consumed, so the digest
  replays in full next run. The replay may duplicate what already
  landed on a healthy sink; that is the deliberate trade — a duplicate
  is recoverable, a digest dropped from the queue is not.
- **total failure** (not one POST accepted, anywhere) — same: the run
  FAILS, nothing is consumed, `iterion resume` re-attempts delivery.

`posted` is the **queue-consumption signal**, not "something went out":
it takes the `notify -> commit_state when posted` edge, and commit_state
clears the digested snapshots from `pending.jsonl`. So it is true only
when EVERY sink received the whole digest. Anything less raises, loudly,
naming the sinks and parts that failed — the alternative is a run that
ends green having permanently dropped what it never delivered.

## Troubleshooting a missing digest

1. `iterion report --run-id <id>` → check the `notify` node output:
   `delivered` (sinks that got it whole), `parts` (messages the digest
   occupies), `posts` (POSTs accepted), `targets`, `summary` (failures
   are spelled out, part by part).
2. Queue was empty? A digest with nothing pending ends at
   `load_pending` (`has_items=false`) — by design, no empty digests.
3. Webhook 4xx: URL revoked/wrong (`iterion secret set webhooks …`
   again), or the channel override is not permitted by the Mattermost
   integration settings.
4. Webhook 404 on ONE sink while its siblings deliver: the channel is
   gone under that name. `channel` matches a Mattermost channel's URL
   handle, not its display name — renaming the handle silently breaks
   every sink pointing at the old one, and renaming only the display
   name changes nothing. Retarget the sinks in the config.
5. Matrix sink: `M_UNKNOWN_TOKEN` — the bot's session was logged out or
   expired: log the bot account in again and replace `access_token` in
   the `webhooks` entry. `M_FORBIDDEN` — the bot is not a member of the
   room (invite it and have it join) or may not send there.
   `M_NOT_FOUND` — the room id is wrong. `ORG_MATRIX_EXPIRED_ACCOUNT`
   — the bot account expired (Tchap renews accounts by email): renew
   it from the email sent to its address. The token is never printed;
   the error names the errcode and the remedy.
6. Matrix sink: `Matrix rendering REFUSED -- the link '…'` — the
   digest carried a link the room would have reached outside the item
   hosts (or an ambiguous one: userinfo, backslash, a host in another
   script, a domain glued to a link). Nothing was sent; the next digest
   is synthesized again from the same queue.
7. The digest itself is always recoverable from the run artifacts
   (`synthesize` output) and `<state_dir>/<category>/digests/*.md`.
