package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A launch binds a grant of its own team only: another team's launch
// presenting it binds nothing and is refused typed; the witness of the
// grant's own team binds.
func TestALaunchBindsOnlyItsOwnTeamsGrant(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	if err := s.forgePublishTokens.Register("tok-team1", ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", PullNumber: 42}); err != nil {
		t.Fatal(err)
	}
	spec0 := runview.LaunchSpec{Vars: map[string]string{forgePublishVarToken: "tok-team1"}, RunID: "run-foreign"}
	if err := s.bindLaunchGrant(store.WithTenant(context.Background(), "team2"), &spec0); !errors.Is(err, errForgePublishGrantTenant) {
		t.Fatalf("a launch of team2 presenting team1's grant: err = %v, want errForgePublishGrantTenant", err)
	}
	if g, _ := s.forgePublishTokens.lookup("tok-team1"); len(g.RunIDs) != 0 {
		t.Fatalf("a refused launch bound %v", g.RunIDs)
	}
	spec := runview.LaunchSpec{Vars: map[string]string{forgePublishVarToken: "tok-team1"}, RunID: "run-own"}
	if err := s.bindLaunchGrant(store.WithTenant(context.Background(), "team1"), &spec); err != nil {
		t.Fatalf("witness: team1's own launch: %v", err)
	}
}

// Launches bind a grant to at most maxLaunchGrantRuns runs, so launches
// presenting a pinned token cannot take the slots the forks of the grant's
// own runs bind (bindGrantRun, up to maxGrantRuns).
func TestLaunchesCannotExhaustAGrantsRunSlots(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	if err := s.forgePublishTokens.Register("tok", ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", PullNumber: 42}); err != nil {
		t.Fatal(err)
	}
	ctx := store.WithTenant(context.Background(), "team1")
	for i := 0; i < maxLaunchGrantRuns; i++ {
		spec := runview.LaunchSpec{Vars: map[string]string{forgePublishVarToken: "tok"}, RunID: fmt.Sprintf("run-%d", i)}
		if err := s.bindLaunchGrant(ctx, &spec); err != nil {
			t.Fatalf("launch %d: %v", i, err)
		}
	}
	spec := runview.LaunchSpec{Vars: map[string]string{forgePublishVarToken: "tok"}, RunID: "run-one-too-many"}
	if err := s.bindLaunchGrant(ctx, &spec); !errors.Is(err, errGrantRunsFull) {
		t.Fatalf("launch %d: err = %v, want errGrantRunsFull", maxLaunchGrantRuns+1, err)
	}
	if _, err := s.bindGrantRun("tok", "fork-1"); err != nil {
		t.Fatalf("a fork past the launches' share: %v, want bound", err)
	}
	if g, _ := s.forgePublishTokens.lookup("tok"); !slices.Contains(g.RunIDs, "fork-1") || slices.Contains(g.RunIDs, "run-one-too-many") {
		t.Fatalf("bound runs = %v", g.RunIDs)
	}
}

// A repo-targeted launch naming no pull request that pins another team's
// grant is refused, as the pull-request lane refuses it.
func TestARepoLaunchRefusesAnotherTeamsPinnedGrant(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	if err := s.forgePublishTokens.Register("tok-team2", ForgePublishGrant{TeamID: "team2", ConnectionID: "conn2", Repo: "o/r", NoPullRequest: true}); err != nil {
		t.Fatal(err)
	}
	_, minted, err := s.injectRepoGrant(context.Background(), "team1", "", "feature-dev", "github.com", "o/r",
		map[string]string{forgePublishVarToken: "tok-team2"}, nil, store.RunTrustDefault)
	if !errors.Is(err, errForgePublishGrantTenant) || minted != "" {
		t.Fatalf("injectRepoGrant with team2's token for team1 = (%q, %v), want errForgePublishGrantTenant", minted, err)
	}
	_, _, err = s.injectRepoGrant(context.Background(), "team2", "", "feature-dev", "github.com", "o/r",
		map[string]string{forgePublishVarToken: "tok-team2"}, nil, store.RunTrustDefault)
	if err != nil {
		t.Fatalf("witness: team2's own pinned token: %v", err)
	}
}
