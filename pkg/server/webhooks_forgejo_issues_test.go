package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/boardmongo"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/orgusage"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// The issue-label trigger on Forgejo and Gitea (#3387). Their hook reports a
// label change as the issue's whole resulting label set (`label_updated`)
// and names neither the label that was added nor an event id a replay keeps,
// so these tests drive the real handler with the deliveries such a hook
// sends: an opening that carries the issue's first labels, one event per
// change, stamps in the instance's own zone, and a replay that is the same
// bytes under a new delivery id.

// fjIssueConfig is fjConfig pinned to featurly and scoped to the "implement"
// and "bug" labels — the Forgejo twin of issueConfig.
func fjIssueConfig(t *testing.T, s *Server) (webhooks.Config, string) {
	t.Helper()
	cfg, pt := fjConfig(t, s)
	cfg.BotIDs = []string{"feature-dev"}
	cfg.LabelAllowlist = []string{"implement", "bug"}
	return cfg, pt
}

// fjIssueBody renders an `issues` delivery as a Forgejo or Gitea hook sends
// it (services/webhook/notifier.go): an IssuePayload carrying the action, the
// issue — number 42 of acme/widgets, its whole label set and its updated_at —
// the repository and the sender, and no Label. No label is `[]`; the forge
// always sends the set. The issue was created a month before.
func fjIssueBody(action string, labels []string, updatedAt string) string {
	return fjIssueBodyCreated("2026-11-18T09:00:00Z", action, labels, updatedAt)
}

// fjIssueBodyCreated is fjIssueBody for an issue created at createdAt — the
// forge's `issue.created_at`, which an issue's creation and its own label
// change share to the second.
func fjIssueBodyCreated(createdAt, action string, labels []string, updatedAt string) string {
	names := make([]string, 0, len(labels))
	for _, l := range labels {
		names = append(names, fmt.Sprintf(`{"id": 1, "name": %q}`, l))
	}
	return `{"action": "` + action + `", "number": 42,
	  "issue": {"id": 1234, "number": 42,
	    "title": "Add a CSV export endpoint", "body": "Users need their data as CSV.",
	    "state": "open", "created_at": "` + createdAt + `", "updated_at": "` + updatedAt + `", "labels": [` + strings.Join(names, ", ") + `],
	    "user": {"login": "alice"}, "html_url": "https://forgejo.example/acme/widgets/issues/42"},
	  "repository": {"id": 7, "name": "widgets", "owner": "acme", "full_name": "acme/widgets",
	    "clone_url": "https://forgejo.example/acme/widgets.git", "default_branch": "main"},
	  "sender": {"login": "alice"}}`
}

var fjIssueStampRe = regexp.MustCompile(`"updated_at": "([^"]+)"`)

// fjIssueStampOf reads the issue's updated_at out of a body fjIssueBody
// rendered.
func fjIssueStampOf(t *testing.T, body string) string {
	t.Helper()
	m := fjIssueStampRe.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("no updated_at in this Forgejo issue body: %s", body)
	}
	return m[1]
}

// fjOneSecondBefore stamps one second earlier, in the stamp's own zone.
func fjOneSecondBefore(stamp string) string {
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		panic("fjOneSecondBefore: " + err.Error())
	}
	return at.Add(-time.Second).Format(time.RFC3339)
}

// fjIssuesDeliver is the delivery function of one Forgejo webhook: a signed
// POST on the forgejo route with the `issues` event header — the value the
// hook sends for an issue's opening and for each of its label changes alike
// — and an optional id under the forge's own delivery header.
func fjIssuesDeliver(s *Server, cfg webhooks.Config, pt string) func(body string, deliveryID ...string) *httptest.ResponseRecorder {
	return func(body string, deliveryID ...string) *httptest.ResponseRecorder {
		r := fjReq(gitlabCtx(cfg), body, "X-Forgejo-Event", prforge.EventHeaderIssues, pt, "X-Forgejo-Signature")
		for _, id := range deliveryID {
			r.Header.Set("X-Forgejo-Delivery", id)
		}
		w := httptest.NewRecorder()
		s.handleForgejoWebhook(w, r)
		return w
	}
}

// fjIssues drives one Forgejo issue (number 42 of acme/widgets) through the
// deliveries its hook sends, recording what launches.
type fjIssues struct {
	t        *testing.T
	s        *Server
	runs     *laneRuns
	counter  *orgusage.MemoryCounter
	cfg      webhooks.Config
	stamp    time.Time
	launched []fjLaunch
	deliver  func(body string, deliveryID ...string) *httptest.ResponseRecorder
}

type fjLaunch struct {
	bot  string
	vars map[string]string
}

// newFjIssues builds the direct-lane server of one Forgejo webhook.
func newFjIssues(t *testing.T) *fjIssues {
	t.Helper()
	s, runs, counter := newDirectLaneServer(t)
	return newFjIssuesOn(t, s, runs, counter)
}

// newFjIssuesBoard builds the board-lane server of one Forgejo webhook: the
// card is the claim, nothing launches directly.
func newFjIssuesBoard(t *testing.T) (*fjIssues, native.BoardStore) {
	t.Helper()
	s, board, counter := newBoardLaneServer(t)
	return newFjIssuesOn(t, s, &laneRuns{}, counter), board
}

func newFjIssuesOn(t *testing.T, s *Server, runs *laneRuns, counter *orgusage.MemoryCounter) *fjIssues {
	t.Helper()
	cfg, pt := fjIssueConfig(t, s)
	h := &fjIssues{t: t, s: s, runs: runs, counter: counter, cfg: cfg, stamp: time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)}
	base := s.webhookLaunchBot
	s.webhookLaunchBot = func(ctx context.Context, bot string, vars map[string]string, repoURL, repoRef, pp string, a, b map[string]string) (string, error) {
		h.launched = append(h.launched, fjLaunch{bot: bot, vars: vars})
		return base(ctx, bot, vars, repoURL, repoRef, pp, a, b)
	}
	// h.cfg is read at call time: a test narrows it after the harness is built.
	h.deliver = func(body string, deliveryID ...string) *httptest.ResponseRecorder {
		return fjIssuesDeliver(s, h.cfg, pt)(body, deliveryID...)
	}
	return h
}

// at advances the issue's clock by d and stamps it in the zone a Forgejo
// instance uses — one hour off UTC, so nothing orders these stamps as bytes.
func (h *fjIssues) at(d time.Duration) string {
	h.stamp = h.stamp.Add(d)
	return h.stamp.In(time.FixedZone("CET", 3600)).Format(time.RFC3339)
}

// opened delivers the issue's opening, carrying labels.
func (h *fjIssues) opened(labels ...string) *httptest.ResponseRecorder {
	return h.deliver(fjIssueBody("opened", labels, h.at(time.Second)))
}

// change delivers a label change that leaves the issue with exactly labels.
func (h *fjIssues) change(labels ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	_, w := h.changeBody(labels...)
	return w
}

// changeBody is change and also returns the body, which a replay repeats.
func (h *fjIssues) changeBody(labels ...string) (string, *httptest.ResponseRecorder) {
	h.t.Helper()
	body := fjIssueBody(prforge.IssueActionLabelUpdated, labels, h.at(time.Minute))
	return body, h.deliver(body)
}

// created delivers the opening of an issue created now — its created_at and
// its updated_at in the same second, as the forge stamps them — carrying
// labels, and returns that second. The forge notifies an issue's creation
// with its label change in that same second (creationChange).
func (h *fjIssues) created(labels ...string) (string, *httptest.ResponseRecorder) {
	h.t.Helper()
	at := h.at(time.Second)
	return at, h.deliver(fjIssueBodyCreated(at, "opened", labels, at))
}

// creationChange delivers the label change the forge notifies when an issue
// is created with labels: stamped in the creation's second, showing the set
// the opening showed.
func (h *fjIssues) creationChange(at string, labels ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.deliver(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, labels, at))
}

// event delivers a non-label event of the issue — assigned, milestoned,
// edited, closed… — stamped at and showing labels.
func (h *fjIssues) event(action string, labels []string, at string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.deliver(fjIssueBody(action, labels, at))
}

// fjQuiet points the server's logger at a buffer and returns it: what the
// lane warns lands there.
func fjQuiet(h *fjIssues) *bytes.Buffer {
	h.t.Helper()
	var buf bytes.Buffer
	h.s.logger = iterlog.New(iterlog.LevelWarn, &buf)
	return &buf
}

// wantFilteredReason asserts the answer of a label change that launches
// nothing: 200 filtered, for this reason.
func wantFilteredReason(t *testing.T, w *httptest.ResponseRecorder, what, reason string) {
	t.Helper()
	resp := laneResp(t, w)
	if w.Code != http.StatusOK || resp["status"] != webhooks.StatusFiltered || resp["reason"] != reason {
		t.Fatalf("%s: code=%d body=%s, want 200 filtered with reason %q", what, w.Code, w.Body.String(), reason)
	}
}

// The first label: the issue opens with none, the label is added, the bot
// launches with the implementer contract, under the lane key of its own
// provider — never under GitHub's.
//
// Mutations: route the issues event to "unsupported" again → red on "the
// first label"; key the lane on "gh|issue|" for Forgejo → red on the key.
func TestForgejoIssues_TheFirstLabelAddedLaunches(t *testing.T) {
	h := newFjIssues(t)
	if w := h.opened(); w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusFiltered {
		t.Fatalf("the opening, zero-touch off: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
	}
	wantLaunched(t, h.change("implement"), "the first label")
	if len(h.launched) != 1 || h.launched[0].bot != "feature-dev" {
		t.Fatalf("launches = %+v, want one by feature-dev", h.launched)
	}
	vars := h.launched[0].vars
	if vars["feature_prompt"] != "Add a CSV export endpoint\n\nUsers need their data as CSV." ||
		vars["open_mr"] != "true" || vars["source_issue_ref"] != "https://forgejo.example/acme/widgets/issues/42" {
		t.Fatalf("the implementer contract: %v", vars)
	}
	key := knowledge.ChecksumHex([]byte("fj|issue|t1|fjw|acme/widgets|42|implement"))
	if _, err := h.s.webhookDeliveries.GetByIdempotencyKey(context.Background(), key); err != nil {
		t.Fatalf("no claim row under the Forgejo issue lane key: %v", err)
	}
	if _, err := h.s.webhookDeliveries.GetByIdempotencyKey(context.Background(),
		knowledge.ChecksumHex([]byte("gh|issue|t1|fjw|acme/widgets|42|implement"))); !errors.Is(err, webhooks.ErrNotFound) {
		t.Fatalf("a Forgejo claim under GitHub's key prefix: %v", err)
	}
}

// An issue opened WITH the trigger label is not a label gesture, exactly as
// on GitHub: without the zero-touch lane nothing launches — neither on the
// opening nor on the label change the forge sends right after it, which
// shows a set the opening already showed. The label becomes a trigger when
// it is applied later, after a removal.
//
// Mutations: diff nothing and take every trigger label the set carries →
// red on "the change that follows the opening" (a launch).
func TestForgejoIssues_OpenedWithTheLabelIsNoLabelGesture(t *testing.T) {
	h := newFjIssues(t)
	if w := h.opened("implement"); w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusFiltered {
		t.Fatalf("the opening with the label: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
	}
	w := h.change("implement")
	wantFilteredReason(t, w, "the change that follows the opening", issueLabelsSetUnchanged)
	if n := h.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
	wantFilteredReason(t, h.change(), "the label removed", issueLabelsNoTrigger)
	wantLaunched(t, h.change("implement"), "the label applied after a removal")
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

// With the zero-touch lane on and a trusted author, the opening is the
// trigger (the "opened" lane); the label change that follows it adds
// nothing, the opening's replay is its duplicate, and the label applied
// later is a trigger of its own.
func TestForgejoIssues_OpenedWithTheLabelUnderTheZeroTouchLane(t *testing.T) {
	h := newFjIssues(t)
	h.cfg.AutoImplementOnOpen = true
	h.cfg.AuthorAllowlist = []string{"alice"}
	opened := fjIssueBody("opened", []string{"implement"}, h.at(time.Second))
	wantLaunched(t, h.deliver(opened), "the opening")
	wantFilteredReason(t, h.change("implement"), "the change that follows the opening", issueLabelsSetUnchanged)
	wantDuplicate(t, h.deliver(opened, "d-9"), "the opening replayed under a new delivery id", "run-1")
	h.runs.end("run-1")
	h.change()
	wantLaunched(t, h.change("implement"), "the label applied after a removal")
	if n, got := h.runs.count(), monthlyRuns(t, h.counter); n != 2 || got != 2 {
		t.Fatalf("launches = %d, monthly runs = %d, want 2 and 2", n, got)
	}
}

// Promise 2 and 3 on Forgejo: a label removed and applied again launches
// again once the previous run has ended, is absorbed while it serves, and
// every replay along the way launches nothing.
//
// Mutations: skip the diff and filter every label change whose label the
// previous set already... → red on "the label applied again once run-1
// ended"; drop the stale guard's clearing of `added` → red on "the re-add
// replayed" (a launch).
func TestForgejoIssues_RemovedThenAppliedAgainLaunchesAgainOnceTheRunEnded(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	first, w := h.changeBody("implement")
	wantLaunched(t, w, "the first application")
	wantFilteredReason(t, h.change(), "the label removed", issueLabelsNoTrigger)
	again, w := h.changeBody("implement")
	wantDuplicate(t, w, "the label applied again while run-1 serves", "run-1")
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d while run-1 serves, want 1", n)
	}
	h.runs.end("run-1")
	if w := h.deliver(again, "d-2"); w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusDuplicate {
		t.Fatalf("the absorbed application replayed after run-1 ended: code=%d body=%s, want 200 duplicate", w.Code, w.Body.String())
	}
	h.change()
	wantLaunched(t, h.change("implement"), "the label applied again once run-1 ended")
	h.runs.end("run-2")
	wantDuplicate(t, h.deliver(first, "d-3"), "the very first application replayed after newer events", "run-1")
	if n, got := h.runs.count(), monthlyRuns(t, h.counter); n != 2 || got != 2 {
		t.Fatalf("launches = %d, monthly runs = %d, want 2 and 2", n, got)
	}
}

// A change that touches no trigger label launches nothing, whatever the
// trigger label's lane holds: adding, then removing, an unrelated label on
// an issue whose trigger label stayed and whose run has ended.
func TestForgejoIssues_AnUnrelatedLabelChangeLaunchesNothing(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	wantLaunched(t, h.change("implement"), "the trigger label")
	h.runs.end("run-1")
	w := h.change("implement", "docs")
	wantFilteredReason(t, w, "an unrelated label added", issueLabelsNoTrigger)
	wantFilteredReason(t, h.change("implement"), "the unrelated label removed", issueLabelsNoTrigger)
	if n, got := h.runs.count(), monthlyRuns(t, h.counter); n != 1 || got != 1 {
		t.Fatalf("launches = %d, monthly runs = %d, want 1 and 1 — the trigger label never left", n, got)
	}
}

// Two trigger labels added by one change are one event, as one GitLab event
// adding two labels is (an assumed limit, ADR-192): the legacy election keys
// it on the first label the repository gate admits, and it launches once.
// The other label's lane stays free: its own later application is a trigger.
//
// Mutations: key the event on every added label → red on the launch count.
func TestForgejoIssues_TwoTriggerLabelsAddedAtOnce(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	wantLaunched(t, h.change("bug", "implement"), "two trigger labels at once")
	key := knowledge.ChecksumHex([]byte("fj|issue|t1|fjw|acme/widgets|42|bug"))
	if _, err := h.s.webhookDeliveries.GetByIdempotencyKey(context.Background(), key); err != nil {
		t.Fatalf("the event is keyed on the first admitted label in the issue's order: %v", err)
	}
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1 — one change is one event", n)
	}
	h.change("bug")
	wantLaunched(t, h.change("bug", "implement"), "the other label applied again on its own")
}

// Never blind: a label change on an issue no earlier issues event was
// remembered for cannot say which label it added, and launches nothing —
// the reason tells the operator what to do. The memory it seeds makes the
// next removal and application a known pair, which launches.
//
// Mutations: treat a first-sight difference against an empty set (every
// trigger label the issue carries as added) → red on "the first label
// change ever seen" (a launch); skip the firstSight flag → red on the reason.
func TestForgejoIssues_AFirstSightLabelChangeIsNeverGuessed(t *testing.T) {
	h := newFjIssues(t)
	body, w := h.changeBody("implement")
	wantFilteredReason(t, w, "the first label change ever seen", issueLabelsFirstSight)
	// Its replay is one too: nothing was ever told about what it added.
	wantFilteredReason(t, h.deliver(body, "d-2"), "the first-sight change replayed", issueLabelsFirstSight)
	if n, got := h.runs.count(), monthlyRuns(t, h.counter); n != 0 || got != 0 {
		t.Fatalf("launches = %d, monthly runs = %d, want 0 and 0", n, got)
	}
	wantFilteredReason(t, h.change(), "the label removed", issueLabelsNoTrigger)
	wantLaunched(t, h.change("implement"), "the label applied once its removal is known")
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
	// A first sight that touches no trigger label is ordinary traffic: the
	// operator is not asked to re-apply a label the webhook ignores.
	quiet := newFjIssues(t)
	wantFilteredReason(t, quiet.change("docs"), "a first-sight change adding no trigger label", issueLabelsNoTrigger)
}

// A late delivery carries the issue as it was. A label change older than an
// event already remembered adds nothing, though its difference against the
// remembered set names a trigger label — and it does not move the memory.
//
// Mutations: drop the staleness predicate from Remember → red on "launches"
// (the late change claims); drop the stale guard in the handler → red on
// the reason.
func TestForgejoIssues_ALateLabelChangeAddsNothing(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	// The forge stamps an addition, then the removal a second later; the two
	// deliveries arrive the other way round.
	addition := h.at(time.Second)
	removal := h.at(time.Second)
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{}, removal)), "the removal, delivered first", issueLabelsNoTrigger)
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, addition)), "the addition, delivered late", issueLabelsStale)
	if n := h.runs.count(); n != 0 {
		t.Fatalf("launches = %d after a late addition, want 0", n)
	}
	// The late delivery moved nothing: the label is not remembered as present,
	// so a fresh application is a known addition.
	wantLaunched(t, h.change("implement"), "a fresh application after the late one")
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

// fjFailingLabels is a label memory whose reads, or whose writes, fail.
type fjFailingLabels struct {
	webhooks.IssueLabelStore
	failGet, failRemember bool
}

func (f fjFailingLabels) Get(ctx context.Context, key string) (webhooks.IssueLabels, error) {
	if f.failGet {
		return webhooks.IssueLabels{}, errors.New("mongo: server selection timeout")
	}
	return f.IssueLabelStore.Get(ctx, key)
}

func (f fjFailingLabels) Remember(ctx context.Context, rec webhooks.IssueLabels) (bool, error) {
	if f.failRemember {
		return false, errors.New("mongo: server selection timeout")
	}
	return f.IssueLabelStore.Remember(ctx, rec)
}

// A label memory that cannot be read or written refuses the delivery as
// retryable — never a guess in either direction, and nothing metered
// (ADR-170 §3). An opening needs no memory and is unchanged.
func TestForgejoIssues_AnUnreadableLabelMemoryRefusesRetryably(t *testing.T) {
	for name, fail := range map[string]fjFailingLabels{
		"the read":  {failGet: true},
		"the write": {failRemember: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFjIssues(t)
			h.opened()
			h.s.webhookIssueLabels = fjFailingLabels{IssueLabelStore: h.s.webhookIssueLabels, failGet: fail.failGet, failRemember: fail.failRemember}
			w := h.change("implement")
			if w.Code != http.StatusServiceUnavailable || h.runs.count() != 0 || monthlyRuns(t, h.counter) != 0 {
				t.Fatalf("code=%d body=%s launches=%d, want 503 and nothing launched or metered", w.Code, w.Body.String(), h.runs.count())
			}
			rows, err := h.s.webhookDeliveries.ListByWebhook(context.Background(), "t1", "fjw", 10)
			if err != nil {
				t.Fatal(err)
			}
			var named bool
			for _, row := range rows {
				if row.Status == webhooks.StatusLaunchError && strings.HasPrefix(row.Error, issueLabelsUnavailable) {
					named = true
				}
			}
			if !named {
				t.Fatalf("no launch_error row names the label memory (rows: %+v)", rows)
			}
		})
	}
	t.Run("no memory wired", func(t *testing.T) {
		h := newFjIssues(t)
		h.s.webhookIssueLabels = nil
		h.cfg.AutoImplementOnOpen, h.cfg.AuthorAllowlist = true, []string{"alice"}
		wantLaunched(t, h.opened("implement"), "an opening needs no memory")
		w := h.change("implement")
		if w.Code != http.StatusServiceUnavailable || h.runs.count() != 1 {
			t.Fatalf("a label change without a memory: code=%d body=%s launches=%d, want 503 and the opening's launch alone", w.Code, w.Body.String(), h.runs.count())
		}
	})
}

// The board lane: the card is the claim. A replay answers with the card
// carded for it, a label applied again once that card ended cards again.
func TestForgejoIssues_BoardLaneCardsOncePerApplication(t *testing.T) {
	h, board := newFjIssuesBoard(t)
	h.opened()
	first, w := h.changeBody("implement")
	c1 := wantCarded(t, w, "the first application", http.StatusAccepted)
	wantFilteredReason(t, h.change(), "the label removed", issueLabelsNoTrigger)
	if got := wantCarded(t, h.deliver(first, "d-2"), "the application replayed while its card serves", http.StatusOK); got != c1 {
		t.Fatalf("the replay answered by card %q, want the serving card %s", got, c1)
	}
	finishCard(t, board, c1)
	if got := wantCarded(t, h.deliver(first, "d-3"), "the application replayed once its card ended", http.StatusOK); got != c1 {
		t.Fatalf("the replay answered by card %q, want the card carded for it %s", got, c1)
	}
	h.change()
	c2 := wantCarded(t, h.change("implement"), "the label applied again once the card ended", http.StatusAccepted)
	if c2 == "" || c2 == c1 {
		t.Fatalf("second card id = %q, want a new card beside %s", c2, c1)
	}
	if n := len(laneCards(t, board)); n != 2 {
		t.Fatalf("cards = %d, want 2", n)
	}
}

// The forge's own retry can put the same label change on the wire twice at
// once. One application is one request: one launch, whatever the order the
// two copies are handled in.
func TestForgejoIssues_TheSameLabelChangeDeliveredTwiceAtOnceLaunchesOnce(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	body := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, h.at(time.Minute))
	var wg sync.WaitGroup
	codes := make([]int, 2)
	start := make(chan struct{})
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			codes[i] = h.deliver(body).Code
		}(i)
	}
	close(start)
	wg.Wait()
	if sorted := slices.Sorted(slices.Values(codes)); !slices.Equal(sorted, []int{http.StatusOK, http.StatusAccepted}) {
		t.Fatalf("codes = %v, want one 202 launch and one 200 duplicate", codes)
	}
	if n, got := h.runs.count(), monthlyRuns(t, h.counter); n != 1 || got != 1 {
		t.Fatalf("launches = %d, monthly runs = %d, want 1 and 1", n, got)
	}
}

// Promise 1 on Forgejo: the forge's delivery id names the delivery task, so
// a replay is a NEW id over the same bytes — and is still the same event.
// Whatever id it carries, a replayed application launches nothing, on both
// lanes, while its claim serves and after it ended.
//
// Mutations: give forgeDeliveryID a Forgejo case reading X-Forgejo-Delivery
// → red on "the replay while run-1 serves" (a fresh event absorbed answers
// duplicate) and on "the replay after run-1 ended" (a second launch).
func TestTriggerLane_ForgejoAReplayIsOneEventWhateverItsDeliveryID(t *testing.T) {
	f := laneForgeNamed("forgejo")
	t.Run("direct", func(t *testing.T) {
		s, runs, counter := newDirectLaneServer(t)
		deliver := f.bind(t, s, "")
		first := f.labeled("2026-11-18T10:00:00Z", "implement")
		wantLaunched(t, deliver(first, "d-1"), "the first label")
		wantDuplicate(t, deliver(first, "d-2"), "its replay under a new delivery id while run-1 serves", "run-1")
		runs.end("run-1")
		wantDuplicate(t, deliver(first, "d-3"), "its replay under a new delivery id after run-1 ended", "run-1")
		if n, got := runs.count(), monthlyRuns(t, counter); n != 1 || got != 1 {
			t.Fatalf("launches = %d, monthly runs = %d, want 1 and 1", n, got)
		}
		wantLaunched(t, deliver(f.labeled("2026-11-18T11:00:00Z", "implement"), "d-4"), "a fresh label")
		if n := runs.count(); n != 2 {
			t.Fatalf("launches = %d, want 2", n)
		}
	})
	t.Run("board", func(t *testing.T) {
		s, board, _ := newBoardLaneServer(t)
		deliver := f.bind(t, s, "")
		first := f.labeled("2026-11-18T10:00:00Z", "implement")
		c1 := wantCarded(t, deliver(first, "d-1"), "the first label", http.StatusAccepted)
		if got := wantCarded(t, deliver(first, "d-2"), "its replay while the card serves", http.StatusOK); got != c1 {
			t.Fatalf("the replay answered by card %q, want the serving card %s", got, c1)
		}
		finishCard(t, board, c1)
		if got := wantCarded(t, deliver(first, "d-3"), "its replay once the card ended", http.StatusOK); got != c1 {
			t.Fatalf("the replay answered by card %q, want the card carded for it %s", got, c1)
		}
		if n := len(laneCards(t, board)); n != 1 {
			t.Fatalf("cards = %d, want 1", n)
		}
	})
}

func laneForgeNamed(name string) laneForge {
	for _, f := range laneForges() {
		if f.name == name {
			return f
		}
	}
	panic("no lane forge named " + name)
}

// newSpineRollForgejoDirectFixture is the Forgejo/Gitea twin of the
// direct-only spine shape: a Forgejo webhook whose label deliveries are read
// against the label memory. The issue opens carrying no label, and every
// body posted for the first time is preceded by the change that empties the
// set one second earlier.
func newSpineRollForgejoDirectFixture(t *testing.T, bots ...spineBotDecl) *spineRollFixture {
	t.Helper()
	s, runs, counter := newDirectLaneServer(t)
	cfg, pt := fjConfig(t, s)
	cfg.BotIDs = spineBotIDs(bots)
	stamp := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	f := &spineRollFixture{s: s, runs: runs, counter: counter, secret: pt, cfg: cfg,
		body: func(added ...string) string {
			stamp = stamp.Add(time.Minute)
			return fjIssueBody(prforge.IssueActionLabelUpdated, added, stamp.Format(time.RFC3339))
		}}
	spineWriteCatalogueBots(t, s, bots...)
	if err := s.webhookConfigs.Create(context.Background(), cfg); err != nil {
		t.Fatalf("store the webhook config: %v", err)
	}
	post := func(cfg webhooks.Config, body string, deliveryID ...string) *httptest.ResponseRecorder {
		return fjIssuesDeliver(s, cfg, pt)(body, deliveryID...)
	}
	post(cfg, fjIssueBody("opened", []string{}, "2026-12-18T09:00:00Z"))
	var mu sync.Mutex
	seen := map[string]bool{}
	f.deliver = func(body string, deliveryID ...string) *httptest.ResponseRecorder {
		mu.Lock()
		fresh := !seen[body]
		seen[body] = true
		mu.Unlock()
		if fresh {
			// cfg is read at call time: a flip replaces it.
			post(f.cfg, fjIssueBody(prforge.IssueActionLabelUpdated, []string{}, fjOneSecondBefore(fjIssueStampOf(t, body))))
		}
		return post(f.cfg, body, deliveryID...)
	}
	f.recordLaunch()
	return f
}

// The spine router on Forgejo (ADR-172): a flipped integration answers from
// its projected rows — every bot the added labels claim launches, in its own
// lane — and a claim the legacy era made under the Forgejo key still dedupes
// and absorbs once the integration routes by subscription.
//
// Mutations: legacyBaseString without its Forgejo arm → red on "the
// redelivery of the legacy-claimed event" (a second launch: the spine reads
// GitHub's chain, legacy wrote Forgejo's); forgejoIssueDelivery dropping the
// added labels → red on "each bot launched once".
func TestSpineIssueLabel_ForgejoRoutesBySubscription(t *testing.T) {
	bots := []spineBotDecl{
		{bot: "nestor", mode: bundle.ExecutionDirect, labels: []string{"nestor"}},
		{bot: "saboteur", mode: bundle.ExecutionDirect, labels: []string{"saboteur"}},
	}

	t.Run("a label set claims every bot it names", func(t *testing.T) {
		f := newSpineRollForgejoDirectFixture(t, bots...)
		f.spineFlip(t, bots...)
		e1 := f.body("nestor", "saboteur")
		w := f.deliver(e1)
		// The effect first: each label the change added started its own bot.
		if n, m := f.launchesByBot("nestor"), f.launchesByBot("saboteur"); n != 1 || m != 1 {
			t.Fatalf("launches: nestor %d, saboteur %d, want 1 and 1 — each bot its own lane (code=%d body=%s)", n, m, w.Code, w.Body.String())
		}
		if w.Code != http.StatusAccepted {
			t.Fatalf("a change adding both labels: code=%d body=%s, want 202", w.Code, w.Body.String())
		}
		wantOutcomes(t, w, map[string]string{"nestor": webhooks.StatusAccepted, "saboteur": webhooks.StatusAccepted})
		// The replay launches neither again.
		if w := f.deliver(e1, "d-9"); w.Code != http.StatusOK {
			t.Fatalf("the replay: code=%d body=%s, want 200", w.Code, w.Body.String())
		}
		if n, m := f.launchesByBot("nestor"), f.launchesByBot("saboteur"); n != 1 || m != 1 {
			t.Fatalf("launches after the replay: nestor %d, saboteur %d, want 1 and 1", n, m)
		}
	})

	t.Run("a legacy claim still dedupes and absorbs", func(t *testing.T) {
		f := newSpineRollForgejoDirectFixture(t, bots...)
		// The legacy era: nestor is the webhook's sole bot; the legacy
		// election keys the event on the first label it added.
		f.cfg.BotIDs = []string{"nestor"}
		e1 := f.body("nestor", "saboteur")
		wantLaunched(t, f.deliver(e1, "d-1"), "the legacy era's claim")
		if got := f.launchesByBot("nestor"); got != 1 {
			t.Fatalf("nestor's legacy launches = %d, want 1", got)
		}
		// The legacy claim sits under the Forgejo key the spine's reads derive from.
		row, err := f.s.webhookDeliveries.GetByIdempotencyKey(context.Background(),
			knowledge.ChecksumHex([]byte("fj|issue|t1|fjw|acme/widgets|42|nestor")))
		if err != nil || row.BotID != "nestor" {
			t.Fatalf("the legacy claim under the Forgejo issue key: %+v (%v)", row, err)
		}

		f.spineFlip(t, bots...)
		f.cfg.BotIDs = []string{"nestor", "saboteur"}
		wantDuplicate(t, f.deliver(e1, "d-1"), "the spine redelivery of the legacy-claimed event", "run-1")

		w := f.deliver(f.body("nestor", "saboteur"), "d-2")
		if w.Code != http.StatusAccepted {
			t.Fatalf("a fresh label while the legacy claim serves: code=%d body=%s, want 202", w.Code, w.Body.String())
		}
		wantOutcomes(t, w, map[string]string{"nestor": webhooks.StatusDuplicate, "saboteur": webhooks.StatusAccepted})
		if n, m := f.launchesByBot("nestor"), f.launchesByBot("saboteur"); n != 1 || m != 1 {
			t.Fatalf("launches: nestor %d (absorbed by its legacy claim), saboteur %d (its own), want 1 and 1", n, m)
		}
	})
}

// fjTriggerGestures makes n real trigger gestures on the issue — the label
// removed, then applied, each once the previous run ended — and returns what
// each application answered.
func fjTriggerGestures(h *fjIssues, n int) []string {
	var answers []string
	for i := 0; i < n; i++ {
		h.runs.end(fmt.Sprintf("run-%d", i))
		h.change()
		w := h.change("implement")
		answers = append(answers, fmt.Sprintf("[%d %s]", w.Code, strings.TrimSpace(w.Body.String())))
	}
	return answers
}

// A label change whose first delivery failed AFTER the label memory moved is
// relaunched by the forge's replay. Forgejo and Gitea have no automatic
// redelivery (the task is marked delivered before it is sent), so what a
// replay answers is the retry story of their lane. Three failures after the
// memory moved: a draining replica, a lane that could not be read once, a
// launch that failed. On every forge the replay launches once, no more.
//
// Mutations: drop the replay branch of forgejoIssueLabels (the body hash
// against the remembered change) → red on forgejo in the three cases; never
// write the remembered change → red likewise.
func TestTriggerLane_AReplayAfterAFailedDeliveryLaunchesOnce(t *testing.T) {
	for _, f := range laneForges() {
		t.Run(f.name, func(t *testing.T) {
			t.Run("a draining replica", func(t *testing.T) {
				s, runs, _ := newDirectLaneServer(t)
				deliver := f.bind(t, s, "")
				body := f.labeled("2026-11-18T10:00:00Z", "implement")
				drained := make(chan struct{})
				close(drained)
				s.shutdown = drained
				if w := deliver(body, "d-1"); w.Code != http.StatusServiceUnavailable {
					t.Fatalf("a draining replica: code=%d body=%s, want 503", w.Code, w.Body.String())
				}
				s.shutdown = make(chan struct{}) // a fresh replica takes the replay
				w := deliver(body, "d-2")
				if n := runs.count(); n != 1 {
					t.Fatalf("the replay of the trigger a draining replica refused: launches=%d (code=%d body=%s), want 1 — the label change is lost for good", n, w.Code, w.Body.String())
				}
			})
			t.Run("a lane unreadable once", func(t *testing.T) {
				s, runs, _ := newDirectLaneServer(t)
				deliver := f.bind(t, s, "")
				body := f.labeled("2026-11-18T11:00:00Z", "implement")
				s.webhookDeliveries = &failingFirstRead{DeliveryStore: s.webhookDeliveries}
				if w := deliver(body, "d-1"); w.Code != http.StatusServiceUnavailable {
					t.Fatalf("an unreadable lane: code=%d body=%s, want 503", w.Code, w.Body.String())
				}
				w := deliver(body, "d-2")
				if n := runs.count(); n != 1 {
					t.Fatalf("the replay of the trigger the unreadable lane refused (redeliver to retry): launches=%d (code=%d body=%s), want 1", n, w.Code, w.Body.String())
				}
			})
			t.Run("a launch that failed", func(t *testing.T) {
				s, runs, _ := newDirectLaneServer(t)
				deliver := f.bind(t, s, "")
				body := f.labeled("2026-11-18T12:00:00Z", "implement")
				base := s.webhookLaunchBot
				fail := true
				s.webhookLaunchBot = func(ctx context.Context, bot string, vars map[string]string, repoURL, repoRef, pp string, a, b map[string]string) (string, error) {
					if fail {
						fail = false
						return "", errors.New("runner unavailable (transient)")
					}
					return base(ctx, bot, vars, repoURL, repoRef, pp, a, b)
				}
				// The tail acknowledges before it launches: the receipt does not
				// predict the result, the row does.
				if w := deliver(body, "d-1"); w.Code != http.StatusAccepted || runs.count() != 0 {
					t.Fatalf("the first delivery: code=%d body=%s launches=%d, want 202 and a launch that failed", w.Code, w.Body.String(), runs.count())
				}
				w := deliver(body, "d-2")
				if n := runs.count(); n != 1 {
					t.Fatalf("the replay of the trigger whose launch failed: launches=%d (code=%d body=%s), want 1", n, w.Code, w.Body.String())
				}
			})
		})
	}
}

// A holder of the webhook secret cannot disarm an issue's trigger with one
// forged delivery. A stamp too far ahead of the server is not read as a
// time: it orders against nothing, so the real gestures that follow are not
// "older than an event already seen".
//
// Mutations: drop the bound on the future in forgeIssueStamp → red on "three
// real gestures".
func TestForgejoIssues_AForgedFutureStampDoesNotDisarmTheTrigger(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	if w := h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{}, "9999-12-31T23:59:59Z"), "d-poison"); w.Code != http.StatusOK {
		t.Fatalf("the forged delivery: code=%d body=%s, want 200", w.Code, w.Body.String())
	}
	fjTriggerGestures(h, 3)
	if n := h.runs.count(); n != 3 {
		t.Fatalf("launches = %d after three real trigger gestures, want 3 — one forged delivery disarmed the issue's trigger", n)
	}
}

// A delivery the webhook does not answer for is not remembered either: the
// project and event gates come before the label memory, so a project outside
// the allowlist writes none — and the memory is not already poisoned when
// the operator admits it.
//
// Mutations: move the gates back after the label memory → red on "two real
// gestures on an admitted project".
func TestForgejoIssues_ARefusedProjectWritesNoLabelMemory(t *testing.T) {
	h := newFjIssues(t)
	h.cfg.ProjectAllowlist = []string{"acme/other"}
	w := h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{}, "9999-12-31T23:59:59Z"), "d-poison")
	if w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusFiltered {
		t.Fatalf("the forged delivery outside the project allowlist: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
	}
	if _, err := h.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42")); !errors.Is(err, webhooks.ErrNotFound) {
		t.Fatalf("the label memory after a delivery the project allowlist refused: %v, want ErrNotFound", err)
	}
	h.cfg.ProjectAllowlist = nil // the operator admits acme/widgets
	fjTriggerGestures(h, 2)
	if n := h.runs.count(); n != 2 {
		t.Fatalf("launches = %d after two real trigger gestures on an admitted project, want 2", n)
	}
}

// The forge's edit form saves labels, assignees and milestone in one request:
// another event of the same second can show the change's resulting set first.
// The label change then adds what that event made the issue gain — the
// trigger is not swallowed.
//
// Mutations: drop the same-second twin rule → red on "the label change after
// an assignment".
func TestForgejoIssues_ANonLabelEventOfTheSameSecondDoesNotSwallowTheTrigger(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	at := h.at(time.Minute)
	h.deliver(fjIssueBody("assigned", []string{"implement"}, at), "d-1")
	w := h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at), "d-2")
	if n := h.runs.count(); n != 1 {
		t.Fatalf("the label change, delivered after an assignment of the same second: code=%d body=%s launches=%d, want 1", w.Code, w.Body.String(), n)
	}
	// The other order needs no rule: the change is diffed, the assignment
	// adds nothing.
	h.runs.end("run-1")
	h.change()
	at2 := h.at(time.Minute)
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at2), "d-3"), "the label change delivered first")
	if w := h.deliver(fjIssueBody("assigned", []string{"implement"}, at2), "d-4"); w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusFiltered {
		t.Fatalf("the assignment delivered after: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
	}
	if n := h.runs.count(); n != 2 {
		t.Fatalf("launches = %d, want 2", n)
	}
}

// Never blind, the twin case too: when the same-second event that showed the
// set first was a first sight, which labels the change added cannot be told,
// and the row says so.
//
// Mutation: read a twin of an unknown issue as a known one → red on the
// reason.
func TestForgejoIssues_ASameSecondTwinOnAnUnknownIssueIsNeverGuessed(t *testing.T) {
	h := newFjIssues(t)
	at := h.at(time.Minute)
	h.deliver(fjIssueBody("assigned", []string{"implement"}, at), "d-1")
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at), "d-2"),
		"the label change after a first-sight assignment", issueLabelsTwinUnknown)
	if n := h.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
	// A twin that touches no trigger label is ordinary traffic.
	quiet := newFjIssues(t)
	atq := quiet.at(time.Minute)
	quiet.deliver(fjIssueBody("assigned", []string{"docs"}, atq), "d-1")
	wantFilteredReason(t, quiet.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"docs"}, atq), "d-2"),
		"a first-sight twin adding no trigger label", issueLabelsNoTrigger)
}

// The key of an issue's memory is bounded: a signed delivery that names a
// huge project writes none, so a holder of the secret cannot buy durable
// storage one delivery at a time. The label change answers why.
//
// Mutation: drop the bound → red on "no memory row".
func TestForgejoIssues_AKeyTooLongIsNotRemembered(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	huge := strings.Repeat("p", 1<<20)
	body := strings.Replace(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, h.at(time.Minute)), `"full_name": "acme/widgets"`, `"full_name": "`+huge+`"`, 1)
	wantFilteredReason(t, h.deliver(body), "a label change on a huge project", issueLabelsKeyTooLong)
	if _, err := h.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", huge, "issue:42")); !errors.Is(err, webhooks.ErrNotFound) {
		t.Fatalf("the memory of the huge project: %v, want ErrNotFound", err)
	}
	if n := h.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
}

// An opening — with the zero-touch lane on or off — needs no label memory:
// a memory that cannot be written does not refuse it, as on GitHub. Any
// issues event that is not a label change only feeds the memory.
//
// Mutations: refuse a non-label event again when the memory fails to read or
// to write → red on both cases.
func TestForgejoIssues_AnOpeningNeedsNoLabelMemory(t *testing.T) {
	for name, zeroTouch := range map[string]bool{"zero-touch on": true, "zero-touch off": false} {
		t.Run(name, func(t *testing.T) {
			h := newFjIssues(t)
			h.cfg.AutoImplementOnOpen = zeroTouch
			h.cfg.AuthorAllowlist = []string{"alice"}
			h.s.webhookIssueLabels = fjFailingLabels{IssueLabelStore: h.s.webhookIssueLabels, failRemember: true}
			w := h.opened("implement")
			if !zeroTouch {
				if w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusFiltered {
					t.Fatalf("an opening while the memory cannot be written: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
				}
				return
			}
			wantLaunched(t, w, "an opening while the memory cannot be written")
		})
	}
	t.Run("an edit while the memory cannot be read", func(t *testing.T) {
		h := newFjIssues(t)
		h.s.webhookIssueLabels = fjFailingLabels{IssueLabelStore: h.s.webhookIssueLabels, failGet: true}
		if w := h.deliver(fjIssueBody("edited", []string{"docs"}, h.at(time.Minute))); w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusFiltered {
			t.Fatalf("an edit while the memory cannot be read: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
		}
	})
}

// A delivery the event or the project allowlist filters is refused before
// anything is remembered — and a memory that cannot be written changes
// nothing for it: the webhook does not answer for it at all.
//
// Mutations: move a gate back after the label memory → red on "reached the
// label memory".
func TestForgejoIssues_AGatedOffDeliveryTouchesNoLabelMemory(t *testing.T) {
	for name, narrow := range map[string]func(cfg *webhooks.Config){
		"the issues event gated off":        func(cfg *webhooks.Config) { cfg.EventAllowlist = []string{"pull_request"} },
		"the project outside the allowlist": func(cfg *webhooks.Config) { cfg.ProjectAllowlist = []string{"acme/gadgets"} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newFjIssues(t)
			narrow(&h.cfg)
			for _, w := range []*httptest.ResponseRecorder{h.opened(), h.change("implement")} {
				if w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusFiltered {
					t.Fatalf("a gated-off delivery: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
				}
			}
			if _, err := h.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42")); !errors.Is(err, webhooks.ErrNotFound) {
				t.Fatalf("a gated-off delivery reached the label memory: %v, want ErrNotFound", err)
			}
			k := newFjIssues(t)
			narrow(&k.cfg)
			k.s.webhookIssueLabels = fjFailingLabels{IssueLabelStore: k.s.webhookIssueLabels, failRemember: true}
			if w := k.change("implement"); w.Code != http.StatusOK {
				t.Fatalf("a gated-off label change while the memory cannot be written: code=%d body=%s, want 200", w.Code, w.Body.String())
			}
		})
	}
}

// The memory assumes every delivery arrived. A removal the forge could not
// deliver leaves the set as the last event showed it, so the re-application
// is read as no change — and the row says what to do instead of a bare
// "no trigger label".
//
// Mutation: drop the unchanged-set reason → red on the reason.
func TestForgejoIssues_AnAppliedAgainAfterAnUndeliveredRemovalSaysWhy(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, h.at(time.Minute)), "d-1"), "the first application")
	h.runs.end("run-1")
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, h.at(time.Hour)), "d-2"),
		"the label applied again, the removal never delivered", issueLabelsSetUnchanged)
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1 — nothing is guessed", n)
	}
	// The gesture the row names launches.
	h.change()
	wantLaunched(t, h.change("implement"), "the label applied after a delivered removal")
}

// A refusal the operator can lift — the bot enters the webhook's scope — is
// followed by the replay GitHub answers with a launch.
func TestForgejoIssues_AReplayAfterAScopeRefusalLaunches(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	h.cfg.BotIDs = nil
	body := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, h.at(time.Minute))
	if w := h.deliver(body, "d-1"); w.Code != http.StatusForbidden {
		t.Fatalf("while the bot is outside the scope: code=%d body=%s, want 403", w.Code, w.Body.String())
	}
	h.cfg.BotIDs = []string{"feature-dev"}
	wantLaunched(t, h.deliver(body, "d-2"), "the replayed label change once the scope admits the bot")
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

// ADR-172 step 5, on the third forge: a partial answer's redelivery still
// starts the bot it left unclaimed — the replay of the last change takes the
// router, which answers per bot.
func TestSpineIssueLabel_ForgejoPartialRedeliveryStartsTheUnclaimedBot(t *testing.T) {
	bots := []spineBotDecl{
		{bot: "nestor", mode: bundle.ExecutionDirect, labels: []string{"*-chaos"}},
		{bot: "saboteur", mode: bundle.ExecutionDirect, labels: []string{"*-chaos"}},
	}
	f := newSpineRollForgejoDirectFixture(t, bots...)
	f.spineFlip(t, bots...)
	wantLaunched(t, f.deliver(f.body("run-chaos"), "d-0"), "the first application")
	rows, err := f.s.webhookDeliveries.ListByWebhook(context.Background(), f.cfg.TenantID, f.cfg.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.BotID == "saboteur" && r.RunID != "" {
			f.runs.end(r.RunID)
		}
	}
	armed := &atomic.Bool{}
	armed.Store(true)
	f.s.webhookDeliveries = failBotDeliveries{DeliveryStore: f.s.webhookDeliveries, bot: "saboteur", armed: armed}
	second := f.body("run-chaos")
	if w := f.deliver(second, "d-1"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the second application with saboteur's store down: code=%d body=%s, want 503 partial", w.Code, w.Body.String())
	}
	armed.Store(false)
	before := f.launchesByBot("saboteur")
	wantLaunched(t, f.deliver(second, "d-1"), "the redelivery")
	if got := f.launchesByBot("saboteur") - before; got != 1 {
		t.Fatalf("saboteur launched %d time(s) by the redelivery, want 1 — the 503 asked for a redelivery that completes the fan-out", got)
	}
	if got := f.launchesByBot("nestor"); got != 1 {
		t.Fatalf("nestor launches = %d, want 1 — absorbed by its serving claim, twice", got)
	}
}

// An issue's creation notifies its labels, its assignees and its milestone in
// one go, and an API edit of an issue notifies its title, its assignees and
// its milestone in one request: several events of one second, whose
// deliveries need not keep their order. Each non-label event of that second
// gains nothing by itself; the label change still adds what the first one
// showed the issue gain.
//
// Mutations: let a second event of the second replace the first one's gain
// by its own empty difference → red on "the label change after two events of
// its second" (nothing launched) and on the unknown issue's reason.
func TestForgejoIssues_ASecondEventOfTheSameSecondKeepsTheChangeItsGain(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	at := h.at(time.Minute)
	h.event("assigned", []string{"implement"}, at)
	h.event("milestoned", []string{"implement"}, at)
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at), "d-3"),
		"the label change after two events of its second")
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
	// Never blind, the second time too.
	quiet := newFjIssues(t)
	atq := quiet.at(time.Minute)
	quiet.event("assigned", []string{"implement"}, atq)
	quiet.event("milestoned", []string{"implement"}, atq)
	wantFilteredReason(t, quiet.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, atq), "d-3"),
		"the label change after two first-sight events of its second", issueLabelsTwinUnknown)
	if n := quiet.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
}

// Two label changes of one second, delivered after an event showed their
// final set: each is credited with what it added, whatever the arrival
// order. Read against the last event, the first added nothing against the
// final set and its label was not launched.
//
// Mutations: read a change against the last event instead of the second's
// start → red on "the first change, delivered after the final set".
func TestForgejoIssues_TwoChangesOfOneSecondLaunchEachItsLabel(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	at := h.at(time.Minute)
	h.event("assigned", []string{"bug", "implement"}, at) // their final set, shown first
	first := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at)
	wantLaunched(t, h.deliver(first, "d-1"), "the first change, delivered after the final set")
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"bug", "implement"}, at), "d-2"), "the second change")
	wantDuplicate(t, h.deliver(first, "d-3"), "the first change replayed", "run-1")
	if n, got := h.runs.count(), monthlyRuns(t, h.counter); n != 2 || got != 2 {
		t.Fatalf("launches = %d, monthly runs = %d, want 2 and 2", n, got)
	}
}

// An event that changes no label, written before its second's label change
// and delivered after it, shows the issue as it was before the change. It
// moves nothing: the issue's next change does not launch again for a label
// that never left.
//
// Mutations: let such an event replace the remembered set → red on "an
// unrelated label added in a later second" (a second launch); let it write
// at all → red on "the memory after the older event".
func TestForgejoIssues_AnOlderEventOfTheSecondDeliveredAfterTheChangeMovesNothing(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	at := h.at(time.Minute)
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at), "d-1"), "the label change, delivered first")
	h.event("assigned", nil, at)
	if rec, err := h.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42")); err != nil ||
		!slices.Equal(rec.Labels, []string{"implement"}) || !rec.Seen.IsChange || !slices.Equal(rec.Seen.Added, []string{"implement"}) {
		t.Fatalf("the memory after the older event: %+v (%v), want the change's labels and gain, untouched", rec, err)
	}
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement", "docs"}, h.at(time.Minute)), "d-3"),
		"an unrelated label added in a later second", issueLabelsNoTrigger)
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1 — the label never left the issue", n)
	}
}

// A label of the second's start that a change showed gone stays gone for
// the whole second: a change delivered after it may be older and still show
// the label. The issue loses two labels in one second — docs, then bug —
// and the forge delivers the two changes in reverse: applied again in the
// next second, bug launches.
//
// Mutations: recompute what is gone from each change of the second alone →
// red on "docs removed before it, delivered after" (no word of the order),
// and with the reason dropped too, on "bug applied again in the next
// second" (read as still there).
func TestForgejoIssues_ALabelShownGoneStaysGoneForItsSecond(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	wantLaunched(t, h.change("bug", "docs"), "bug applied")
	h.runs.end("run-1")
	at := h.at(time.Minute)
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelCleared, nil, at)), "bug removed, delivered first", issueLabelsNoTrigger)
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"bug"}, at)), "docs removed before it, delivered after", issueLabelsUnordered)
	wantLaunched(t, h.change("bug"), "bug applied again in the next second")
	if n := h.runs.count(); n != 2 {
		t.Fatalf("launches = %d, want 2", n)
	}
}

// A label applied in the creation's second, its change delivered before the
// opening, is a first sight then; once the opening says where the second
// started, the label is owed — the issue was not created with it, and no
// change was credited with it — and the issue's next label change that
// still shows it launches it, once.
//
// Mutations: let a second that holds the opening owe nothing → red on "the
// next change" (no launch).
func TestForgejoIssues_ACreationSecondGestureBeforeTheOpeningIsOwed(t *testing.T) {
	h := newFjIssues(t)
	at := "2026-12-18T09:00:00Z"
	wantFilteredReason(t, h.deliver(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"implement"}, at)),
		"the label applied in the creation's second, delivered before the opening", issueLabelsFirstSight)
	h.deliver(fjIssueBodyCreated(at, "opened", nil, at))
	wantLaunched(t, h.deliver(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"docs", "implement"}, "2026-12-18T09:01:00Z")), "the next change")
	h.runs.end("run-1")
	wantFilteredReason(t, h.deliver(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"implement"}, "2026-12-18T09:02:00Z")),
		"docs removed", issueLabelsNoTrigger)
}

// A label applied and removed in one second may read as still there when
// applied again — unless an event in between showed it gone: then its next
// application launches.
//
// Mutations: let a second whose events changed no label start from where
// the previous one started → red on "applied again after an event showed it
// gone" (no launch).
func TestForgejoIssues_AnEventShowingALabelGoneLetsItsNextApplicationLaunch(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	at := h.at(time.Minute)
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at)), "the label applied")
	h.runs.end("run-1")
	h.deliver(fjIssueBody(prforge.IssueActionLabelCleared, nil, at))
	h.event("assigned", nil, h.at(time.Minute))
	wantLaunched(t, h.change("implement"), "applied again after an event showed it gone")
}

// heldIssueLabels holds the first Get after it is armed until released:
// the delivery that made it has read the record and judges it while
// another delivery is handled.
type heldIssueLabels struct {
	webhooks.IssueLabelStore
	mu      sync.Mutex
	armed   bool
	read    chan struct{}
	release chan struct{}
}

func (h *heldIssueLabels) Get(ctx context.Context, key string) (webhooks.IssueLabels, error) {
	rec, err := h.IssueLabelStore.Get(ctx, key)
	h.mu.Lock()
	armed := h.armed
	h.armed = false
	h.mu.Unlock()
	if armed {
		close(h.read)
		<-h.release
	}
	return rec, err
}

// Two deliveries of one second handled at once — the label change, and an
// older event of its second — are judged one after the other, whichever
// read the record first: the one whose record moved while it judged reads
// it again. The memory never ends on the older event's set, and the label
// launches once.
//
// An event of a later second that loses the race is judged again too, and
// remembered: the memory ends on the newer event.
//
// Mutations: let a write ignore the revision it was judged against (either
// twin) → red on "the memory after the second" (the older event's set)
// when the older event reads first; skip an event whose record moved
// instead of judging it again → red on "the newer event, remembered".
func TestForgejoIssues_TwoDeliveriesOfOneSecondHandledAtOnceAreJudgedInTurn(t *testing.T) {
	t.Run("an event of the next second read first", func(t *testing.T) {
		h := newFjIssues(t)
		held := &heldIssueLabels{IssueLabelStore: h.s.webhookIssueLabels, read: make(chan struct{}), release: make(chan struct{})}
		h.s.webhookIssueLabels = held
		h.deliver(fjIssueBody("opened", nil, "2026-12-18T09:00:00Z"))
		held.mu.Lock()
		held.armed = true
		held.mu.Unlock()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- h.deliver(fjIssueBody("assigned", []string{"implement"}, "2026-12-18T09:02:00Z"), "d-newer")
		}()
		<-held.read
		wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, "2026-12-18T09:01:00Z"), "d-change"), "the change")
		close(held.release)
		<-done
		rec, err := h.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42"))
		if err != nil || !rec.IssueUpdatedAt.Equal(time.Date(2026, 12, 18, 9, 2, 0, 0, time.UTC)) {
			t.Fatalf("the newer event, remembered: %+v (%v), want the memory at 09:02", rec, err)
		}
	})
	at := "2026-12-18T09:01:00Z"
	for _, older := range []struct{ name, body string }{
		{"an event that changes no label", fjIssueBody("assigned", nil, at)},
		{"an older label change", fjIssueBody(prforge.IssueActionLabelUpdated, []string{"docs"}, at)},
	} {
		change := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"docs", "implement"}, at)
		for _, first := range []string{"older", "change"} {
			t.Run(older.name+"/"+first+" read first", func(t *testing.T) {
				h := newFjIssues(t)
				held := &heldIssueLabels{IssueLabelStore: h.s.webhookIssueLabels, read: make(chan struct{}), release: make(chan struct{})}
				h.s.webhookIssueLabels = held
				h.deliver(fjIssueBody("opened", nil, "2026-12-18T09:00:00Z"))
				held.mu.Lock()
				held.armed = true
				held.mu.Unlock()
				inFlight, other := older.body, change
				if first == "change" {
					inFlight, other = change, older.body
				}
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- h.deliver(inFlight, "d-in-flight") }()
				<-held.read
				h.deliver(other, "d-other")
				close(held.release)
				<-done
				if n := h.runs.count(); n != 1 {
					t.Fatalf("launches = %d after the second, want 1", n)
				}
				rec, err := h.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42"))
				if err != nil || !slices.Equal(rec.Labels, []string{"docs", "implement"}) || !slices.Contains(rec.Second.Credited, "implement") {
					t.Fatalf("the memory after the second: %+v (%v), want the change's labels and its credit", rec, err)
				}
				h.runs.end("run-1")
				wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"docs", "implement", "ui"}, "2026-12-18T09:05:00Z")),
					"an unrelated label added later", issueLabelsNoTrigger)
			})
		}
	}
}

// A record that other deliveries keep writing is read and judged a bounded
// number of times: then a label change is refused retryably (the forge's
// replay judges it again), and any other event is skipped and said.
//
// Mutations: retry for ever → the test hangs; give up without a word → red
// on the log line.
func TestForgejoIssues_ALabelMemoryThatKeepsMovingRefusesRetryably(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	logs := fjQuiet(h)
	h.s.webhookIssueLabels = &movingIssueLabels{IssueLabelStore: h.s.webhookIssueLabels}
	if w := h.change("implement"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a label change: code=%d body=%s, want 503", w.Code, w.Body.String())
	}
	if w := h.event("assigned", []string{"implement"}, h.at(time.Minute)); w.Code != http.StatusOK {
		t.Fatalf("an event that changes no label: code=%d body=%s, want 200", w.Code, w.Body.String())
	}
	if !strings.Contains(logs.String(), "moved under concurrent deliveries") {
		t.Fatalf("log = %q, want the skipped event said", logs.String())
	}
	if n := h.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
}

// movingIssueLabels is a label memory another delivery always writes first.
type movingIssueLabels struct{ webhooks.IssueLabelStore }

func (movingIssueLabels) Remember(context.Context, webhooks.IssueLabels) (bool, error) {
	return false, webhooks.ErrIssueLabelsMoved
}

// A limit of the label memory (ADR-192): a label the second started with,
// removed and applied again within that second, is not launched by its
// re-application — the memory cannot tell it from an older change delivered
// late — and the row says so. The issue's next label change that still
// shows the label launches it, once.
//
// Mutations: drop the reason → red on "applied again in the second it was
// removed in" (the reason); carry what is gone into the next second → red on
// "docs removed" (a second launch for one application); carry every label
// the previous second ended on → red on "an unrelated label added a minute
// later" when an event comes between (never launched).
func TestForgejoIssues_ALabelRemovedAndAppliedAgainWithinASecondLaunchesAtTheNextChange(t *testing.T) {
	// An event that changes no label may come between: it shows the label,
	// and the launch is still owed.
	for _, between := range []string{"", "assigned", "edited", "closed", "milestoned"} {
		t.Run("between="+between, func(t *testing.T) {
			h := newFjIssues(t)
			h.opened()
			wantLaunched(t, h.change("implement"), "the label applied")
			h.runs.end("run-1")
			at := h.at(time.Minute)
			wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelCleared, nil, at)), "the label removed", issueLabelsNoTrigger)
			wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at)),
				"applied again in the second it was removed in", issueLabelsUnordered)
			if between != "" {
				h.event(between, []string{"implement"}, h.at(time.Minute))
			}
			wantLaunched(t, h.change("docs", "implement"), "an unrelated label added a minute later")
			h.runs.end("run-2")
			wantFilteredReason(t, h.change("implement"), "docs removed", issueLabelsNoTrigger)
			if n := h.runs.count(); n != 2 {
				t.Fatalf("launches = %d, want 2 — one per application", n)
			}
		})
	}
}

// An issue's opening replayed inside its own second says where the second
// started and keeps what the second's changes were credited with: a later
// change of that second does not launch the label again.
//
// Mutations: let an opening of the same second rebuild the second's record
// → red on "a later change of the second, after the replayed opening" (a
// second launch).
func TestForgejoIssues_AnOpeningReplayedInItsSecondKeepsTheSecondsCredit(t *testing.T) {
	h := newFjIssues(t)
	at, _ := h.created()
	opening := fjIssueBodyCreated(at, "opened", nil, at)
	wantLaunched(t, h.deliver(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"implement"}, at), "d-1"), "the label applied in the creation's second")
	h.runs.end("run-1")
	h.deliver(opening, "d-2")
	wantFilteredReason(t, h.deliver(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"docs", "implement"}, at), "d-3"),
		"a later change of the second, after the replayed opening", issueLabelsCreditedTwin)
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

// A record stamped before the issue was created belongs to another issue
// that bore the same number — a project re-created under the same path, a
// repository renamed onto it. The new issue's creation label event,
// delivered before its opening, is a first sight, as the limit says: the
// old issue's labels are no start to diff against.
//
// Mutations: read such a record as the issue's own → red on "the new
// issue's creation label event" (a launch).
func TestForgejoIssues_ARecordOfAnEarlierIssueOfTheSameNumberIsNotThisIssues(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	h.change() // the old issue #42 ends with no label
	at := h.at(24 * time.Hour)
	wantFilteredReason(t, h.deliver(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"implement"}, at)),
		"the new issue's creation label event", issueLabelsFirstSight)
	if n := h.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
}

// Two trigger labels applied by two changes of one second, delivered in
// reverse: the later change shows both, and is credited with both — the
// legacy lane launches once, for the first label the gate admits. The
// earlier change's row says another change of its second was credited with
// its label, not that it added none.
//
// Its replay inside the second answers the same.
//
// Mutations: drop the reason → red on "the earlier change, delivered after"
// (the reason); judge the replay without the second's credit → red on "that
// change replayed".
func TestForgejoIssues_TwoTriggersByTwoChangesOfOneSecondDeliveredInReverse(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	at := h.at(time.Minute)
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"bug", "implement"}, at)), "the later change, delivered first")
	earlier := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at)
	wantFilteredReason(t, h.deliver(earlier, "d-1"),
		"the earlier change, delivered after", issueLabelsCreditedTwin)
	wantFilteredReason(t, h.deliver(earlier, "d-2"), "that change replayed", issueLabelsCreditedTwin)
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

// The replay of a change answered unordered answers it again, inside its
// second.
//
// Mutations: skip the order in the replay → red on "that change replayed"
// (another reason).
func TestForgejoIssues_TheReplayOfAnUnorderedChangeAnswersItAgain(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	wantLaunched(t, h.change("implement"), "the label applied")
	h.runs.end("run-1")
	at := h.at(time.Minute)
	h.deliver(fjIssueBody(prforge.IssueActionLabelCleared, nil, at))
	again := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at)
	wantFilteredReason(t, h.deliver(again, "d-1"), "applied again in the second it was removed in", issueLabelsUnordered)
	wantFilteredReason(t, h.deliver(again, "d-2"), "that change replayed", issueLabelsUnordered)
}

// A limit of the label memory (ADR-192): a label removed in the very second
// it was applied in is kept. Inside one second the memory does not tell
// which change came last — a removal delivered before the application it
// follows would otherwise launch that label twice — so the label applied
// again later reads as still there, and the row says why. Removed in a
// second of its own, it launches again.
//
// Mutations: read a label the second applied and showed gone as gone → red
// on "applied again a minute later" (a launch).
func TestForgejoIssues_ALabelRemovedInTheSecondOfItsApplicationIsReadAsStillThere(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	at := h.at(time.Minute)
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at)), "the label applied")
	h.runs.end("run-1")
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelCleared, nil, at)),
		"the label removed in the second it was applied in", issueLabelsNoTrigger)
	wantFilteredReason(t, h.change("implement"), "applied again a minute later", issueLabelsSetUnchanged)
	wantFilteredReason(t, h.change(), "removed in a second of its own", issueLabelsNoTrigger)
	wantLaunched(t, h.change("implement"), "applied again after that removal")
	if n := h.runs.count(); n != 2 {
		t.Fatalf("launches = %d, want 2", n)
	}
}

// The label change a creation notifies can be stamped in the second after
// its opening's, and a payload can carry no created_at: the label was
// present at the opening all the same. Under the zero-touch lane the row
// says so, and nothing is logged.
//
// Mutations: read the creation's second from the equality of two stamps →
// red on the boundary case; from created_at alone → red on the absent one.
func TestForgejoIssues_TheCreationsLabelChangeIsRecognizedAcrossASecondBoundary(t *testing.T) {
	for name, stamps := range map[string][2]string{
		"stamped in the second after the opening": {"2026-12-18T09:59:59Z", "2026-12-18T10:00:00Z"},
		"a payload without a created_at":          {"", "2026-12-18T09:59:59Z"},
	} {
		created, changeAt := stamps[0], stamps[1]
		t.Run(name, func(t *testing.T) {
			h := newFjIssues(t)
			h.cfg.AutoImplementOnOpen = true
			h.cfg.AuthorAllowlist = []string{"alice"}
			logs := fjQuiet(h)
			wantLaunched(t, h.deliver(fjIssueBodyCreated(created, "opened", []string{"implement"}, "2026-12-18T09:59:59Z"), "d-1"), "the opening")
			wantFilteredReason(t, h.deliver(fjIssueBodyCreated(created, prforge.IssueActionLabelUpdated, []string{"implement"}, changeAt), "d-2"),
				"the creation's label change", issueLabelsAtOpening)
			if n := h.runs.count(); n != 1 || strings.Contains(logs.String(), "label change") {
				t.Fatalf("launches = %d (want 1, the opening), log = %q, want no line about a label change", n, logs.String())
			}
		})
	}
}

// An issue's creation notifies its label change in the same second as its
// opening, its assignees in between: the label was present when the issue
// opened, which is no label gesture. Without the zero-touch lane the row says
// so and names the gesture; with it the opening is the trigger, and the
// creation's label event is ordinary traffic — no advice, no warning.
//
// Mutations: read the opening as a first sight → red on "the creation's label
// change" (the first-sight reason); read the creation's label change as one
// to advise under the zero-touch lane → red on its reason and on the warning.
func TestForgejoIssues_TheLabelChangeOfACreationIsNoGesture(t *testing.T) {
	t.Run("without the zero-touch lane", func(t *testing.T) {
		h := newFjIssues(t)
		logs := fjQuiet(h)
		at, w := h.created("implement")
		if w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusFiltered {
			t.Fatalf("the opening with the label: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
		}
		h.event("assigned", []string{"implement"}, at)
		wantFilteredReason(t, h.creationChange(at, "implement"), "the creation's label change", issueLabelsSetUnchanged)
		if n := h.runs.count(); n != 0 || !strings.Contains(logs.String(), issueLabelsSetUnchanged) {
			t.Fatalf("launches = %d (want 0), log = %q, want the warning that names the gesture", n, logs.String())
		}
		// The gesture the row names launches.
		h.change()
		wantLaunched(t, h.change("implement"), "the label applied after a removal")
	})
	t.Run("under the zero-touch lane", func(t *testing.T) {
		h := newFjIssues(t)
		h.cfg.AutoImplementOnOpen = true
		h.cfg.AuthorAllowlist = []string{"alice"}
		logs := fjQuiet(h)
		at, w := h.created("implement")
		wantLaunched(t, w, "the opening")
		h.event("milestoned", []string{"implement"}, at)
		wantFilteredReason(t, h.creationChange(at, "implement"), "the creation's label change", issueLabelsAtOpening)
		if n := h.runs.count(); n != 1 || strings.Contains(logs.String(), "label change") {
			t.Fatalf("launches = %d (want 1, the opening), log = %q, want no line about a label change", n, logs.String())
		}
		// A label change judged in that second makes the next one any other:
		// the same set again changed nothing, and the row says so.
		if w := h.deliver(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"docs", "implement"}, at), "d-3"); w.Code != http.StatusOK {
			t.Fatalf("an unrelated label applied in the creation second: code=%d body=%s, want 200 filtered", w.Code, w.Body.String())
		}
		again := strings.Replace(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"docs", "implement"}, at), `"login": "alice"`, `"login": "bob"`, 1)
		wantFilteredReason(t, h.deliver(again, "d-4"), "the same set again after a judged change", issueLabelsSetUnchanged)
		// The label applied later, after a removal, is a trigger of its own.
		h.runs.end("run-1")
		h.change()
		wantLaunched(t, h.change("implement"), "the label applied after a removal")
	})
	t.Run("the label change delivered before the opening", func(t *testing.T) {
		// The issue's labels are then unknown, and the row says the first
		// sight: nothing is guessed in either direction.
		h := newFjIssues(t)
		h.cfg.AutoImplementOnOpen = true
		h.cfg.AuthorAllowlist = []string{"alice"}
		at := h.at(time.Second)
		wantFilteredReason(t, h.creationChange(at, "implement"), "the creation's label change, delivered first", issueLabelsFirstSight)
		wantLaunched(t, h.deliver(fjIssueBodyCreated(at, "opened", []string{"implement"}, at), "d-2"), "the opening")
		if n := h.runs.count(); n != 1 {
			t.Fatalf("launches = %d, want 1", n)
		}
	})
}

// A label change failed after the label memory moved, and a later event
// showed its label gone — the removal was never delivered. The replay adds
// nothing of a label the memory has seen gone, and says so.
//
// Mutations: give the replay every label the change added, whatever the
// memory has shown since → red on "the replay" (a launch).
func TestForgejoIssues_AReplayAddsNothingOfALabelTheMemoryHasSeenGone(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	body := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, h.at(time.Minute))
	drained := make(chan struct{})
	close(drained)
	h.s.shutdown = drained
	if w := h.deliver(body, "d-1"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the first delivery, on a draining replica: code=%d body=%s, want 503", w.Code, w.Body.String())
	}
	h.s.shutdown = make(chan struct{})
	if w := h.event("closed", nil, h.at(time.Minute)); w.Code != http.StatusOK {
		t.Fatalf("the close, carrying no label: code=%d body=%s", w.Code, w.Body.String())
	}
	wantFilteredReason(t, h.deliver(body, "d-3"), "the replay of the change", issueLabelsSeenGone)
	if n := h.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0 — the label is gone from the issue", n)
	}
}

// A replay answers what the first delivery answered: a label change refused
// with a reason keeps it when its bytes come back.
//
// Mutations: answer a replayed change as one that added no trigger label →
// red on both reasons.
func TestForgejoIssues_AReplayKeepsTheReasonOfARefusedChange(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	wantLaunched(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, h.at(time.Minute)), "d-1"), "the first application")
	h.runs.end("run-1")
	unchanged := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, h.at(time.Hour))
	wantFilteredReason(t, h.deliver(unchanged, "d-2"), "the label applied again, the removal never delivered", issueLabelsSetUnchanged)
	wantFilteredReason(t, h.deliver(unchanged, "d-3"), "that change replayed", issueLabelsSetUnchanged)

	k := newFjIssues(t)
	at := k.at(time.Minute)
	k.event("assigned", []string{"implement"}, at)
	twin := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at)
	wantFilteredReason(t, k.deliver(twin, "d-1"), "the label change after a first-sight assignment", issueLabelsTwinUnknown)
	wantFilteredReason(t, k.deliver(twin, "d-2"), "that change replayed", issueLabelsFirstSight)
	if n := k.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
}

// The replay story holds for a change whose gain a same-second twin showed:
// what that twin gained is what the memory keeps for the change.
//
// Mutations: keep the change's own empty difference instead of the twin's
// gain → red on "the replay" (nothing launched).
func TestForgejoIssues_AReplayOfATwinChangeAfterAFailedDeliveryLaunchesOnce(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	at := h.at(time.Minute)
	h.event("assigned", []string{"implement"}, at)
	body := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at)
	h.s.webhookDeliveries = &failingFirstRead{DeliveryStore: h.s.webhookDeliveries}
	if w := h.deliver(body, "d-1"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the change while the lane cannot be read once: code=%d body=%s, want 503", w.Code, w.Body.String())
	}
	wantLaunched(t, h.deliver(body, "d-2"), "the replay of the change whose lane could not be read once")
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

// A label applied again while the previous run serves is absorbed, and its
// replay is a duplicate for as long as that absorption exists — also once a
// later change made it no longer the issue's last one, when the lane is read
// here rather than by the tail.
//
// Mutations: ignore the row that answers the event → red on "the replay of
// the absorbed application" (a filtered answer).
func TestForgejoIssues_AReplayOfAnAbsorbedChangeIsAnsweredByItsAbsorption(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	h.change("implement")
	h.change()
	absorbed, w := h.changeBody("implement")
	wantDuplicate(t, w, "the label applied again while run-1 serves", "run-1")
	wantFilteredReason(t, h.change("implement", "docs"), "an unrelated label added", issueLabelsNoTrigger)
	if w := h.deliver(absorbed, "d-2"); w.Code != http.StatusOK || laneResp(t, w)["status"] != webhooks.StatusDuplicate {
		t.Fatalf("the replay of the absorbed application, no longer the last change: code=%d body=%s, want 200 duplicate", w.Code, w.Body.String())
	}
	if n, got := h.runs.count(), monthlyRuns(t, h.counter); n != 1 || got != 1 {
		t.Fatalf("launches = %d, monthly runs = %d, want 1 and 1", n, got)
	}
}

// The memory holds a bounded label set — it keeps up to six sets drawn from
// one second's labels, and a forge's label names are short. A signed
// delivery naming a longer set is not remembered: the memory row stays small
// whatever the body cap allows, and a label change says why it launches
// nothing. The bound is the set as stored — many short names weigh their
// count — and holds for the labels one second's events showed together.
//
// Mutations: remember any set → red on "a label change naming a huge label"
// (the reason) and on the memory read back; refuse without a reason → red on
// the reason; weigh the names alone → red on "many short names"; bound only
// each delivery's own set → red on "a second whose events together
// overflow"; ignore the operator's bound → red on "a bound the operator
// raised"; drop the warning → red on "a bound that is no byte count".
func TestForgejoIssues_ALabelSetTooLargeIsNotRemembered(t *testing.T) {
	h := newFjIssues(t)
	huge := strings.Repeat("l", 1<<20)
	if w := h.deliver(fjIssueBody("opened", []string{huge}, h.at(time.Second)), "d-0"); w.Code != http.StatusOK {
		t.Fatalf("an opening naming a huge label: code=%d body=%s, want 200", w.Code, w.Body.String())
	}
	if _, err := h.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42")); !errors.Is(err, webhooks.ErrNotFound) {
		t.Fatalf("the memory after an opening naming a huge label: %v, want ErrNotFound", err)
	}
	wantFilteredReason(t, h.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, []string{huge}, h.at(time.Minute)), "d-1"),
		"a label change naming a huge label", issueLabelsSetTooLong)
	if _, err := h.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42")); !errors.Is(err, webhooks.ErrNotFound) {
		t.Fatalf("the memory after a label change naming a huge label: %v, want ErrNotFound", err)
	}
	if n := h.runs.count(); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
	// The bound is the set as stored: each name and its overhead.
	short := make([]string, issueLabelsSetMaxBytes/(4+issueLabelStoredOverhead)+1)
	for i := range short {
		short[i] = fmt.Sprintf("l%03d", i)
	}
	for _, c := range []struct {
		name     string
		set      []string
		remember bool
	}{
		{"a name of exactly the bound", []string{strings.Repeat("l", issueLabelsSetMaxBytes-issueLabelStoredOverhead)}, true},
		{"one byte over", []string{strings.Repeat("l", issueLabelsSetMaxBytes-issueLabelStoredOverhead+1)}, false},
		{"many short names", short, false},
		{"one short name fewer", short[1:], true},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := newFjIssues(t)
			k.deliver(fjIssueBody("opened", c.set, k.at(time.Second)))
			_, err := k.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42"))
			if remembered := err == nil; remembered != c.remember {
				t.Fatalf("%d labels weighing %d bytes: remembered = %v (%v), want %v", len(c.set), issueLabelsBytes(c.set), remembered, err, c.remember)
			}
		})
	}
	// The bound is the operator's to raise; a value that is no byte count is
	// said, and keeps the default.
	t.Run("a bound the operator raised", func(t *testing.T) {
		t.Setenv("ITERION_WEBHOOK_ISSUE_LABELS_MAX_BYTES", "16384")
		k := newFjIssues(t)
		k.opened()
		wantLaunched(t, k.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, append(slices.Clone(short), "implement"), k.at(time.Minute))),
			"a label change over the default bound")
	})
	t.Run("a bound that is no byte count", func(t *testing.T) {
		t.Setenv("ITERION_WEBHOOK_ISSUE_LABELS_MAX_BYTES", "16 KiB")
		k := newFjIssues(t)
		logs := fjQuiet(k)
		k.opened()
		wantFilteredReason(t, k.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, append(slices.Clone(short), "implement"), k.at(time.Minute))),
			"a label change over the default bound", issueLabelsSetTooLong)
		if !strings.Contains(logs.String(), `ITERION_WEBHOOK_ISSUE_LABELS_MAX_BYTES="16 KiB" is not a positive byte count`) {
			t.Fatalf("log = %q, want the ignored value said", logs.String())
		}
	})
	// Inside one second the memory keeps every label the second's events
	// showed: the sets of one second are bounded together. The issue is not
	// held up past that second.
	t.Run("a second whose events together overflow", func(t *testing.T) {
		k := newFjIssues(t)
		k.opened()
		half := func(prefix string) []string {
			set := make([]string, issueLabelsSetMaxBytes/2/(8+issueLabelStoredOverhead)+1)
			for i := range set {
				set[i] = fmt.Sprintf("%s%07d", prefix, i)
			}
			return set
		}
		at := k.at(time.Minute)
		k.event("assigned", half("a"), at)
		wantFilteredReason(t, k.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, append(half("b"), "implement"), at)),
			"the second's label change", issueLabelsSetTooLong)
		rec, err := k.s.webhookIssueLabels.Get(context.Background(), webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42"))
		if err != nil || !slices.Equal(rec.Labels, half("a")) {
			t.Fatalf("the memory after the refused change: %v (%v), want the first event's set", rec.Labels, err)
		}
		wantLaunched(t, k.deliver(fjIssueBody(prforge.IssueActionLabelUpdated, append(half("b"), "implement"), k.at(time.Minute))),
			"the same set, a second later")
	})
}

// A claim the direct lane made keeps answering once a board serves the lane.
// The replay of a change that is no longer the issue's last one names no
// added label, so no tail runs: the lane is read here, and answers with that
// claim — carded, as the tail answers a redelivery on a board lane.
//
// Mutations: answer it as the direct lane does → red on "the replay" (the
// body); read the lane as a direct one → red likewise.
func TestForgejoIssues_ADirectClaimAnswersCardedOnceABoardServesTheLane(t *testing.T) {
	h := newFjIssues(t)
	h.opened()
	first, w := h.changeBody("implement")
	wantLaunched(t, w, "the first application")
	wantFilteredReason(t, h.change("implement", "docs"), "an unrelated label added", issueLabelsNoTrigger)
	board, err := native.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.s.cfg.CloudBoardFor = func(string) native.BoardStore { return board }
	h.s.cfg.CloudBoardCoordinator = &boardmongo.Coordinator{}

	w = h.deliver(first, "d-2")
	resp := laneResp(t, w)
	row, err := h.s.webhookDeliveries.GetByIdempotencyKey(context.Background(),
		knowledge.ChecksumHex([]byte("fj|issue|t1|fjw|acme/widgets|42|implement")))
	if err != nil {
		t.Fatalf("the direct lane's claim: %v", err)
	}
	if w.Code != http.StatusOK || resp["status"] != "carded" || resp["bot"] != "feature-dev" || resp["delivery_id"] != row.ID {
		t.Fatalf("the replay once a board serves the lane: code=%d body=%s, want 200 carded naming the direct claim %s by feature-dev",
			w.Code, w.Body.String(), row.ID)
	}
	if cards := len(laneCards(t, board)); cards != 0 {
		t.Fatalf("cards = %d, want 0 — a replay cards nothing", cards)
	}
	if n := h.runs.count(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

// nthReadFails fails the n-th idempotency read of the store it wraps (1-based)
// and no other.
type nthReadFails struct {
	webhooks.DeliveryStore
	n  int
	so int
}

func (f *nthReadFails) GetByIdempotencyKey(ctx context.Context, key string) (webhooks.Delivery, error) {
	f.so++
	if f.so == f.n {
		return webhooks.Delivery{}, errors.New("mongo: server selection timeout")
	}
	return f.DeliveryStore.GetByIdempotencyKey(ctx, key)
}

// A replay of a change that is no longer the issue's last one reads the lane
// itself, with no tail behind it. A lane it cannot read — nor the claim that
// lane hands back — refuses the delivery as retryable: nothing is answered
// that a redelivery would contradict, and nothing is metered.
//
// Mutations: go on past a lane that cannot be read → red on "the lane cannot
// be read"; go on past a claim that cannot be read → red on "the claim cannot
// be read".
func TestForgejoIssues_AReplayedChangeWhileTheLaneIsUnreadableIsRefusedRetryably(t *testing.T) {
	for name, fail := range map[string]func(*Server){
		"the lane cannot be read": func(s *Server) { s.webhookDeliveries = failingDeliveries{s.webhookDeliveries} },
		"the claim cannot be read": func(s *Server) {
			s.webhookDeliveries = &nthReadFails{DeliveryStore: s.webhookDeliveries, n: 3}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFjIssues(t)
			h.opened()
			first, w := h.changeBody("implement")
			wantLaunched(t, w, "the first application")
			h.change("implement", "docs")
			mem := h.s.webhookDeliveries
			fail(h.s)
			if w := h.deliver(first, "d-2"); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("the replay of a change no longer the last one: code=%d body=%s, want 503", w.Code, w.Body.String())
			}
			rows, err := mem.ListByWebhook(context.Background(), "t1", "fjw", 20)
			if err != nil {
				t.Fatal(err)
			}
			named := 0
			for _, row := range rows {
				if row.Status == webhooks.StatusLaunchError && strings.Contains(row.Error, "trigger lane unavailable") {
					named++
				}
			}
			if named != 1 {
				t.Fatalf("launch_error rows naming the lane = %d, want 1 — the replay alone was refused", named)
			}
			if n, got := h.runs.count(), monthlyRuns(t, h.counter); n != 1 || got != 1 {
				t.Fatalf("launches = %d, monthly runs = %d, want 1 and 1", n, got)
			}
		})
	}
}
