package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/knowledge"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// The label memory of the issue lane. GitHub's `labeled` event names the
// label it added, so its lane needs no memory. A Forgejo or Gitea hook
// reports a label change as the issue's whole resulting set (`label_updated`,
// `label_cleared`) and never says which labels were added: the added ones
// are the difference against the set the previous issues event of the same
// issue showed, which the server remembers (webhooks.IssueLabelStore) as
// each issues delivery arrives.

const (
	// issueLabelFutureSkew is how far ahead of the server an issue's stamp is
	// still read as a time. A forge's clock drifts by seconds; a stamp years
	// ahead is a clock gone wrong or a forged delivery, and taken for the
	// truth it would make every later change of the issue look older than
	// one already seen — disarming its trigger for good. Such a stamp orders
	// against nothing. Within the skew a forged stamp still shifts the
	// memory's clock ahead, by at most the skew.
	issueLabelFutureSkew = time.Hour
	// issueLabelKeyMaxBytes bounds the key of an issue's memory: a tenant, a
	// webhook, a project path and a subject are a few hundred bytes at most.
	// A longer key is not a path, and is not remembered.
	issueLabelKeyMaxBytes = 1024
	// issueLabelsSetMaxBytes bounds the label names an issue's memory holds.
	// The memory keeps the set three times over — the set, what the last
	// event made the issue gain, what the last change added — and a forge's
	// label names are short (Forgejo and Gitea cap a name at 50 characters).
	// A set this long is no set a forge shows; it would be a signed delivery
	// buying durable storage, and is not remembered.
	issueLabelsSetMaxBytes = 4096
)

// issueLabelChange is what one Forgejo/Gitea issues delivery says about the
// issue's labels, read against the label memory.
type issueLabelChange struct {
	// added names the labels this delivery added, in the issue's label order.
	added []string
	// changed says the delivery is a label change (`label_updated` or
	// `label_cleared`), as opposed to an opening, an edit, a close.
	changed bool
	// firstSight says the delivery is a label change whose issue's labels
	// before it cannot be known: no earlier issues event of the issue was
	// ever remembered, or the memory lost them. Which labels it added is not
	// guessed.
	firstSight bool
	// twinUnknown says the delivery is a label change that another event of
	// the same second showed the resulting set of first, on an issue whose
	// earlier labels were never seen.
	twinUnknown bool
	// stale says the delivery carries the issue as it was before an event
	// already remembered — a late delivery. Its difference against the
	// remembered set would be taken against a newer state, so it adds
	// nothing.
	stale bool
	// setUnchanged says the delivery is a label change that left the issue's
	// labels exactly as its last event showed them: the label event of the
	// issue's creation, a change between two events iterion never received —
	// a removal the forge could not deliver — or one that came and went
	// within the set.
	setUnchanged bool
	// atOpening says the change is the label event of the issue's creation:
	// stamped in the second the issue was created in, and showing a set an
	// event of that second showed. Its label was present when the issue
	// opened — no label gesture.
	atOpening bool
	// seenGone says the delivery is the replay of a change at least one of
	// whose labels a later event showed gone from the issue.
	seenGone bool
	// refused, when set, is the reason the memory could not be used at all;
	// the delivery answers it and launches nothing.
	refused string
}

// forgejoIssueLabels reads one Forgejo/Gitea issues delivery against the
// label memory and brings the memory up to date with it. Every delivery
// that carries the issue's label set is remembered — an opening seeds the
// memory an issue's first label change is diffed against — and a label
// change is additionally told what it added:
//
//   - against the remembered set, normally;
//   - as it added the first time, when its own bytes come back: the forge's
//     replay of a delivery that failed after the memory moved — less any of
//     its labels a later event showed gone from the issue. The lane then
//     decides whether to launch;
//   - as the gain of a non-label event of the same second that showed the
//     change's resulting set first. An issue's creation notifies its labels,
//     its assignees and its milestone in one go, and an API edit of an issue
//     notifies its title, its content, its assignees and its milestone in one
//     request: several events of one second, whose deliveries need not keep
//     their order.
//
// An issue's creation notifies its label change in the opening's own second.
// That change shows the set the opening showed and is no label gesture: its
// row says the label was present at the opening.
//
// A GitHub-shaped payload (an explicit `labeled` action naming its label) is
// taken at its word: it names what it added, whatever forge sent it.
//
// An error means the memory could not be read or written for a label
// change. The caller then refuses it retryably: a label change diffed against
// nothing is a guess, and a memory that silently failed to move makes the
// next change look like it added a label that never left. Any other issues
// event is not refused for the memory: one it cannot feed is not remembered,
// and the log says so — an opening launches or is filtered as if the memory
// did not exist.
func (s *Server) forgejoIssueLabels(ctx context.Context, cfg webhooks.Config, p prforge.ParsedIssue, meta webhookEventMeta, payloadHash string) (issueLabelChange, error) {
	var ch issueLabelChange
	if p.IsLabeled() {
		ch.added = []string{p.LabelName}
	}
	ch.changed = p.IsLabelSetChanged()
	if !ch.changed && !p.HasIssueLabels {
		return ch, nil // neither a label change nor a set to remember
	}
	if s.webhookIssueLabels == nil {
		if ch.changed {
			return ch, errors.New("no label memory is wired to this server")
		}
		return ch, nil
	}
	key := webhooks.IssueLabelsKey(cfg.TenantID, cfg.ID, meta.ProjectPath, meta.SubjectID)
	set := webhooks.NormalizeIssueLabels(p.IssueLabels)
	// What the memory is not asked to hold. A non-label event that cannot be
	// remembered is skipped and said; a label change answers why it launches
	// nothing. Neither is an error: nothing is retried, and nothing is lost
	// that a shorter delivery would have kept.
	if len(key) > issueLabelKeyMaxBytes {
		if ch.changed {
			ch.refused = issueLabelsKeyTooLong
		} else {
			s.warnf("webhooks: %s: an issue's memory key is %d bytes, over the %d remembered: this event is not remembered",
				cfg.Provider, len(key), issueLabelKeyMaxBytes)
		}
		return ch, nil
	}
	if n := issueLabelsBytes(set); n > issueLabelsSetMaxBytes {
		if ch.changed {
			ch.refused = issueLabelsSetTooLong
		} else {
			s.warnf("webhooks: %s/%s %s: the issue's labels are %d bytes, over the %d remembered: this event is not remembered",
				cfg.Provider, meta.ProjectPath, meta.SubjectID, n, issueLabelsSetMaxBytes)
		}
		return ch, nil
	}
	var prev webhooks.IssueLabels
	err := func() error {
		var gerr error
		prev, gerr = s.webhookIssueLabels.Get(ctx, key)
		return gerr
	}()
	switch {
	case err == nil:
	case errors.Is(err, webhooks.ErrNotFound):
	default:
		if ch.changed {
			return ch, fmt.Errorf("read the labels remembered for %s of %s: %w", meta.SubjectID, meta.ProjectPath, err)
		}
		s.warnf("webhooks: %s/%s %s: the label memory could not be read, this event is not remembered (%v)",
			cfg.Provider, meta.ProjectPath, meta.SubjectID, err)
		return ch, nil
	}
	known := err == nil
	now := s.gateNow()
	stamp := forgeIssueStamp(p.UpdatedAt, now)
	// An issue's creation notifies its label change in the same second as
	// its opening: a label change stamped in the issue's creation second and
	// showing a set an event of that second showed is the creation's own.
	atCreation := false
	if created := forgeIssueStamp(p.CreatedAt, now); !created.IsZero() && !stamp.IsZero() {
		atCreation = created.Equal(stamp)
	}
	gain := webhooks.IssueLabelGain{Added: webhooks.AddedIssueLabels(set, prev.Labels), Known: known}
	switch {
	case ch.changed:
		gain.IsChange = true
		switch {
		case !known:
			ch.firstSight = true
		case payloadHash != "" && payloadHash == prev.Change.Hash:
			// The replay of the last change judged: it added what it added
			// then. Only a label change would have replaced it, so the set
			// remembered since is the one it left — unless a later event
			// showed one of its labels gone, its removal never delivered:
			// what the memory no longer holds is not added again. Nothing
			// new is remembered.
			if !prev.Change.Known {
				ch.firstSight = true
			} else {
				for _, l := range prev.Change.Added {
					if slices.Contains(prev.Labels, l) {
						ch.added = append(ch.added, l)
					} else {
						ch.seenGone = true
					}
				}
				ch.setUnchanged = len(ch.added) == 0 && len(set) > 0 && slices.Equal(set, prev.Labels)
			}
			return ch, nil
		case sameSecondTwin(prev, stamp, set):
			// Another event of the same second showed this change's set
			// first: what it made the issue gain is what this change added.
			if !prev.Seen.Known {
				// Which labels the change added cannot be told — and the
				// memory keeps that of the change, so its replay says so too.
				gain.Known = false
				ch.twinUnknown = true
			} else {
				ch.added = append(ch.added, prev.Seen.Added...)
				gain.Added = slices.Clone(prev.Seen.Added)
				ch.setUnchanged = len(ch.added) == 0 && len(set) > 0
			}
		default:
			ch.added = append(ch.added, gain.Added...)
			ch.setUnchanged = len(set) > 0 && slices.Equal(set, prev.Labels)
		}
		// No label change was judged since the memory was seeded, so the set
		// an event of the creation second showed is the opening's own.
		ch.atOpening = ch.setUnchanged && atCreation && !prev.Change.Known
	case p.IsOpened():
		// An issue's opening has no labels before it: its labels were present
		// from the first instant, none was applied. It is known — and the
		// label change the forge sends in the opening's second shows that
		// same set, gaining nothing.
		gain = webhooks.IssueLabelGain{Known: true}
	case sameSecondTwin(prev, stamp, set):
		// A further event of that second shows the same set: it gained
		// nothing by itself, and the change of that second still adds what
		// the first one showed the issue gain — kept, not replaced by an
		// empty difference.
		gain = webhooks.IssueLabelGain{Added: slices.Clone(prev.Seen.Added), Known: prev.Seen.Known}
	}
	if !p.HasIssueLabels {
		return ch, nil // a label change whose payload names no set: nothing to remember
	}
	next := webhooks.IssueLabels{
		ID:             key,
		TenantID:       cfg.TenantID,
		WebhookID:      cfg.ID,
		ProjectPath:    meta.ProjectPath,
		SubjectID:      meta.SubjectID,
		Labels:         set,
		IssueUpdatedAt: stamp,
		SeenAt:         s.gateNow().UTC(),
		Seen:           gain,
		Change:         prev.Change,
	}
	if ch.changed {
		next.Change = webhooks.IssueLabelGain{IsChange: true, Added: gain.Added, Known: gain.Known, Hash: payloadHash}
	}
	accepted, rerr := s.webhookIssueLabels.Remember(ctx, next)
	if rerr != nil {
		if ch.changed {
			return ch, fmt.Errorf("remember the labels of %s of %s: %w", meta.SubjectID, meta.ProjectPath, rerr)
		}
		s.warnf("webhooks: %s/%s %s: the label memory could not be written, this event is not remembered (%v)",
			cfg.Provider, meta.ProjectPath, meta.SubjectID, rerr)
		return ch, nil
	}
	if !accepted {
		// The difference was taken against a newer state: it names nothing.
		ch.stale = true
		ch.added, ch.firstSight, ch.twinUnknown, ch.setUnchanged, ch.atOpening, ch.seenGone = nil, false, false, false, false, false
	}
	return ch, nil
}

// issueLabelsBytes is the total length of a label set's names.
func issueLabelsBytes(set []string) int {
	n := 0
	for _, l := range set {
		n += len(l)
	}
	return n
}

// sameSecondTwin reports whether the last remembered event is the non-label
// twin of a label change stamped in the same second and showing the same
// resulting set: delivered first, it is what the memory keeps.
func sameSecondTwin(prev webhooks.IssueLabels, stamp time.Time, set []string) bool {
	return !prev.Seen.IsChange && !stamp.IsZero() && stamp.Equal(prev.IssueUpdatedAt) && slices.Equal(prev.Labels, set)
}

// forgeIssueStamp is an issue's `updated_at` as an instant, whatever zone the
// forge stamped it in. A stamp that is absent, not RFC 3339, or further
// ahead of now than issueLabelFutureSkew orders nothing (zero): it never
// makes its event stale and never refuses a later one.
func forgeIssueStamp(raw string, now time.Time) time.Time {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil || t.After(now.Add(issueLabelFutureSkew)) {
		return time.Time{}
	}
	return t.UTC()
}

// issueLabelMemoryRefusal is the filtered answer of a Forgejo/Gitea label
// change that names no added label to launch on: nothing starts, and the
// reason on the row says why.
func (s *Server) issueLabelMemoryRefusal(ctx context.Context, w http.ResponseWriter, cfg webhooks.Config, meta webhookEventMeta, payloadHash, srcIP, reason string) {
	s.recordTerminalWebhookDelivery(ctx, cfg, meta, webhooks.StatusFiltered, payloadHash, srcIP, reason)
	writeJSONStatus(w, http.StatusOK, map[string]string{"status": webhooks.StatusFiltered, "reason": reason})
}

// answerUnclaimedLabelChange answers a Forgejo/Gitea label change that names
// no trigger label. It launches nothing; what it says depends on what is
// already known about it — the claim a lane made for these very bytes (the
// replay of a change that is no longer the issue's last one), else why
// nothing can be told (the memory), else that it added nothing the webhook
// triggers on. A label change that adds no trigger label is a repo's
// ordinary traffic and is not logged; a memory that could not answer is.
func (s *Server) answerUnclaimedLabelChange(ctx context.Context, w http.ResponseWriter, cfg webhooks.Config,
	p prforge.ParsedIssue, meta webhookEventMeta, change issueLabelChange, payloadHash, srcIP string) {
	if s.answerReplayedLabelChange(ctx, w, cfg, p, meta, payloadHash, srcIP) {
		return
	}
	// An unknown past only matters when the issue carries a trigger label:
	// a change that touches none of them adds none, known or not.
	triggerLabel := webhooks.FirstMatchingLabel(cfg.LabelAllowlist, p.IssueLabels) != ""
	reason := issueLabelsNoTrigger
	switch {
	case change.twinUnknown && triggerLabel:
		reason = issueLabelsTwinUnknown
	case change.firstSight && triggerLabel:
		reason = issueLabelsFirstSight
	case change.stale:
		reason = issueLabelsStale
	case change.seenGone && triggerLabel:
		reason = issueLabelsSeenGone
	case change.setUnchanged && triggerLabel:
		reason = issueLabelsSetUnchanged
		if cfg.AutoImplementOnOpen && change.atOpening {
			reason = issueLabelsAtOpening
		}
	}
	// The label event of a creation the opening already launched is ordinary
	// traffic: its row says what it was, and the log says nothing.
	if reason != issueLabelsNoTrigger && reason != issueLabelsAtOpening {
		s.warnf("webhooks: %s/%s %s: %s", cfg.Provider, meta.ProjectPath, meta.SubjectID, reason)
	}
	s.issueLabelMemoryRefusal(ctx, w, cfg, meta, payloadHash, srcIP, reason)
}

// answerReplayedLabelChange answers a label change a lane already holds the
// claim for — made for these very bytes, which a Forgejo/Gitea replay repeats
// — with that lane's own answer to a redelivery: the duplicate naming the
// claim, or the card carded for it. It serves the replay of a change that is
// no longer the issue's last one: the replay of the last one names the
// labels it added and takes the lane itself. It reads only the legacy lane's
// chains: once the integration routes by subscription the claim sits under a
// bot-scoped chain, which this does not walk.
func (s *Server) answerReplayedLabelChange(ctx context.Context, w http.ResponseWriter, cfg webhooks.Config,
	p prforge.ParsedIssue, meta webhookEventMeta, payloadHash, srcIP string) bool {
	if s.webhookDeliveries == nil {
		return false // the launch tail answers "webhooks unavailable" itself
	}
	board := s.cfg.CloudBoardFor != nil && s.cfg.CloudBoardCoordinator != nil
	// byRow answers from a Delivery row that answers the event, with each
	// lane's own bytes: the direct lane's duplicate, and — on the carded lane,
	// where a row is an absorption — the carded answer naming it.
	byRow := func(row *webhooks.Delivery) {
		s.markWebhookOutcome(cfg.Provider, webhooks.StatusDuplicate)
		if board {
			writeJSONStatus(w, http.StatusOK, map[string]string{"status": "carded", "bot": row.BotID, "delivery_id": row.ID})
			return
		}
		writeJSONStatus(w, http.StatusOK, map[string]string{
			"status": webhooks.StatusDuplicate, "run_id": row.RunID, "delivery_id": row.ID,
		})
	}
	d := forgejoIssueDelivery(cfg, p, nil)
	for _, label := range d.Labels {
		if !webhooks.MatchLabel(cfg.LabelAllowlist, label) {
			continue
		}
		lane := newIssueTriggerLane(p.ProjectPath, meta.SubjectID, label)
		if lane == nil {
			continue
		}
		rd := laneRead{
			Lane:  lane,
			Bases: []string{knowledge.ChecksumHex([]byte(d.legacyBaseString(cfg, label)))},
			Board: board,
		}
		verdict, err := s.readTriggerLane(ctx, cfg, rd, laneEvent{PayloadHash: payloadHash})
		if err != nil {
			s.laneUnavailable(ctx, w, cfg, meta, payloadHash, srcIP, err)
			return true
		}
		ev := laneEvent{PayloadHash: payloadHash}
		switch {
		case verdict.answered != nil && !verdict.absorb:
			// The absorption recorded for this event, or its claim in the
			// other mode's store.
			byRow(verdict.answered)
			return true
		case verdict.card != nil && !verdict.absorb:
			s.markWebhookOutcome(cfg.Provider, webhooks.StatusDuplicate)
			writeJSONStatus(w, http.StatusOK, map[string]string{
				"status": "carded", "bot": verdict.card.Bot, "card_id": verdict.card.ID,
			})
			return true
		case verdict.answered == nil && verdict.card == nil && verdict.nextKey != "":
			// The lane hands the tail the key of this event's own claim when
			// it meets it again (walkPrimaryChain); here there is no tail, so
			// the claim is read under that key.
			row, rerr := s.webhookDeliveries.GetByIdempotencyKey(ctx, verdict.nextKey)
			if rerr == nil && ev.claimedBy(row) {
				byRow(&row)
				return true
			}
			if rerr != nil && !errors.Is(rerr, webhooks.ErrNotFound) {
				s.laneUnavailable(ctx, w, cfg, meta, payloadHash, srcIP, fmt.Errorf("read the claim of a replayed label change: %w", rerr))
				return true
			}
		}
	}
	return false
}

const (
	// issueLabelsNoTrigger is the reason of a label change that added no
	// label the webhook triggers on.
	issueLabelsNoTrigger = "label change added no trigger label"
	// issueLabelsFirstSight is the reason of a label change on an issue no
	// earlier issues event was remembered for.
	issueLabelsFirstSight = "label change on an issue whose previous labels are unknown (its first issues event seen here): nothing launched — remove and re-apply the label to trigger"
	// issueLabelsTwinUnknown is the reason of a label change that another
	// event of the same second showed the resulting set of first, on an
	// issue whose earlier labels were never seen.
	issueLabelsTwinUnknown = "label change whose resulting labels an event of the same second showed first, on an issue whose previous labels are unknown: nothing launched — remove and re-apply the label to trigger"
	// issueLabelsSetUnchanged is the reason of a label change that left the
	// issue's labels as its last event showed them while they carry a
	// trigger label: the change that follows an opening with the label, or a
	// re-application whose removal was never delivered.
	issueLabelsSetUnchanged = "label change left the issue's labels as its last event seen here — a label already present at the opening, or a removal that was never delivered: remove and re-apply the trigger label to launch"
	// issueLabelsAtOpening is the reason of the label event of an issue's
	// creation on a webhook whose zero-touch lane launched the opening: the
	// label was present when the issue opened, and there is nothing to do.
	issueLabelsAtOpening = "label change of the issue's creation: the label was present when the issue opened, and the opening is this webhook's trigger — no label gesture"
	// issueLabelsSeenGone is the reason of the replay of a label change a
	// later event showed at least one label gone from the issue.
	issueLabelsSeenGone = "label change replayed after a later event showed its label gone from the issue (its removal was never delivered): nothing launched"
	// issueLabelsStale is the reason of a label change older than an event
	// already remembered for its issue.
	issueLabelsStale = "label change older than an event already seen for this issue: nothing launched"
	// issueLabelsKeyTooLong is the reason of a label change whose issue
	// names a project or a subject too long to be remembered.
	issueLabelsKeyTooLong = "label change on an issue whose project or number is too long to be remembered: nothing launched"
	// issueLabelsSetTooLong is the reason of a label change whose label set
	// is too long to be remembered.
	issueLabelsSetTooLong = "label change on an issue whose labels are too long to be remembered: nothing launched"
	// issueLabelsUnavailable names a label memory that could not be read or
	// written, in the retryable refusal's audit row.
	issueLabelsUnavailable = "label memory unavailable: "
)
