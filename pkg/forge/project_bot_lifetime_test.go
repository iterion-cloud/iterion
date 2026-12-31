package forge

import (
	"context"
	"testing"
	"time"
)

// newBoundedProjectBotOrch is newProjectBotOrch under the default lifetime
// bound (no operator override): the production shape.
func newBoundedProjectBotOrch(t *testing.T) (*Orchestrator, *fakeBotForge, Connection) {
	t.Helper()
	o, f, conn := newProjectBotOrch(t)
	o.ProjectBotLifetime = 0
	return o, f, conn
}

// TestProjectBot_MintAsksForTheLifetimeBound: a freshly minted project bot
// token is asked for the bound (a week), never GitLab's year-long ceiling.
func TestProjectBot_MintAsksForTheLifetimeBound(t *testing.T) {
	o, f, conn := newBoundedProjectBotOrch(t)
	provisionProjectBot(t, o, conn, "group/api")
	if len(f.mints) != 1 {
		t.Fatalf("mints = %d, want 1", len(f.mints))
	}
	want := o.clock().UTC().Truncate(day).Add(ProjectBotLifetime)
	if got := f.mints[0].ExpiresAt; !got.Equal(want) {
		t.Fatalf("mint asked expires_at=%v, want the %s bound (%v)", got, ProjectBotLifetime, want)
	}
}

// TestRotateDueProjectBots_ListsAndRotatesAYearLongTokenDownToTheBound: a
// token minted for a year before the bound existed is listed by the default
// sweep and rotated at once, down to the bound — whatever its age.
func TestRotateDueProjectBots_ListsAndRotatesAYearLongTokenDownToTheBound(t *testing.T) {
	o, f, conn := newBoundedProjectBotOrch(t)
	ctx := context.Background()
	f.lifetime = 365 * day
	ri := age(t, o, provisionProjectBot(t, o, conn, "group/legacy"), 365*day, 360*day)
	oldID := ri.ProjectBot.TokenID

	n, err := o.RotateDueProjectBots(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := o.Integrations.Get(ctx, ri.ID)
	if n != 1 || got.ProjectBot.TokenID == oldID {
		t.Fatalf("rotated=%d token %s→%s: a year-long token past the %s bound was left live", n, oldID, got.ProjectBot.TokenID, ProjectBotLifetime)
	}
	if !f.tokens[oldID].revoked {
		t.Errorf("the year-long token is still live after its rotation")
	}
	if want := o.clock().Add(ProjectBotLifetime); got.ProjectBot.ExpiresAt == nil || !got.ProjectBot.ExpiresAt.Equal(want) {
		t.Errorf("rotated expires_at = %v, want the bound %v", got.ProjectBot.ExpiresAt, want)
	}
}

// TestRotateDueProjectBots_OverBoundTokenIsDueWhateverItsAge: under an
// explicit lead that lists it, a young token whose expiry lies past the bound
// is due — the first half of its life protects only a token inside it.
func TestRotateDueProjectBots_OverBoundTokenIsDueWhateverItsAge(t *testing.T) {
	o, f, conn := newBoundedProjectBotOrch(t)
	ctx := context.Background()
	f.lifetime = 90 * day
	ri := age(t, o, provisionProjectBot(t, o, conn, "group/young"), 90*day, 89*day)

	n, err := o.RotateDueProjectBots(ctx, 100*day)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := o.Integrations.Get(ctx, ri.ID)
	if n != 1 || got.ProjectBot.RotatedAt == nil {
		t.Fatalf("rotated=%d: a token living 89 more days, past the %s bound, was kept", n, ProjectBotLifetime)
	}
}

// TestRotateDueProjectBots_BoundedTokenRotatesAtHalfItsLife: a token minted
// under the bound is renewed once half its week has passed, not before.
func TestRotateDueProjectBots_BoundedTokenRotatesAtHalfItsLife(t *testing.T) {
	o, f, conn := newBoundedProjectBotOrch(t)
	ctx := context.Background()
	f.lifetime = ProjectBotLifetime
	young := age(t, o, provisionProjectBot(t, o, conn, "group/young"), ProjectBotLifetime, 5*day)
	old := age(t, o, provisionProjectBot(t, o, conn, "group/old"), ProjectBotLifetime, 3*day)

	if _, err := o.RotateDueProjectBots(ctx, 0); err != nil {
		t.Fatal(err)
	}
	gotYoung, _ := o.Integrations.Get(ctx, young.ID)
	gotOld, _ := o.Integrations.Get(ctx, old.ID)
	if gotYoung.ProjectBot.RotatedAt != nil {
		t.Errorf("a token with 5 of its 7 days left was rotated")
	}
	if gotOld.ProjectBot.RotatedAt == nil {
		t.Fatalf("a token with 3 of its 7 days left was not rotated")
	}
	if want := o.clock().Add(ProjectBotLifetime); !gotOld.ProjectBot.ExpiresAt.Equal(want) {
		t.Errorf("rotated expires_at = %v, want %v", gotOld.ProjectBot.ExpiresAt, want)
	}
}

// TestProjectBotLifetimeBound: the operator's override is clamped to what
// GitLab accepts, in whole days; zero is the default.
func TestProjectBotLifetimeBound(t *testing.T) {
	for _, c := range []struct {
		set, want time.Duration
	}{
		{0, ProjectBotLifetime},
		{30 * day, 30 * day},
		{30*day + 5*time.Hour, 30 * day},
		{day, projectBotMinLifetime},
		{1000 * day, projectBotMaxLifetime},
	} {
		o := &Orchestrator{ProjectBotLifetime: c.set}
		if got := o.projectBotLifetimeBound(); got != c.want {
			t.Errorf("bound(%s) = %s, want %s", c.set, got, c.want)
		}
	}
}
