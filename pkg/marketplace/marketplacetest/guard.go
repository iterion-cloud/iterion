// Package marketplacetest holds the conformance suite both marketplace
// store twins (the JSON file store and the Mongo store) run, so the rule
// they apply is checked once against each.
package marketplacetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/marketplace"
)

// UpsertGuardedConformance checks Store.UpsertGuarded on stores newStore
// returns, each empty: an insert on a free slug, a replace by the
// submitter, by a teammate of an org-scoped entry's team and by Any (each
// keeping the stored owner fields, creation time and install count), the
// refusals of another submitter and of another kind (changing nothing),
// and racing writers of a free slug, of whom exactly one wins.
func UpsertGuardedConformance(t *testing.T, newStore func(t *testing.T) marketplace.Store) {
	t.Helper()
	ctx := context.Background()
	entry := func(slug, by, team string, scope marketplace.Scope, desc string) marketplace.Entry {
		return marketplace.Entry{
			Slug: slug, Name: slug, Description: desc, Scope: scope,
			SubmittedBy: by, OrgID: team, Status: marketplace.StatusPending,
			CreatedAt: "2026-12-17T10:00:00Z", UpdatedAt: "2026-12-17T10:00:00Z",
		}
	}
	get := func(t *testing.T, s marketplace.Store, slug string) marketplace.Entry {
		t.Helper()
		e, ok, err := s.Get(ctx, slug)
		if err != nil || !ok {
			t.Fatalf("Get(%q) = %v, %v", slug, ok, err)
		}
		return *e
	}
	owner := marketplace.WriteGuard{UserID: "u-a", TeamID: "team-a"}

	t.Run("replaces", func(t *testing.T) {
		s := newStore(t)
		if err := s.UpsertGuarded(ctx, entry("pub", "u-a", "team-a", marketplace.ScopePublic, "v1"), owner); err != nil {
			t.Fatalf("insert: %v", err)
		}
		if err := s.UpsertGuarded(ctx, entry("org@team-a", "u-a", "team-a", marketplace.ScopeOrg, "v1"), owner); err != nil {
			t.Fatalf("insert org: %v", err)
		}
		if err := s.IncrementInstalls(ctx, "pub"); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name  string
			slug  string
			by    string
			team  string
			scope marketplace.Scope
			guard marketplace.WriteGuard
		}{
			{"the submitter", "pub", "u-a", "team-a", marketplace.ScopePublic, owner},
			{"a teammate of the org entry", "org@team-a", "u-c", "team-a", marketplace.ScopeOrg, marketplace.WriteGuard{UserID: "u-c", TeamID: "team-a"}},
			{"any", "pub", "u-admin", "team-admin", marketplace.ScopePublic, marketplace.WriteGuard{UserID: "u-admin", TeamID: "team-admin", Any: true}},
		}
		for i, c := range cases {
			desc := fmt.Sprintf("v%d", i+2)
			e := entry(c.slug, c.by, c.team, c.scope, desc)
			e.CreatedAt = "2026-12-17T11:00:00Z"
			if err := s.UpsertGuarded(ctx, e, c.guard); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			got := get(t, s, c.slug)
			if got.Description != desc || got.SubmittedBy != "u-a" || got.OrgID != "team-a" || got.CreatedAt != "2026-12-17T10:00:00Z" {
				t.Fatalf("%s: stored (desc %q, by %q, org %q, created %q), want %q by u-a of team-a created 10:00",
					c.name, got.Description, got.SubmittedBy, got.OrgID, got.CreatedAt, desc)
			}
		}
		if got := get(t, s, "pub"); got.Installs != 1 {
			t.Fatalf("installs = %d after replaces, want 1", got.Installs)
		}
	})

	t.Run("refuses", func(t *testing.T) {
		s := newStore(t)
		if err := s.UpsertGuarded(ctx, entry("pub", "u-a", "team-a", marketplace.ScopePublic, "v1"), owner); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertGuarded(ctx, entry("org@team-a", "u-a", "team-a", marketplace.ScopeOrg, "v1"), owner); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name  string
			slug  string
			scope marketplace.Scope
			guard marketplace.WriteGuard
		}{
			{"another submitter", "pub", marketplace.ScopePublic, marketplace.WriteGuard{UserID: "u-b", TeamID: "team-b"}},
			{"a teammate of a public entry", "pub", marketplace.ScopePublic, marketplace.WriteGuard{UserID: "u-c", TeamID: "team-a"}},
			{"another team on the org entry", "org@team-a", marketplace.ScopeOrg, marketplace.WriteGuard{UserID: "u-b", TeamID: "team-b"}},
			{"no owner named", "pub", marketplace.ScopePublic, marketplace.WriteGuard{}},
		}
		for _, c := range cases {
			err := s.UpsertGuarded(ctx, entry(c.slug, "u-x", "team-x", c.scope, "taken"), c.guard)
			if !errors.Is(err, marketplace.ErrNotOwner) {
				t.Fatalf("%s: err = %v, want ErrNotOwner", c.name, err)
			}
			if got := get(t, s, c.slug); got.Description != "v1" || got.SubmittedBy != "u-a" {
				t.Fatalf("%s: the refused write changed the entry: %+v", c.name, got)
			}
		}
		plugin := entry("pub", "u-a", "team-a", marketplace.ScopePublic, "plugin")
		plugin.Kind = marketplace.KindPlugin
		var kindErr *marketplace.KindConflictError
		if err := s.UpsertGuarded(ctx, plugin, marketplace.WriteGuard{Any: true}); !errors.As(err, &kindErr) || kindErr.Existing != marketplace.KindBot {
			t.Fatalf("a plugin over a bot slug: err = %v, want a KindConflictError naming bot", err)
		}
		if got := get(t, s, "pub"); got.Description != "v1" || marketplace.EffectiveKind(got) != marketplace.KindBot {
			t.Fatalf("the refused kind change changed the entry: %+v", got)
		}
	})

	// Two submitters write the same free slug in each order, then at once:
	// whoever lands first owns it, the other is refused, and the stored
	// entry is the owner's.
	t.Run("races", func(t *testing.T) {
		s := newStore(t)
		a := marketplace.WriteGuard{UserID: "u-a", TeamID: "team-a"}
		b := marketplace.WriteGuard{UserID: "u-b", TeamID: "team-b"}
		for _, first := range []string{"u-a", "u-b"} {
			slug := "seq-" + first
			order := []marketplace.WriteGuard{a, b}
			if first == "u-b" {
				order = []marketplace.WriteGuard{b, a}
			}
			if err := s.UpsertGuarded(ctx, entry(slug, order[0].UserID, order[0].TeamID, marketplace.ScopePublic, order[0].UserID), order[0]); err != nil {
				t.Fatalf("%s first: %v", first, err)
			}
			if err := s.UpsertGuarded(ctx, entry(slug, order[1].UserID, order[1].TeamID, marketplace.ScopePublic, order[1].UserID), order[1]); !errors.Is(err, marketplace.ErrNotOwner) {
				t.Fatalf("%s second: err = %v, want ErrNotOwner", order[1].UserID, err)
			}
			if got := get(t, s, slug); got.SubmittedBy != first || got.Description != first {
				t.Fatalf("after %s then the other: stored %+v", first, got)
			}
		}
		for i := range 20 {
			slug := fmt.Sprintf("race-%d", i)
			var (
				wg   sync.WaitGroup
				mu   sync.Mutex
				won  []string
				errs []error
			)
			start := make(chan struct{})
			for _, g := range []marketplace.WriteGuard{a, b} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					err := s.UpsertGuarded(ctx, entry(slug, g.UserID, g.TeamID, marketplace.ScopePublic, g.UserID), g)
					mu.Lock()
					defer mu.Unlock()
					if err == nil {
						won = append(won, g.UserID)
					} else {
						errs = append(errs, err)
					}
				}()
			}
			close(start)
			wg.Wait()
			if len(won) != 1 || len(errs) != 1 || !errors.Is(errs[0], marketplace.ErrNotOwner) {
				t.Fatalf("%s: winners %v, errors %v; want one winner and one ErrNotOwner", slug, won, errs)
			}
			if got := get(t, s, slug); got.SubmittedBy != won[0] || got.Description != won[0] {
				t.Fatalf("%s: winner %s, stored %+v", slug, won[0], got)
			}
		}
	})
}
