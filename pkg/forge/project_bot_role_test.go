package forge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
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

// setRecordedRole rewrites a minted bot's recorded role (0: a bot minted
// before the role was recorded).
func setRecordedRole(t *testing.T, o *Orchestrator, ri RepoIntegration, level int) RepoIntegration {
	t.Helper()
	ri.ProjectBot.AccessLevel = level
	if err := o.Integrations.Update(context.Background(), ri); err != nil {
		t.Fatal(err)
	}
	ri, err := o.Integrations.Get(context.Background(), ri.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ri
}

// Every minted bot holding a wider role than its repository's bots call for
// is named: a Maintainer bot, or one recorded without a role, on a
// repository of reviewers. A Maintainer bot whose repository has a bot that
// arms merges, and a Developer bot, are not.
func TestOverPrivilegedProjectBots_NamesEachWiderBot(t *testing.T) {
	o, _, conn := newProjectBotOrch(t)
	withMergeBot(o)
	ctx := context.Background()
	unrecorded := setRecordedRole(t, o, provisionProjectBot(t, o, conn, "group/legacy"), 0)
	maintainer := setRecordedRole(t, o, provisionProjectBot(t, o, conn, "group/wide"), ProjectBotMergeAccessLevel)
	provisionProjectBot(t, o, conn, "group/narrow")
	res, err := o.Provision(ctx, ProvisionRequest{TenantID: "t1", ConnectionID: conn.ID, RepoFullName: "group/merges", BotIDs: []string{"review-pr", "merge-bot"}, ActorID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if ri, _ := o.Integrations.Get(ctx, res.IntegrationID); ri.ProjectBot == nil || ri.ProjectBot.AccessLevel != ProjectBotMergeAccessLevel {
		t.Fatalf("witness: the merging repository's bot is %+v, want Maintainer", ri.ProjectBot)
	}

	drifts, err := o.OverPrivilegedProjectBots(ctx)
	if err != nil {
		t.Fatalf("OverPrivilegedProjectBots: %v", err)
	}
	got := map[string]ProjectBotRoleDrift{}
	for _, d := range drifts {
		got[d.Repo] = d
	}
	if len(got) != 2 {
		t.Fatalf("drifts = %+v, want exactly group/legacy and group/wide", drifts)
	}
	for _, ri := range []RepoIntegration{unrecorded, maintainer} {
		d, ok := got[ri.RepoFullName]
		if !ok {
			t.Errorf("%s holds Maintainer for reviewers only and is not named", ri.RepoFullName)
			continue
		}
		if d.Held != ProjectBotMergeAccessLevel || d.Want != ProjectBotAccessLevel || d.IntegrationID != ri.ID || d.TenantID != "t1" || d.ConnectionID != conn.ID || d.Login != ri.ProjectBot.Login {
			t.Errorf("%s drift = %+v, want held %d, want %d, integration %s on connection %s", ri.RepoFullName, d, ProjectBotMergeAccessLevel, ProjectBotAccessLevel, ri.ID, conn.ID)
		}
	}
}

// A repository whose bots cannot be resolved is named in the error, and the
// drifts found on the other repositories are still returned.
func TestOverPrivilegedProjectBots_AnUnresolvableRepositoryIsAnError(t *testing.T) {
	o, _, conn := newProjectBotOrch(t)
	ctx := context.Background()
	setRecordedRole(t, o, provisionProjectBot(t, o, conn, "group/wide"), ProjectBotMergeAccessLevel)
	broken := setRecordedRole(t, o, provisionProjectBot(t, o, conn, "group/broken"), ProjectBotMergeAccessLevel)
	broken.BotIDs = []string{"gone-bot"}
	if err := o.Integrations.Update(ctx, broken); err != nil {
		t.Fatal(err)
	}
	base := o.Bots
	o.Bots = func(ctx context.Context, tenantID, botID string) (*bundle.ForgeRequirements, error) {
		if botID == "gone-bot" {
			return nil, errors.New("bot gone-bot is not installed")
		}
		return base(ctx, tenantID, botID)
	}
	drifts, err := o.OverPrivilegedProjectBots(ctx)
	if err == nil || !strings.Contains(err.Error(), "group/broken") {
		t.Fatalf("err = %v, want one naming group/broken", err)
	}
	if len(drifts) != 1 || drifts[0].Repo != "group/wide" {
		t.Fatalf("drifts = %+v, want group/wide still named", drifts)
	}
}

// A rotation keeps the role the bot holds on the forge: the recorded role of
// a Maintainer bot stays Maintainer after it, so the over-privileged listing
// still names it until a new mint.
func TestRotateProjectBot_KeepsTheRecordedRole(t *testing.T) {
	o, _, conn := newProjectBotOrch(t)
	ctx := context.Background()
	ri := setRecordedRole(t, o, provisionProjectBot(t, o, conn, "group/wide"), ProjectBotMergeAccessLevel)
	ri = age(t, o, ri, sixtyDays, threeDays)
	n, err := o.RotateDueProjectBots(ctx, defaultLead)
	if err != nil || n != 1 {
		t.Fatalf("rotate = %d, %v; want one rotation", n, err)
	}
	got, err := o.Integrations.Get(ctx, ri.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProjectBot.TokenID == ri.ProjectBot.TokenID {
		t.Fatal("witness: the token was not rotated")
	}
	if got.ProjectBot.AccessLevel != ProjectBotMergeAccessLevel {
		t.Fatalf("the rotated bot records access level %d, want the Maintainer it still holds", got.ProjectBot.AccessLevel)
	}
}
