package server

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// forgeIssueStamp orders instants, whatever zone the forge stamped them in —
// never as bytes, which would rank 11:15+01:00 after 10:15Z though both are
// the same instant.
//
// Mutations: answer one fixed instant for every stamp → red on "absent";
// refuse a zone offset → red on "a stamp west of UTC".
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
		"absent":                   {"", time.Time{}},
		"not a stamp":              {"today", time.Time{}},
		"a date alone":             {"2026-12-18", time.Time{}},
	} {
		if got := forgeIssueStamp(tc.raw); !got.Equal(tc.want) {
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
	read := func(action string, labels []string, stamp string) issueLabelChange {
		t.Helper()
		p, err := prforge.ParseIssues([]byte(fjIssueBody(action, labels, stamp)))
		if err != nil {
			t.Fatal(err)
		}
		ch, rerr := s.forgejoIssueLabels(ctx, cfg, p, prforgeIssueMeta(p))
		if rerr != nil {
			t.Fatalf("forgejoIssueLabels(%s %v): %v", action, labels, rerr)
		}
		return ch
	}
	t0 := "2026-12-18T10:15:22+01:00"
	t1 := "2026-12-18T10:15:23+01:00"

	// An opening seeds the memory and adds nothing.
	if ch := read("opened", []string{}, t0); ch.added != nil || ch.changed || ch.firstSight || ch.stale {
		t.Fatalf("an opening: %+v, want no change", ch)
	}
	// A first sight says so and names nothing.
	s.webhookIssueLabels = webhooks.NewMemoryIssueLabelStore()
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t1); !ch.firstSight || ch.added != nil {
		t.Fatalf("a first sight: %+v, want firstSight and no added label", ch)
	}
	// It seeded the memory: the next change is a known difference.
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement", "docs"}, t1); ch.firstSight || !slices.Equal(ch.added, []string{"docs"}) {
		t.Fatalf("after the first sight: %+v, want docs added", ch)
	}
	// A GitHub-shaped payload names its label and is taken at its word, not
	// diffed: here the set it shows adds nothing against the memory.
	named, err := prforge.ParseIssues([]byte(strings.Replace(
		fjIssueBody("labeled", []string{"implement", "docs"}, t1), `"sender":`, `"label": {"name": "bug"}, "sender":`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if ch, rerr := s.forgejoIssueLabels(ctx, cfg, named, prforgeIssueMeta(named)); rerr != nil || !slices.Equal(ch.added, []string{"bug"}) || ch.changed {
		t.Fatalf("a GitHub-shaped labeled: %+v (%v), want [bug] added and no set change", ch, rerr)
	}
	// A cleared set is a change that adds nothing, and moves the memory.
	if ch := read(prforge.IssueActionLabelCleared, []string{}, t1); !ch.changed || len(ch.added) != 0 {
		t.Fatalf("a cleared set: %+v, want a change adding nothing", ch)
	}
	// The delivery of an older state is stale and adds nothing, though its
	// difference against the memory names a label.
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t0); !ch.stale || ch.added != nil {
		t.Fatalf("an older delivery: %+v, want stale and no added label", ch)
	}
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement"}, t1); !slices.Equal(ch.added, []string{"implement"}) {
		t.Fatalf("after the older delivery: added = %v, want [implement] — the older one moved nothing", ch.added)
	}
	// A payload that names no set is remembered not at all.
	bare := prforge.ParsedIssue{Action: prforge.IssueActionLabelUpdated, ProjectPath: "acme/widgets", IssueNumber: 42, UpdatedAt: t1}
	if ch, rerr := s.forgejoIssueLabels(ctx, cfg, bare, prforgeIssueMeta(bare)); rerr != nil || ch.added != nil {
		t.Fatalf("a label change naming no set: %+v (%v), want nothing added", ch, rerr)
	}
	if ch := read(prforge.IssueActionLabelUpdated, []string{"implement", "docs"}, t1); !slices.Equal(ch.added, []string{"docs"}) {
		t.Fatalf("after a change naming no set: added = %v, want [docs] — the memory was left alone", ch.added)
	}
}
