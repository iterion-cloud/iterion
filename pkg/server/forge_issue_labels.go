package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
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
// are the difference against the set the issue carried when the change's
// second started, which the server remembers (webhooks.IssueLabelStore) as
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
	// issueLabelsSetMaxBytes bounds the labels an issue's memory holds, as
	// stored: each name and what its document spends on it
	// (issueLabelStoredOverhead). Every set the memory keeps is drawn from
	// the labels of one second, which this bounds — the issue's labels, where
	// the second started, what its changes were credited with, what it
	// showed gone, what the last event and the last change added — so a
	// record stays under six times the bound — 24 KiB, and its key. A
	// forge's label names are short (Forgejo and Gitea cap a name at 50
	// characters): this holds 68 such names in ASCII, or 25 of 50 CJK
	// characters. A longer set is unlikely on an issue and would let a
	// signed delivery buy durable storage, so it is not remembered — unless
	// ITERION_WEBHOOK_ISSUE_LABELS_MAX_BYTES raises the bound
	// (issueLabelsSetMax).
	issueLabelsSetMaxBytes = 4096
	// issueLabelStoredOverhead is what a BSON document spends on one string
	// of an array besides its bytes: the element's type, its index key and
	// the key's NUL (three digits under a thousand elements), the string's
	// length and its NUL.
	issueLabelStoredOverhead = 10
	// issueLabelMemoryAttempts bounds how many times a delivery reads and
	// judges an issue's record that other deliveries keep writing meanwhile.
	issueLabelMemoryAttempts = 4
	// issueLabelCreationSkew is how far after an issue's creation its own
	// label change may be stamped: the forge notifies both within instants,
	// and a second's boundary can fall between their stamps.
	issueLabelCreationSkew = 5 * time.Second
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
	// labels exactly as the events seen here showed them: the label event of
	// the issue's creation, a change between two events iterion never
	// received — a removal the forge could not deliver — or a removal made in
	// the second the label was applied in, which the memory keeps the label
	// through.
	setUnchanged bool
	// atOpening says the change is the label event of the issue's creation:
	// stamped in the second the issue was created in, and showing a set an
	// event of that second showed. Its label was present when the issue
	// opened — no label gesture.
	atOpening bool
	// seenGone says the delivery is the replay of a change at least one of
	// whose labels a later event showed gone from the issue.
	seenGone bool
	// unordered names the labels the change shows that another change of the
	// same second showed removed from where the second started: which of the
	// two came last is not told. The issue's next label change that still
	// shows one is credited with it.
	unordered []string
	// creditedTwin names the labels the change shows added since its second
	// started that another change of the second was already credited with.
	creditedTwin []string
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
//   - against the set the issue carried when the change's second started,
//     less what a change of that second was already credited with. An
//     issue's creation notifies its labels, its assignees and its milestone
//     in one go, and an API edit of an issue notifies its title, its
//     content, its assignees and its milestone in one request: several
//     events of one second, whose deliveries need not keep their order, so
//     the event remembered just before a change may be older than it;
//   - as it added the first time, when its own bytes come back: the forge's
//     replay of a delivery that failed after the memory moved — less any of
//     its labels a later event showed gone from the issue. The lane then
//     decides whether to launch.
//
// An issue's creation notifies its label change within instants of its
// opening. That change shows the set the opening showed and is no label
// gesture: its row says the label was present at the opening.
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
		// The project and the subject are the long part: the log names
		// neither.
		if ch.changed {
			ch.refused = issueLabelsKeyTooLong
		} else {
			s.warnf("webhooks: %s: an issue's memory key is %d bytes, over the %d remembered: this event is not remembered",
				cfg.Provider, len(key), issueLabelKeyMaxBytes)
		}
		return ch, nil
	}
	setMax := s.issueLabelsSetMax()
	if n := issueLabelsBytes(set); n > setMax {
		return s.issueLabelsNotHeld(cfg, meta, ch, issueLabelsSetTooLong, "the issue's labels are", n, setMax)
	}
	// Read, judge, write. A record another delivery of the issue wrote since
	// it was read is read and judged again: two deliveries handled at once
	// are judged one after the other.
	for attempt := 1; ; attempt++ {
		try := ch
		try.added = slices.Clone(ch.added)
		got, err := s.judgeIssueLabels(ctx, cfg, p, meta, payloadHash, key, set, setMax, try)
		if !errors.Is(err, webhooks.ErrIssueLabelsMoved) {
			return got, err
		}
		if attempt == issueLabelMemoryAttempts {
			if ch.changed {
				return ch, fmt.Errorf("remember the labels of %s of %s: %w, %d times under concurrent deliveries",
					meta.SubjectID, meta.ProjectPath, err, attempt)
			}
			s.warnf("webhooks: %s/%s %s: the label memory moved under concurrent deliveries %d times, this event is not remembered",
				cfg.Provider, meta.ProjectPath, meta.SubjectID, attempt)
			return ch, nil
		}
	}
}

// judgeIssueLabels reads the issue's record, judges the delivery against it
// and writes what it judged — forgejoIssueLabels' one attempt. It answers
// webhooks.ErrIssueLabelsMoved when another delivery wrote the record since
// it was read.
func (s *Server) judgeIssueLabels(ctx context.Context, cfg webhooks.Config, p prforge.ParsedIssue, meta webhookEventMeta,
	payloadHash, key string, set []string, setMax int, ch issueLabelChange) (issueLabelChange, error) {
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
	created := forgeIssueStamp(p.CreatedAt, now)
	// A record stamped before this issue was created is another issue's that
	// bore the same number — a project re-created, or a repository renamed
	// onto its path: nothing it holds is this issue's. Its revision still
	// orders the write.
	if known && !created.IsZero() && !prev.IssueUpdatedAt.IsZero() && prev.IssueUpdatedAt.Before(created) {
		known, prev = false, webhooks.IssueLabels{Rev: prev.Rev}
	}
	// An issue's creation notifies its label change within instants of its
	// opening: a label change stamped that close to the creation is the
	// creation's own.
	atCreation := !created.IsZero() && !stamp.IsZero() &&
		!stamp.Before(created) && stamp.Before(created.Add(issueLabelCreationSkew))
	// The second, and where it started. A new second starts from the labels
	// the previous one ended on (issueLabelsCarried); an issue never seen
	// before starts unknown.
	same := known && !stamp.IsZero() && stamp.Equal(prev.IssueUpdatedAt)
	second := prev.Second
	if !known {
		second = webhooks.IssueLabelSecond{}
	} else if !same {
		second = webhooks.IssueLabelSecond{Base: issueLabelsCarried(prev), Known: true}
	}
	// Inside one second the memory keeps every label an event of the second
	// showed: which of them came last is not told.
	labels := set
	if same {
		labels = webhooks.UnionIssueLabels(prev.Labels, set)
		if n := issueLabelsBytes(labels); n > setMax {
			return s.issueLabelsNotHeld(cfg, meta, ch, issueLabelsSetTooLong, "the labels this second's events showed are", n, setMax)
		}
	}
	gain := webhooks.IssueLabelGain{Added: webhooks.AddedIssueLabels(set, second.Base), Known: known && second.Known}
	switch {
	case ch.changed:
		gain.IsChange = true
		switch {
		case !known:
			ch.firstSight = true
		case payloadHash != "" && payloadHash == prev.Change.Hash:
			// The replay of the last change judged: it added what it added
			// then. Only a label change would have replaced it, so the
			// labels the memory still holds are those it left — a label a
			// later event showed gone is not added again. Nothing new is
			// remembered.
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
				if same {
					ch.unordered = issueLabelsAmong(set, prev.Second.Gone)
					sinceStart := webhooks.AddedIssueLabels(set, prev.Second.Base)
					ch.creditedTwin = webhooks.AddedIssueLabels(issueLabelsAmong(sinceStart, prev.Second.Credited), ch.added)
				}
			}
			return ch, nil
		case !second.Known:
			// The second began with a first sight and the opening has not
			// come: which labels a change of it added is not guessed.
			gain.Known = false
			if sameSecondTwin(prev, stamp, set) && !prev.Seen.Known {
				ch.twinUnknown = true
			} else {
				ch.firstSight = true
			}
		default:
			// A label change is credited with what the second added, less
			// what a change of it was already credited with.
			creditedBefore := second.Credited
			ch.added = webhooks.AddedIssueLabels(gain.Added, creditedBefore)
			ch.creditedTwin = webhooks.AddedIssueLabels(gain.Added, ch.added)
			gain.Added = slices.Clone(ch.added)
			second.Credited = webhooks.UnionIssueLabels(creditedBefore, ch.added)
			// Nothing gained: the issue's labels are as the last event showed
			// them, and a label already there is no gesture.
			ch.setUnchanged = len(ch.added) == 0 && len(set) > 0 && slices.Equal(set, prev.Labels)
		}
		// A label the second started with and a change of it showed gone is
		// not on the issue as the next second starts: applied again then, it
		// is credited again. It stays gone for the whole second — a change
		// delivered after it may be older and still show the label. A label
		// the second itself applied is left alone: a change delivered out of
		// order may show it absent before the change that applied it was
		// read, and reading that as gone would launch twice for one
		// application.
		second.Gone = webhooks.UnionIssueLabels(second.Gone, webhooks.AddedIssueLabels(second.Base, set))
		if !ch.firstSight && !ch.twinUnknown {
			ch.unordered = issueLabelsAmong(set, second.Gone)
		}
		// No label change was judged since the memory was seeded, so a
		// label the second started with was present at the opening.
		ch.atOpening = ch.setUnchanged && !prev.Change.Known && (second.Opened || atCreation)
	case p.IsOpened():
		// An issue's opening is where its second starts: the issue had no
		// labels before, so the ones it shows were present from the first
		// instant, and gained by no gesture. Inside its own second — delivered
		// late, or replayed — it says where the second started and keeps what
		// the second's changes were credited with.
		if same {
			second.Base, second.Known, second.Opened = set, true, true
			second.Gone = issueLabelsAmong(second.Gone, set)
		} else {
			second = webhooks.IssueLabelSecond{Base: set, Known: true, Opened: true}
		}
		if same && prev.Seen.IsChange {
			// Delivered after a change of its second: it says where the
			// second started, and moves nothing else.
			labels, gain = prev.Labels, prev.Seen
		} else {
			gain = webhooks.IssueLabelGain{Known: true}
		}
	case same && prev.Seen.IsChange:
		// An event that changes no label, delivered after the change of its
		// second, shows that second's earlier state or a later one: either
		// way the change said what the second added, and it moves nothing.
		return ch, nil
	case sameSecondTwin(prev, stamp, set):
		// An issue whose second began with a first sight: a further event
		// of it shows the same set and keeps the first one's word.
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
		Labels:         labels,
		IssueUpdatedAt: stamp,
		SeenAt:         s.gateNow().UTC(),
		Seen:           gain,
		Change:         prev.Change,
		Second:         second,
		Rev:            prev.Rev,
	}
	if ch.changed {
		next.Change = webhooks.IssueLabelGain{IsChange: true, Added: gain.Added, Known: gain.Known, Hash: payloadHash}
	}
	accepted, rerr := s.webhookIssueLabels.Remember(ctx, next)
	if errors.Is(rerr, webhooks.ErrIssueLabelsMoved) {
		return ch, rerr // another delivery wrote the record since it was read
	}
	if rerr != nil {
		if ch.changed {
			return ch, fmt.Errorf("remember the labels of %s of %s: %w", meta.SubjectID, meta.ProjectPath, rerr)
		}
		s.warnf("webhooks: %s/%s %s: the label memory could not be written, this event is not remembered (%v)",
			cfg.Provider, meta.ProjectPath, meta.SubjectID, rerr)
		return ch, nil
	}
	if !accepted {
		// The event carries the issue as it was before one already
		// remembered: it names nothing.
		ch.stale = true
		ch.added, ch.firstSight, ch.twinUnknown, ch.setUnchanged, ch.atOpening, ch.seenGone = nil, false, false, false, false, false
		ch.unordered, ch.creditedTwin = nil, nil
	}
	return ch, nil
}

// issueLabelsNotHeld answers a delivery whose labels the memory is not
// asked to hold: a label change says why it launches nothing, any other
// event is skipped and said. Neither is an error: nothing is retried, and
// nothing is lost that a shorter delivery would have kept.
func (s *Server) issueLabelsNotHeld(cfg webhooks.Config, meta webhookEventMeta, ch issueLabelChange, reason, what string, n, bound int) (issueLabelChange, error) {
	if ch.changed {
		ch.refused = reason
	} else {
		s.warnf("webhooks: %s/%s %s: %s %d bytes, over the %d remembered: this event is not remembered",
			cfg.Provider, meta.ProjectPath, meta.SubjectID, what, n, bound)
	}
	return ch, nil
}

// issueLabelsCarried is the set a new second starts from: the labels the
// previous second ended on, less those it showed gone. When that second's
// start was known, a label that appeared in it without a change of it being
// credited with the label — a re-application answered unordered, a change
// whose delivery came late or never — is left out too: it is owed a launch,
// and the issue's next label change that still shows it is credited with
// it. A second whose start is unknown owes nothing: its labels are taken as
// there before it.
func issueLabelsCarried(prev webhooks.IssueLabels) []string {
	carried := webhooks.AddedIssueLabels(prev.Labels, prev.Second.Gone)
	if !prev.Second.Known {
		return carried
	}
	return issueLabelsAmong(carried, webhooks.UnionIssueLabels(prev.Second.Base, prev.Second.Credited))
}

// issueLabelsAmong is the labels of set that among holds, in set's order.
func issueLabelsAmong(set, among []string) []string {
	var out []string
	for _, l := range set {
		if slices.Contains(among, l) {
			out = append(out, l)
		}
	}
	return out
}

// issueLabelsSetMax is the bound on the labels an issue's memory holds:
// issueLabelsSetMaxBytes, or ITERION_WEBHOOK_ISSUE_LABELS_MAX_BYTES on an
// instance whose issues carry longer label sets. A record weighs up to six
// times the bound. A value that is no positive byte count keeps the default,
// and the log says so.
func (s *Server) issueLabelsSetMax() int {
	raw := strings.TrimSpace(envOperator("ITERION_WEBHOOK_ISSUE_LABELS_MAX_BYTES"))
	if raw == "" {
		return issueLabelsSetMaxBytes
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		s.warnf("webhooks: ITERION_WEBHOOK_ISSUE_LABELS_MAX_BYTES=%q is not a positive byte count: the label memory keeps its default bound of %d bytes",
			raw, issueLabelsSetMaxBytes)
		return issueLabelsSetMaxBytes
	}
	return n
}

// issueLabelsBytes is what a label set weighs as the memory stores it: its
// names' total length, and issueLabelStoredOverhead per name.
func issueLabelsBytes(set []string) int {
	n := 0
	for _, l := range set {
		n += len(l) + issueLabelStoredOverhead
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
	case webhooks.FirstMatchingLabel(cfg.LabelAllowlist, change.unordered) != "":
		reason = issueLabelsUnordered
	case webhooks.FirstMatchingLabel(cfg.LabelAllowlist, change.creditedTwin) != "":
		reason = issueLabelsCreditedTwin
	case change.setUnchanged && triggerLabel:
		reason = issueLabelsSetUnchanged
		if cfg.AutoImplementOnOpen && change.atOpening {
			reason = issueLabelsAtOpening
		}
	}
	// The label event of a creation the opening already launched, and a
	// change whose label another change of its second launched, are ordinary
	// traffic: the row says what each was, and the log says nothing.
	if reason != issueLabelsNoTrigger && reason != issueLabelsAtOpening && reason != issueLabelsCreditedTwin {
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
	// issue's labels as the events seen here showed them while they carry a
	// trigger label: the change that follows an opening with the label, a
	// re-application whose removal was never delivered, or one whose removal
	// fell in the second the label was applied in — inside one second the
	// memory does not tell which change came last.
	issueLabelsSetUnchanged = "label change left the issue's labels as the events seen here showed them — a label already present at the opening, a removal that was never delivered, or one made in the very second the label was applied: remove and re-apply the trigger label to launch"
	// issueLabelsAtOpening is the reason of the label event of an issue's
	// creation on a webhook whose zero-touch lane launched the opening: the
	// label was present when the issue opened, and there is nothing to do.
	issueLabelsAtOpening = "label change of the issue's creation: the label was present when the issue opened, and the opening is this webhook's trigger — no label gesture"
	// issueLabelsSeenGone is the reason of the replay of a label change a
	// later event showed at least one label gone from the issue.
	issueLabelsSeenGone = "label change replayed after a later event showed its label gone from the issue (its removal was never delivered): nothing launched"
	// issueLabelsUnordered is the reason of a label change showing a trigger
	// label that another change of the same second removed from the issue:
	// which came last is not told, so the label is credited to the issue's
	// next label change that still shows it.
	issueLabelsUnordered = "label change showing a trigger label that another change of the same second removed: which came last is not told — the issue's next label change that still shows the label launches it"
	// issueLabelsCreditedTwin is the reason of a label change whose trigger
	// label another change of the same second was already credited with: the
	// label launched there, once.
	issueLabelsCreditedTwin = "label change whose trigger label another change of the same second was already credited with: launched there, once"
	// issueLabelsStale is the reason of a label change older than an event
	// already remembered for its issue.
	issueLabelsStale = "label change older than an event already seen for this issue: nothing launched"
	// issueLabelsKeyTooLong is the reason of a label change whose issue
	// names a project or a subject too long to be remembered.
	issueLabelsKeyTooLong = "label change on an issue whose project or number is too long to be remembered: nothing launched"
	// issueLabelsSetTooLong is the reason of a label change whose label set
	// is too long to be remembered.
	issueLabelsSetTooLong = "label change on an issue whose labels are too long to be remembered (ITERION_WEBHOOK_ISSUE_LABELS_MAX_BYTES raises the bound): nothing launched"
	// issueLabelsUnavailable names a label memory that could not be read or
	// written, in the retryable refusal's audit row.
	issueLabelsUnavailable = "label memory unavailable: "
)
