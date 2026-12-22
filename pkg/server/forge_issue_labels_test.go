package server

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/knowledge"

	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// forgeIssueStamp orders instants, whatever zone the forge stamped them in —
// never as bytes, which would rank 11:15+01:00 after 10:15Z though both are
// the same instant — and reads no time in a stamp too far ahead of the
// server.
//
// Mutations: answer one fixed instant for every stamp → red on "absent";
// refuse a zone offset → red on "a stamp west of UTC"; drop the bound on the
// future → red on "a stamp years ahead".
func TestForgeIssueStamp(t *testing.T) {
	utc := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
	for name, tc := range map[string]struct {
		raw  string
		want time.Time
	}{
		"UTC":                      {"2026-12-18T10:15:22Z", utc},
		"a stamp one hour off UTC": {"2026-12-18T11:15:22+01:00", utc},
		"a stamp west of UTC":      {"2026-12-18T05:15:22-05:00", utc},
		"with nanoseconds":         {"2026-12-18T10:15:22.123456789Z", utc.Add(123456789)},
		"padded":                   {"  2026-12-18T10:15:22Z ", utc},
		"ahead by a minute":        {"2026-12-18T10:16:22Z", utc.Add(time.Minute)},
		"ahead by the whole skew":  {"2026-12-18T11:15:22Z", utc.Add(issueLabelFutureSkew)},
		"ahead past the skew":      {"2026-12-18T11:15:23Z", time.Time{}},
		"a stamp years ahead":      {"9999-12-31T23:59:59Z", time.Time{}},
		"absent":                   {"", time.Time{}},
		"not a stamp":              {"today", time.Time{}},
		"a date alone":             {"2026-12-18", time.Time{}},
	} {
		if got := forgeIssueStamp(tc.raw, utc); !got.Equal(tc.want) {
			t.Errorf("%s: forgeIssueStamp(%q) = %v, want %v", name, tc.raw, got, tc.want)
		}
	}
}

// forgejoIssueLabels at the function: what one delivery adds against the
// memory, what it seeds, and what it refuses to say.
//
// Mutations: a first sight diffed against an empty set → red on "a first
// sight"; a `labeled` payload ignored → red on "a GitHub-shaped labeled".
func TestForgejoIssueLabels_ReadsAgainstTheMemory(t *testing.T) {
	s := newWebhookTestServer(t)
	cfg := webhooks.Config{ID: "fjw", TenantID: "t1", Provider: webhooks.ProviderForgejo}
	ctx := context.Background()
	// readHash is read under a given body hash ("" = the body's own): a
	// replay carries the first delivery's.
	readHash := func(action string, labels []string, stamp, hash string) issueLabelChange {
		t.Helper()
		body := fjIssueBody(action, labels, stamp)
		p, err := prforge.ParseIssues([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if hash == "" {
			hash = knowledge.ChecksumHex([]byte(body))
		}
		ch, rerr := s.forgejoIssueLabels(ctx, cfg, p, prforgeIssueMeta(p), hash)
		if rerr != nil {
			t.Fatalf("forgejoIssueLabels(%s %v): %v", action, labels, rerr)
		}
		return ch
	}
	read := func(action string, labels []string, stamp string) issueLabelChange {
		t.Helper()
		return readHash(action, labels, stamp, "")
	}
	// A clock by the second: next moves to the next second, at is the
	// current one.
	clock := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
	next := func() string {
		clock = clock.Add(time.Second)
		return clock.Format(time.RFC3339)
	}
	at := func() string { return clock.Format(time.RFC3339) }
	t0 := next()

	// An opening seeds the memory and adds nothing.
	if ch := read("opened", []string{}, t0); ch.added != nil || ch.changed || ch.firstSight || ch.stale {
		t.Fatalf("an opening: %+v, want no change", ch)
	}
	// A first sight says so and names nothing.
	s.webhookIssueLabels = webhooks.NewMemoryIssueLabelStore()
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, next()); !ch.firstSight || ch.added != nil {
		t.Fatalf("a first sight: %+v, want firstSight and no added label", ch)
	}
	// It seeded the memory: a change of a later second is a known difference.
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement", "docs"}, next()); ch.firstSight || !slices.Equal(ch.added, []string{"docs"}) {
		t.Fatalf("after the first sight: %+v, want docs added", ch)
	}
	// A GitHub-shaped payload names its label and is taken at its word, not
	// diffed: here the set it shows adds nothing against the memory.
	named, err := prforge.ParseIssues([]byte(strings.Replace(
		fjIssueBody("labeled", []string{"implement", "docs"}, next()), `"sender":`, `"label": {"name": "bug"}, "sender":`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if ch, rerr := s.forgejoIssueLabels(ctx, cfg, named, prforgeIssueMeta(named), knowledge.ChecksumHex([]byte(fjIssueBody("labeled", []string{"implement", "docs"}, at())+named.LabelName))); rerr != nil || !slices.Equal(ch.added, []string{"bug"}) || ch.changed {
		t.Fatalf("a GitHub-shaped labeled: %+v (%v), want [bug] added and no set change", ch, rerr)
	}
	// A cleared set is a change that adds nothing, and moves the memory.
	if ch := read(prforge.IssueActionLabelCleared, []string{}, next()); !ch.changed || len(ch.added) != 0 {
		t.Fatalf("a cleared set: %+v, want a change adding nothing", ch)
	}
	// The delivery of an older state is stale and adds nothing, though its
	// difference against the memory names a label.
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t0); !ch.stale || ch.added != nil {
		t.Fatalf("an older delivery: %+v, want stale and no added label", ch)
	}
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, next()); !slices.Equal(ch.added, []string{"implement"}) {
		t.Fatalf("after the older delivery: added = %v, want [implement] — the older one moved nothing", ch.added)
	}
	// A payload that names no set is remembered not at all.
	bare := prforge.ParsedIssue{Action: prforge.IssueActionLabelUpdated, ProjectPath: "acme/widgets", IssueNumber: 42, UpdatedAt: at()}
	if ch, rerr := s.forgejoIssueLabels(ctx, cfg, bare, prforgeIssueMeta(bare), "bare-hash"); rerr != nil || ch.added != nil {
		t.Fatalf("a label change naming no set: %+v (%v), want nothing added", ch, rerr)
	}
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement", "docs"}, next()); !slices.Equal(ch.added, []string{"docs"}) {
		t.Fatalf("after a change naming no set: added = %v, want [docs] — the memory was left alone", ch.added)
	}
}

// fjLabelReader reads one delivery of issue 42 against a fresh server's
// memory, under its body's hash unless a replay's is given.
func fjLabelReader(t *testing.T) (read func(action string, labels []string, at time.Time, replayOf ...string) issueLabelChange, raw func(body string) issueLabelChange, rec func() webhooks.IssueLabels) {
	t.Helper()
	s := newWebhookTestServer(t)
	cfg := webhooks.Config{ID: "fjw", TenantID: "t1", Provider: webhooks.ProviderForgejo}
	key := webhooks.IssueLabelsKey("t1", "fjw", "acme/widgets", "issue:42")
	read = func(action string, labels []string, at time.Time, replayOf ...string) issueLabelChange {
		t.Helper()
		body := fjIssueBody(action, labels, at.Format(time.RFC3339))
		p, err := prforge.ParseIssues([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		hash := knowledge.ChecksumHex([]byte(body))
		if len(replayOf) > 0 {
			hash = knowledge.ChecksumHex([]byte(replayOf[0]))
		}
		ch, rerr := s.forgejoIssueLabels(context.Background(), cfg, p, prforgeIssueMeta(p), hash)
		if rerr != nil {
			t.Fatalf("forgejoIssueLabels(%s %v): %v", action, labels, rerr)
		}
		return ch
	}
	raw = func(body string) issueLabelChange {
		t.Helper()
		p, err := prforge.ParseIssues([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		ch, rerr := s.forgejoIssueLabels(context.Background(), cfg, p, prforgeIssueMeta(p), knowledge.ChecksumHex([]byte(body)))
		if rerr != nil {
			t.Fatalf("forgejoIssueLabels: %v", rerr)
		}
		return ch
	}
	rec = func() webhooks.IssueLabels {
		t.Helper()
		got, err := s.webhookIssueLabels.Get(context.Background(), key)
		if err != nil {
			t.Fatalf("read the memory: %v", err)
		}
		return got
	}
	return read, raw, rec
}

// The forge's replay of the last change judged adds what that change added
// then — after a later non-label event too, as long as it shows the change's
// labels on the issue — and it does not move the memory back.
//
// Mutations: never remember the change's hash → red on "the replay"; never
// remember what it added → red likewise; let a replay fall through to the
// memory → red on "the replay after a later event" (stale, adding nothing).
func TestForgejoIssueLabels_AReplayAddsWhatTheChangeAdded(t *testing.T) {
	read, _, rec := fjLabelReader(t)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	t1, t2 := t0.Add(time.Minute), t0.Add(2*time.Minute)
	read("opened", []string{}, t0)
	change := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, t1.Format(time.RFC3339))
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t1); !slices.Equal(ch.added, []string{"implement"}) {
		t.Fatalf("the change: added = %v, want [implement]", ch.added)
	}
	if ch := read("edited", []string{"implement"}, t2); ch.added != nil {
		t.Fatalf("a later edit: added = %v, want none", ch.added)
	}
	ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t1, change)
	if ch.stale || !slices.Equal(ch.added, []string{"implement"}) {
		t.Fatalf("the replay after a later event: %+v, want [implement] added and not stale", ch)
	}
	if got := rec(); !got.IssueUpdatedAt.Equal(t2) || got.Change.Hash != knowledge.ChecksumHex([]byte(change)) || !slices.Equal(got.Change.Added, []string{"implement"}) {
		t.Fatalf("the memory after the replay: stamp=%v change=%+v, want the later event's stamp and the change remembered", got.IssueUpdatedAt, got.Change)
	}
}

// A change is read against where its second started, never against the
// event remembered just before it: a label the issue carried then is not
// credited again, whatever an event of the second showed. A label that
// appeared without a change being credited with it — an event that changes
// no label showed it first, its own change's delivery late or lost — is
// still owed: the issue's next label change that shows it is credited with
// it, once.
//
// Mutations: read a change against the last event instead of the second's
// start → red on "a same-second change of another set" (implement credited
// again); carry every label the previous second ended on → red on "the next
// change after an event showed it" (never credited).
func TestForgejoIssueLabels_AChangeIsReadAgainstTheSecondStart(t *testing.T) {
	read, _, rec := fjLabelReader(t)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	read("opened", []string{}, t0)
	read("assigned", []string{"implement"}, t0.Add(time.Minute)) // its change not delivered
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t0.Add(2*time.Minute)); !slices.Equal(ch.added, []string{"implement"}) {
		t.Fatalf("the next change after an event showed it: added = %v, want [implement] — owed, never credited", ch.added)
	}
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t0.Add(3*time.Minute)); len(ch.added) != 0 {
		t.Fatalf("the change after that: added = %v, want none — credited once", ch.added)
	}
	at := t0.Add(4 * time.Minute)
	read("assigned", []string{"docs"}, at)
	if got := rec(); !got.Second.Known || !slices.Equal(got.Second.Base, []string{"implement"}) {
		t.Fatalf("the second's start: %+v, want known and [implement]", got.Second)
	}
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement", "docs"}, at); !slices.Equal(ch.added, []string{"docs"}) {
		t.Fatalf("a same-second change of another set: added = %v, want [docs] alone — implement was there when the second started", ch.added)
	}
}

// Two label changes of one second that end on the same set: the second adds
// nothing. The twin rule lends a set's gain to a change only when a
// NON-label event showed the set first.
func TestForgejoIssueLabels_AChangeAfterAChangeOfTheSameSetAddsNothing(t *testing.T) {
	read, raw, _ := fjLabelReader(t)
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC).Add(time.Minute)
	read("opened", []string{}, at.Add(-time.Minute))
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, at); !slices.Equal(ch.added, []string{"implement"}) {
		t.Fatalf("the change: added = %v, want [implement]", ch.added)
	}
	// The forge reports each label operation of one request as its own
	// event, all stamped in the same second: a second change ending on the
	// same set is other bytes (another gesture, another sender), not a
	// replay of the first.
	second := strings.Replace(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at.Format(time.RFC3339)), `"login": "alice"`, `"login": "bob"`, 1)
	if ch := raw(second); len(ch.added) != 0 {
		t.Fatalf("a second change of the same second ending on the same set: added = %v, want none — the label was already there", ch.added)
	}
}

// A second non-label event of the same second and set keeps the gain and the
// known of the first: at the memory.
//
// Mutations: replace them by the second event's own empty difference → red
// on both reads.
func TestForgejoIssueLabels_ASecondTwinKeepsTheGain(t *testing.T) {
	read, _, rec := fjLabelReader(t)
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	read("assigned", []string{"implement"}, at) // a first sight
	read("milestoned", []string{"implement"}, at)
	if got := rec(); got.Seen.Known || !slices.Equal(got.Seen.Added, []string{"implement"}) {
		t.Fatalf("after a second first-sight event of the second: seen = %+v, want [implement] gained and not known", got.Seen)
	}
	read, _, rec = fjLabelReader(t)
	read("opened", nil, at.Add(-time.Minute))
	read("assigned", []string{"implement"}, at)
	read("milestoned", []string{"implement"}, at)
	if got := rec(); !got.Seen.Known || !slices.Equal(got.Seen.Added, []string{"implement"}) {
		t.Fatalf("after a second event of the second: seen = %+v, want [implement] gained and known", got.Seen)
	}
}

// An issue's opening is known from the start — the issue had no labels
// before it — and gains nothing: the label change of the creation second
// shows the same set, adds nothing, and is the creation's own.
//
// Mutations: remember an opening as a first sight that gained its set → red
// on "the creation's label change" (a gain lent, the first-sight flag); read
// a creation's label change as any other → red on the same line (atOpening).
func TestForgejoIssueLabels_AnOpeningIsKnownAndGainsNothing(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)
	later := time.Date(2026, 12, 18, 10, 1, 0, 0, time.UTC).Format(time.RFC3339)
	_, raw, rec := fjLabelReader(t)
	raw(fjIssueBodyCreated(at, "opened", []string{"implement"}, at))
	if got := rec(); !got.Seen.Known || len(got.Seen.Added) != 0 {
		t.Fatalf("after the opening: seen = %+v, want known and nothing gained", got.Seen)
	}
	raw(fjIssueBodyCreated(at, "assigned", []string{"implement"}, at))
	if got := rec(); !got.Seen.Known || len(got.Seen.Added) != 0 {
		t.Fatalf("after an assignment of the opening's second: seen = %+v, want the opening's", got.Seen)
	}
	if ch := raw(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"implement"}, at)); len(ch.added) != 0 || !ch.setUnchanged || !ch.atOpening {
		t.Fatalf("the creation's label change: %+v, want nothing added, the set unchanged, at the opening", ch)
	}
	// A label applied in another second is a gesture.
	if ch := raw(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"implement", "docs"}, later)); !slices.Equal(ch.added, []string{"docs"}) {
		t.Fatalf("a label applied later: added = %v, want [docs]", ch.added)
	}
	// The same set in another second, no label change judged yet, is any
	// other change: it left the set as it was, and is not the opening's.
	_, raw, _ = fjLabelReader(t)
	raw(fjIssueBodyCreated(at, "opened", []string{"implement"}, at))
	raw(fjIssueBodyCreated(at, "assigned", []string{"implement"}, at))
	if ch := raw(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"implement"}, later)); len(ch.added) != 0 || !ch.setUnchanged || ch.atOpening {
		t.Fatalf("the same set in a later second: %+v, want the set unchanged and not at the opening", ch)
	}
}

// The replay of the last change adds only the labels the memory still holds.
//
// Mutations: give the replay every label the change added → red on "the
// replay" (bug added) and on "the replay once both are gone".
func TestForgejoIssueLabels_AReplayAddsOnlyWhatTheMemoryStillHolds(t *testing.T) {
	read, _, _ := fjLabelReader(t)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	t1, t2, t3 := t0.Add(time.Minute), t0.Add(2*time.Minute), t0.Add(3*time.Minute)
	read("opened", nil, t0)
	change := fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement", "bug"}, t1.Format(time.RFC3339))
	read(prforge.IssueActionLabelUpdated, []string{"implement", "bug"}, t1)
	read("edited", []string{"implement"}, t2) // bug's removal was never delivered
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement", "bug"}, t1, change); !slices.Equal(ch.added, []string{"implement"}) || !ch.seenGone {
		t.Fatalf("the replay: %+v, want [implement] alone added, bug seen gone", ch)
	}
	read("edited", nil, t3)
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement", "bug"}, t1, change); len(ch.added) != 0 || !ch.seenGone {
		t.Fatalf("the replay once both are gone: %+v, want nothing added and seen gone", ch)
	}
}
