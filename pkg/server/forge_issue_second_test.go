package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// The second's bookkeeping, at the memory: a label change is credited with
// what its second added since it started, and no label is credited twice in
// one second, whatever the arrival order of the second's changes.
//
// Mutations: ignore what the second already credited → red on "the older
// change, delivered after" and on "the third change"; never accumulate the
// credit → red on "the third change" (three labels).
func TestForgejoIssueLabels_ASecondCreditsEachLabelOnce(t *testing.T) {
	read, raw, rec := fjLabelReader(t)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	read("opened", nil, t0)
	at := t0.Add(time.Minute)
	read("assigned", []string{"bug", "implement"}, at) // the resulting set, shown first
	if ch := read(prforge.IssueActionLabelUpdated, []string{"bug", "implement"}, at); !slices.Equal(ch.added, []string{"bug", "implement"}) {
		t.Fatalf("the change: added = %v, want [bug implement] — what the second added", ch.added)
	}
	if got := rec(); !slices.Equal(got.Second.Credited, []string{"bug", "implement"}) {
		t.Fatalf("the second's credit: %v, want [bug implement]", got.Second.Credited)
	}
	// The change that added implement alone, written first and delivered
	// after: other bytes, and nothing the second did not already credit.
	older := strings.Replace(fjIssueBody(prforge.IssueActionLabelUpdated, []string{"implement"}, at.Format(time.RFC3339)), `"login": "alice"`, `"login": "bob"`, 1)
	if ch := raw(older); len(ch.added) != 0 {
		t.Fatalf("the older change, delivered after: added = %v, want none — the second already credited it", ch.added)
	}
	if ch := read(prforge.IssueActionLabelUpdated, []string{"bug", "docs", "implement"}, at); !slices.Equal(ch.added, []string{"docs"}) {
		t.Fatalf("the third change of the second: added = %v, want [docs] alone", ch.added)
	}
}

// A label the second started with and showed gone is not on the issue as
// the next second starts: applied again there, it is credited. A label the
// second itself applied, removed and applied again within the second or
// right after, launches nothing more — which of these changes came last is
// not told, and one application never launches twice.
//
// Mutations: start a second from every label the previous one showed → red
// on "applied again in a later second"; read a label the second applied
// and showed gone as gone → red on "applied again after the second".
func TestForgejoIssueLabels_ALabelTheSecondStartedWithIsAppliedAgainLater(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	at := t0.Add(time.Minute)
	// Removed in one second — after an event of it showed the label —
	// applied again in the next.
	read, _, rec := fjLabelReader(t)
	read("opened", []string{"implement"}, t0)
	read("assigned", []string{"implement"}, at)
	if ch := read(prforge.IssueActionLabelCleared, nil, at); ch.added != nil || !ch.changed {
		t.Fatalf("the removal: %+v, want a change adding nothing", ch)
	}
	if got := rec(); !slices.Equal(got.Second.Gone, []string{"implement"}) {
		t.Fatalf("after the removal: gone = %v, want [implement]", got.Second.Gone)
	}
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t0.Add(2*time.Minute)); !slices.Equal(ch.added, []string{"implement"}) {
		t.Fatalf("applied again in a later second: added = %v, want [implement]", ch.added)
	}
	// Applied and removed in one second: applied again in the next, it is
	// read as still there.
	read, _, _ = fjLabelReader(t)
	read("opened", nil, t0)
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, at); !slices.Equal(ch.added, []string{"implement"}) {
		t.Fatalf("the application: added = %v, want [implement]", ch.added)
	}
	read(prforge.IssueActionLabelCleared, nil, at)
	for _, again := range []struct {
		name string
		when time.Time
	}{{"in the same second", at}, {"after the second", t0.Add(2 * time.Minute)}} {
		if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, again.when); len(ch.added) != 0 || ch.stale {
			t.Fatalf("applied again %s: %+v, want a change adding nothing", again.name, ch)
		}
	}
}

// An issue's opening delivered after a label change of its second says where
// the second started — the issue had no labels before it — and moves nothing
// else: the labels the second's events showed stay remembered, and a further
// change of the second is credited against the opening's set. Before the
// opening came, the second's changes were first sights.
//
// Mutations: let a late opening replace the remembered labels → red on "the
// memory after the late opening" (labels); leave the second's start unknown
// → red on "a further change of the second" (a first sight).
func TestForgejoIssueLabels_ALateOpeningSaysWhereTheSecondStarted(t *testing.T) {
	_, raw, rec := fjLabelReader(t)
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)
	bob := func(body string) string { return strings.Replace(body, `"login": "alice"`, `"login": "bob"`, 1) }
	if ch := raw(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"implement"}, at)); !ch.firstSight {
		t.Fatalf("the creation's label change before the opening: %+v, want a first sight", ch)
	}
	if ch := raw(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"docs", "implement"}, at)); !ch.firstSight || ch.added != nil {
		t.Fatalf("a change of the second before the opening: %+v, want a first sight adding nothing", ch)
	}
	raw(fjIssueBodyCreated(at, "opened", []string{"implement"}, at))
	got := rec()
	if !got.Second.Known || !got.Second.Opened || !slices.Equal(got.Second.Base, []string{"implement"}) ||
		!slices.Equal(got.Labels, []string{"docs", "implement"}) || !got.Seen.IsChange {
		t.Fatalf("the memory after the late opening: labels %v, seen %+v, second %+v — want [docs implement] kept, the change's gain kept, the second started on [implement] at the opening",
			got.Labels, got.Seen, got.Second)
	}
	if ch := raw(bob(fjIssueBodyCreated(at, prforge.IssueActionLabelUpdated, []string{"docs", "implement"}, at))); !slices.Equal(ch.added, []string{"docs"}) {
		t.Fatalf("a further change of the second: %+v, want [docs] added — applied after the opening, never launched", ch)
	}
}
