package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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

// issueLabelChange is what one Forgejo/Gitea issues delivery says about the
// issue's labels, read against the label memory.
type issueLabelChange struct {
	// added names the labels this delivery added, in the issue's label order.
	added []string
	// changed says the delivery is a label change (`label_updated` or
	// `label_cleared`), as opposed to an opening, an edit, a close.
	changed bool
	// firstSight says the delivery is a label change and no earlier issues
	// event of this issue was ever remembered: which labels it added cannot
	// be known, and is not guessed.
	firstSight bool
	// stale says the delivery carries the issue as it was before an event
	// already remembered — a late or replayed delivery. Its difference
	// would be taken against a newer state, so it adds nothing.
	stale bool
}

// forgejoIssueLabels reads one Forgejo/Gitea issues delivery against the
// label memory and brings the memory up to date with it. Every delivery
// that carries the issue's label set is remembered — an opening seeds the
// memory an issue's first label change is diffed against — and a label
// change is additionally told what it added.
//
// A GitHub-shaped payload (an explicit `labeled` action naming its label) is
// taken at its word: it names what it added, whatever forge sent it.
//
// An error means the memory could not be read or written. The caller then
// refuses the delivery retryably: a label change diffed against nothing is a
// guess, and a memory that silently failed to move makes the next change
// look like it added a label that never left.
func (s *Server) forgejoIssueLabels(ctx context.Context, cfg webhooks.Config, p prforge.ParsedIssue, meta webhookEventMeta) (issueLabelChange, error) {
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
	if ch.changed {
		prev, err := s.webhookIssueLabels.Get(ctx, key)
		switch {
		case err == nil:
			ch.added = append(ch.added, webhooks.AddedIssueLabels(p.IssueLabels, prev.Labels)...)
		case errors.Is(err, webhooks.ErrNotFound):
			ch.firstSight = true
		default:
			return ch, fmt.Errorf("read the labels remembered for %s of %s: %w", meta.SubjectID, meta.ProjectPath, err)
		}
	}
	if !p.HasIssueLabels {
		return ch, nil // a label change whose payload names no set: nothing to remember
	}
	accepted, err := s.webhookIssueLabels.Remember(ctx, webhooks.IssueLabels{
		ID:             key,
		TenantID:       cfg.TenantID,
		WebhookID:      cfg.ID,
		ProjectPath:    meta.ProjectPath,
		SubjectID:      meta.SubjectID,
		Labels:         webhooks.NormalizeIssueLabels(p.IssueLabels),
		IssueUpdatedAt: forgeIssueStamp(p.UpdatedAt),
		SeenAt:         time.Now().UTC(),
	})
	if err != nil {
		return ch, fmt.Errorf("remember the labels of %s of %s: %w", meta.SubjectID, meta.ProjectPath, err)
	}
	ch.stale = !accepted
	if ch.stale {
		// The difference was taken against a newer state: it names nothing.
		ch.added = nil
	}
	return ch, nil
}

// forgeIssueStamp is an issue's `updated_at` as an instant, whatever zone the
// forge stamped it in. A stamp that is absent or not RFC 3339 orders nothing
// (zero): it never makes its event stale and never refuses a later one.
func forgeIssueStamp(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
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
// already known about it — the claim a lane made for these very bytes (its
// redelivery), else why nothing can be told (the memory), else that it added
// nothing the webhook triggers on. A label change that adds no trigger label
// is a repo's ordinary traffic and is not logged; a memory that could not
// answer is.
func (s *Server) answerUnclaimedLabelChange(ctx context.Context, w http.ResponseWriter, cfg webhooks.Config,
	p prforge.ParsedIssue, meta webhookEventMeta, change issueLabelChange, payloadHash, srcIP string) {
	if s.answerReplayedLabelChange(ctx, w, cfg, p, meta, payloadHash, srcIP) {
		return
	}
	reason := issueLabelsNoTrigger
	// An unknown past only matters when the issue carries a trigger label:
	// a first-sight change that touches none of them adds none, known or not.
	unknownPast := change.firstSight && webhooks.FirstMatchingLabel(cfg.LabelAllowlist, p.IssueLabels) != ""
	switch {
	case unknownPast:
		reason = issueLabelsFirstSight
	case change.stale:
		reason = issueLabelsStale
	}
	if reason != issueLabelsNoTrigger {
		s.warnf("webhooks: %s/%s %s: %s", cfg.Provider, meta.ProjectPath, meta.SubjectID, reason)
	}
	s.issueLabelMemoryRefusal(ctx, w, cfg, meta, payloadHash, srcIP, reason)
}

// answerReplayedLabelChange answers a label change a lane already holds the
// claim for — made for these very bytes, which a Forgejo/Gitea replay repeats
// — with that lane's own answer to a redelivery: the duplicate naming the
// claim, or the card carded for it. It keeps the first promise of the trigger
// lane on a forge whose deliveries are known by their bytes, and reads only
// the legacy lane's chains: once the integration routes by subscription the
// claim sits under a bot-scoped chain, which this does not walk.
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
	// issueLabelsStale is the reason of a label change older than an event
	// already remembered for its issue.
	issueLabelsStale = "label change older than an event already seen for this issue: nothing launched"
	// issueLabelsUnavailable names a label memory that could not be read or
	// written, in the retryable refusal's audit row.
	issueLabelsUnavailable = "label memory unavailable: "
)
