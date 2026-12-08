package forge

import (
	"context"
	"testing"

	"github.com/SocialGouv/iterion/pkg/bundle"
)

// withMergeBot extends the orchestrator's bot lookup with "merge-bot", a bot
// declaring the merge-gate `merge` scope at write.
func withMergeBot(o *Orchestrator) {
	base := o.Bots
	o.Bots = func(ctx context.Context, tenantID, botID string) (*bundle.ForgeRequirements, error) {
		if botID == "merge-bot" {
			return &bundle.ForgeRequirements{
				Events:      []string{bundle.ForgeEventPullRequest},
				TokenScopes: map[string]string{"pull_requests": "write", "statuses": "write", "merge": "write"},
				Secret:      "forge_token",
			}, nil
		}
		return base(ctx, tenantID, botID)
	}
}

// The project bot is minted at least privilege: Developer for a repository
// whose bots review, comment and post statuses; Maintainer only where one of
// its bots declares the merge-gate `merge` scope. The role asked for is the
// role recorded on the integration.
func TestProvision_ProjectBot_RoleIsLeastPrivilege(t *testing.T) {
	for _, c := range []struct {
		name string
		bots []string
		want int
	}{
		{"reviewers only", []string{"review-pr", "gate-bot"}, ProjectBotAccessLevel},
		{"a bot arms merges", []string{"review-pr", "merge-bot"}, ProjectBotMergeAccessLevel},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, f, conn := newProjectBotOrch(t)
			withMergeBot(o)
			ctx := context.Background()
			res, err := o.Provision(ctx, ProvisionRequest{TenantID: "t1", ConnectionID: conn.ID, RepoFullName: "group/api", BotIDs: c.bots, ActorID: "u1"})
			if err != nil {
				t.Fatal(err)
			}
			if len(f.mints) != 1 || f.mints[0].AccessLevel != c.want {
				t.Fatalf("mint specs = %+v, want one at access level %d", f.mints, c.want)
			}
			ri, err := o.Integrations.Get(ctx, res.IntegrationID)
			if err != nil {
				t.Fatal(err)
			}
			if ri.ProjectBot == nil || ri.ProjectBot.AccessLevel != c.want {
				t.Fatalf("recorded project bot = %+v, want access level %d", ri.ProjectBot, c.want)
			}
		})
	}
}

// A token the forge answers at another role than the one asked for is
// revoked and the enable refused: nothing records a bot holding more (or
// other) than its repository's bots call for.
func TestProvision_ProjectBot_AGrantAtAnotherRoleIsRefusedAndRevoked(t *testing.T) {
	o, f, conn := newProjectBotOrch(t)
	f.grantLevel = ProjectBotMergeAccessLevel
	ctx := context.Background()
	_, err := o.Provision(ctx, ProvisionRequest{TenantID: "t1", ConnectionID: conn.ID, RepoFullName: "group/api", BotIDs: []string{"review-pr"}, ActorID: "u1"})
	if err == nil {
		t.Fatal("a bot granted Maintainer for a Developer mint was accepted")
	}
	if live := f.live(); len(live) != 0 {
		t.Fatalf("live tokens after the refusal = %d, want the mis-granted one revoked", len(live))
	}
	if list, _ := o.Secrets.ListByTeam(ctx, "t1", ""); len(list) != 0 {
		t.Errorf("secrets written: %d", len(list))
	}
}

// A bot recorded without a role was minted before the role was recorded,
// at Maintainer: it reads as Maintainer, never as the Developer default.
func TestProjectBotRecordedAccessLevel(t *testing.T) {
	if got := projectBotRecordedAccessLevel(&ProjectBot{}); got != ProjectBotMergeAccessLevel {
		t.Errorf("unrecorded role reads %d, want Maintainer %d", got, ProjectBotMergeAccessLevel)
	}
	if got := projectBotRecordedAccessLevel(&ProjectBot{AccessLevel: ProjectBotAccessLevel}); got != ProjectBotAccessLevel {
		t.Errorf("recorded Developer reads %d", got)
	}
}
