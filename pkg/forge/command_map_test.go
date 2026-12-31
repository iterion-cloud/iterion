package forge

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

func invLookup(m map[string][]bundle.Invocation) BotInvocationsLookup {
	return func(_ context.Context, _, botID string) ([]bundle.Invocation, error) { return m[botID], nil }
}

func cmdInv(name, mode, argsVar, disamb string, aliases ...string) bundle.Invocation {
	return bundle.Invocation{
		Kind:    bundle.InvocationKindCommand,
		Mode:    bundle.ExecutionMode(mode),
		ArgsVar: argsVar,
		Command: &bundle.InvocationCommand{Name: name, Aliases: aliases, Disambiguator: disamb},
	}
}

func TestBuildCommandMap_SingleBotAndAliases(t *testing.T) {
	m, err := buildCommandMap([]string{"feature-dev"}, map[string][]bundle.Invocation{
		"feature-dev": {cmdInv("featurly", "board", "feature_prompt", "", "feature-dev")},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, key := range []string{"featurly", "feature-dev"} {
		routes, ok := m[key]
		if !ok || len(routes) != 1 {
			t.Fatalf("key %q: want 1 route, got %v", key, routes)
		}
		if routes[0].BotID != "feature-dev" || routes[0].Mode != "board" || routes[0].ArgsVar != "feature_prompt" {
			t.Errorf("key %q route: %+v", key, routes[0])
		}
	}
}

func TestBuildCommandMap_ArgsDisambiguation(t *testing.T) {
	m, err := buildCommandMap([]string{"review-pr", "revi-converse"}, map[string][]bundle.Invocation{
		"review-pr":     {cmdInv("revi", "direct", "", "when_args_empty")},
		"revi-converse": {cmdInv("revi", "direct", "converse_question", "when_args_present")},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := len(m["revi"]); got != 2 {
		t.Fatalf("revi: want 2 disambiguated routes, got %d", got)
	}
}

func TestBuildCommandMap_CollisionRejected(t *testing.T) {
	_, err := buildCommandMap([]string{"bot-a", "bot-b"}, map[string][]bundle.Invocation{
		"bot-a": {cmdInv("dup", "direct", "", "")},
		"bot-b": {cmdInv("dup", "direct", "", "")},
	})
	if err == nil {
		t.Fatal("expected collision error for two bots claiming /dup without disambiguation")
	}
}

func TestBuildCommandMap_NilWhenNoCommands(t *testing.T) {
	// Lookup wired but the bot declares only a forge invocation.
	m, err := buildCommandMap([]string{"review-pr"}, map[string][]bundle.Invocation{
		"review-pr": {{Kind: bundle.InvocationKindForge, Forge: &bundle.InvocationForge{Event: bundle.ForgeEventPullRequest}}},
	})
	if err != nil || m != nil {
		t.Errorf("want nil map, got %v (err=%v)", m, err)
	}

	// No lookup wired at all → nil.
	if m, _ := buildCommandMap([]string{"x"}, nil); m != nil {
		t.Errorf("nil Invocations should yield nil map, got %v", m)
	}
}

// TestProvision_CommandOnlyBot proves a bot with NO forge: block but a command
// invocation is auto-provisionable: the webhook subscribes to the comment
// event (derived from the invocation) and the CommandMap routes the command.
func TestProvision_CommandOnlyBot(t *testing.T) {
	o, _, sealer := newTestOrch(t)
	// "no-forge-bot" returns nil from testBotLookup (no forge: block); give it
	// a command invocation so it becomes forge-reachable.
	o.Invocations = func(_ context.Context, _, botID string) ([]bundle.Invocation, error) {
		if botID == "no-forge-bot" {
			return []bundle.Invocation{
				{Kind: bundle.InvocationKindCommand, Mode: bundle.ExecutionBoard, ArgsVar: "feature_prompt",
					Command: &bundle.InvocationCommand{Name: "featurly", Scope: "any"}},
				{Kind: bundle.InvocationKindBoard},
			}, nil
		}
		return nil, nil
	}
	conn := seedConn(t, o, sealer)
	res, err := o.Provision(context.Background(), ProvisionRequest{
		TenantID: "t1", ConnectionID: conn.ID, RepoFullName: "owner/repo",
		BotIDs: []string{"no-forge-bot"}, ActorID: "u1",
	})
	if err != nil {
		t.Fatalf("command-only bot should provision (forge: optional): %v", err)
	}
	cfg, err := o.Webhooks.Get(context.Background(), res.WebhookID)
	if err != nil {
		t.Fatal(err)
	}
	wantEvents := ToNativeEvents(ProviderGitLab, []string{bundle.ForgeEventPullRequestComment})
	if !sameSet(cfg.EventAllowlist, wantEvents) {
		t.Errorf("event allowlist: want %v (derived from command invocation), got %v", wantEvents, cfg.EventAllowlist)
	}
	routes := cfg.CommandMap["featurly"]
	if len(routes) != 1 || routes[0].BotID != "no-forge-bot" || routes[0].Mode != "board" || routes[0].ArgsVar != "feature_prompt" {
		t.Errorf("command map for /featurly: %+v", cfg.CommandMap)
	}
}

// Re-enabling the same bots must pick up command changes without making
// another forge call. The bot subscribes to comments even without commands.
func TestProvision_SameSetCommandRefresh(t *testing.T) {
	t.Run("memory", func(t *testing.T) { commandRefresh(t, newSpineOrch(t)) })
	t.Run("mongo", func(t *testing.T) { commandRefresh(t, newMongoSpineOrch(t)) })
}

func commandRefresh(t *testing.T, o *spineOrch) {
	t.Helper()
	admin := newFakeAdmin()
	o.AdminFor = func(context.Context, Connection) (Admin, error) { return admin, nil }
	o.Bots = testBotLookup
	req := ProvisionRequest{BotIDs: []string{"review-pr"}}
	manifest := map[string][]bundle.Invocation{"review-pr": {cmdInv("rearchi", "direct", "", "", "retired")}}
	reads := 0
	o.Invocations = func(_ context.Context, teamID, botID string) ([]bundle.Invocation, error) {
		if teamID != "t1" || botID != "review-pr" {
			t.Fatal("looked up a bot outside the provisioned team and bot set")
		}
		reads++
		return manifest[botID], nil
	}
	var id string
	provision := func() webhooks.Config {
		t.Helper()
		reads = 0
		result := o.provision(t, req)
		if o.Invocations != nil && reads != 1 {
			t.Errorf("read %d invocation snapshots, want one", reads)
		}
		if id == "" {
			id = result.WebhookID
		} else if result.Created || result.WebhookID != id {
			t.Fatal("unchanged bot set rebuilt the integration")
		}
		_, cfg := o.stored(t, result)
		return cfg
	}
	before := provision()
	if _, ok := webhooks.ResolveCommandRoute(before, "rearchi", "", nil); !ok {
		t.Fatal("original command did not route")
	}
	calls := [4]int{admin.creates, admin.updates, admin.deletes, admin.gets}
	manifest["review-pr"] = []bundle.Invocation{cmdInv("white-elephant", "board", "prompt", "", "rearchi")}
	manifest["review-pr"][0].ContextVars = map[string]string{}
	after := provision()
	for _, name := range []string{"white-elephant", "rearchi"} {
		r, ok := webhooks.ResolveCommandRoute(after, name, "text", nil)
		if !ok || r.BotID != "review-pr" || r.Mode != "board" || r.ArgsVar != "prompt" {
			t.Errorf("/%s did not resolve to the new route", name)
		}
	}
	if _, ok := webhooks.ResolveCommandRoute(after, "retired", "", nil); ok {
		t.Error("removed alias still routes")
	}
	if after.Version != before.Version+1 || provision().Version != after.Version {
		t.Error("expected one config write for the change and none for the repeat")
	}
	// A route can change even when every command key stays the same.
	manifest["review-pr"][0].ArgsVar = "question"
	updated := provision()
	for _, name := range []string{"white-elephant", "rearchi"} {
		if r, ok := webhooks.ResolveCommandRoute(updated, name, "text", nil); !ok || r.ArgsVar != "question" {
			t.Errorf("/%s kept stale arguments", name)
		}
	}
	if updated.Version != after.Version+1 || provision().Version != updated.Version {
		t.Error("metadata change should write the config exactly once")
	}
	lookup := o.Invocations
	o.Invocations = nil
	if saved := provision(); saved.Version != updated.Version || len(saved.CommandMap) != 2 {
		t.Error("unavailable lookup erased the stored command map")
	}
	o.Invocations = lookup
	manifest["review-pr"] = nil
	if cleared := provision(); len(cleared.CommandMap) != 0 || cleared.Version != updated.Version+1 {
		t.Error("removing the last command left stale routes")
	}
	if calls != [4]int{admin.creates, admin.updates, admin.deletes, admin.gets} {
		t.Error("command refresh called the forge")
	}
}

func TestProvision_SameSetCommandCollision(t *testing.T) {
	o, _, sealer := newTestOrch(t)
	conn := seedConn(t, o, sealer)
	ctx := t.Context()
	req := ProvisionRequest{TenantID: "t1", ConnectionID: conn.ID, RepoFullName: "owner/repo", BotIDs: []string{"review-pr", "revi-converse"}, ActorID: "u1"}
	manifest := map[string][]bundle.Invocation{
		"review-pr":     {cmdInv("first", "direct", "", "")},
		"revi-converse": {cmdInv("second", "direct", "", "")},
	}
	o.Invocations = invLookup(manifest)
	res, err := o.Provision(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	before, err := o.Webhooks.Get(ctx, res.WebhookID)
	if err != nil {
		t.Fatal(err)
	}
	manifest["revi-converse"] = []bundle.Invocation{cmdInv("second", "direct", "", "", "first")}
	if _, err := o.Provision(ctx, req); err == nil {
		t.Error("same-set provisioning accepted a colliding alias")
	}
	after, err := o.Webhooks.Get(ctx, res.WebhookID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Version != before.Version {
		t.Error("collision rewrote the working configuration")
	}
}

// TestSyncSchedules_CreatesAndIsIdempotent: schedule invocations with a cron
// become ScheduledBot rows; a re-sync replaces (not duplicates) them; a
// schedule with no cron + non-schedule invocations are ignored.
func TestSyncSchedules_CreatesAndIsIdempotent(t *testing.T) {
	mem := cloudsched.NewMemoryStore()
	var idc int
	o := &Orchestrator{
		Schedules: mem,
		Now:       func() time.Time { return time.Unix(1700000000, 0).UTC() },
		NewID:     func() string { idc++; return "sched-" + string(rune('a'+idc)) },
	}
	invByBot := map[string][]bundle.Invocation{
		"sec-audit-source": {
			{Kind: bundle.InvocationKindCommand, Command: &bundle.InvocationCommand{Name: "seki"}},
			{Kind: bundle.InvocationKindSchedule, Schedule: &bundle.InvocationSchedule{SuggestedCron: "0 2 * * 1"}},
			{Kind: bundle.InvocationKindBoard},
		},
		"feature-dev": {
			{Kind: bundle.InvocationKindSchedule, Schedule: &bundle.InvocationSchedule{}}, // no cron → skipped
		},
		// A mode no lane honours schedules nothing (bundle.ResolveMode).
		"parked-bot": {
			{Kind: bundle.InvocationKindSchedule, Mode: bundle.ExecutionDeliver, Schedule: &bundle.InvocationSchedule{SuggestedCron: "0 3 * * 1"}},
		},
	}
	ctx := context.Background()
	if err := o.syncSchedules(ctx, "t1", "ri-1", "https://github.com/org/app.git", invByBot, nil, "u1", nil); err != nil {
		t.Fatalf("syncSchedules: %v", err)
	}
	rows, _ := mem.ListByIntegration(ctx, "t1", "ri-1")
	if len(rows) != 1 {
		t.Fatalf("want exactly 1 schedule row (only the cron'd direct one), got %d: %+v", len(rows), rows)
	}
	if rows[0].RepoURL != "https://github.com/org/app.git" {
		t.Fatalf("schedule must carry the repo clone URL (stateful repo-bound bots), got %q", rows[0].RepoURL)
	}
	if rows[0].BotID != "sec-audit-source" || rows[0].Cron != "0 2 * * 1" || rows[0].NextFireAt.IsZero() {
		t.Errorf("schedule row: %+v", rows[0])
	}

	// Re-sync replaces, doesn't duplicate.
	if err := o.syncSchedules(ctx, "t1", "ri-1", "https://github.com/org/app.git", invByBot, nil, "u1", nil); err != nil {
		t.Fatal(err)
	}
	rows2, _ := mem.ListByIntegration(ctx, "t1", "ri-1")
	if len(rows2) != 1 {
		t.Errorf("re-sync must not duplicate, got %d", len(rows2))
	}
}

// TestSyncSchedules_CronOverride: the operator's chosen cron wins over the
// manifest suggested_cron.
func TestSyncSchedules_CronOverride(t *testing.T) {
	mem := cloudsched.NewMemoryStore()
	o := &Orchestrator{
		Schedules: mem,
		Now:       func() time.Time { return time.Unix(1700000000, 0).UTC() },
		NewID:     func() string { return "s1" },
	}
	invByBot := map[string][]bundle.Invocation{
		"sec-audit-source": {{Kind: bundle.InvocationKindSchedule, Schedule: &bundle.InvocationSchedule{SuggestedCron: "0 2 * * 1"}}},
	}
	ctx := context.Background()
	if err := o.syncSchedules(ctx, "t1", "ri-1", "https://github.com/org/app.git", invByBot, map[string]string{"sec-audit-source": "30 9 * * *"}, "u1", nil); err != nil {
		t.Fatal(err)
	}
	rows, _ := mem.ListByIntegration(ctx, "t1", "ri-1")
	if len(rows) != 1 || rows[0].Cron != "30 9 * * *" {
		t.Errorf("operator cron override should win, got %+v", rows)
	}
}

// TestSyncSchedules_ReprovisionKeepsOperatorRow: a re-provision rebuilds the
// row from the manifest but must keep what the operator and the ticker wrote
// on it — the id (runs and audit entries point at it), the vars (merged over
// the manifest's default_vars, operator keys winning), the last fire and the
// cron. Losing the vars is how a weekly that depended on `open_mr` silently
// stopped delivering.
func TestSyncSchedules_ReprovisionKeepsOperatorRow(t *testing.T) {
	mem := cloudsched.NewMemoryStore()
	now := time.Unix(1700000000, 0).UTC()
	var idc int
	o := &Orchestrator{
		Schedules: mem,
		Now:       func() time.Time { return now },
		NewID:     func() string { idc++; return "sched-" + string(rune('a'+idc)) },
	}
	const repo = "https://github.com/org/app.git"
	inv := map[string][]bundle.Invocation{
		"docs-refresh": {{Kind: bundle.InvocationKindSchedule, Schedule: &bundle.InvocationSchedule{SuggestedCron: "0 3 * * *"}}},
	}
	ctx := context.Background()
	if err := o.syncSchedules(ctx, "t1", "ri-1", repo, inv, map[string]string{"docs-refresh": "0 4 * * 1"}, "u1", nil); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	rows, _ := mem.ListByIntegration(ctx, "t1", "ri-1")
	if len(rows) != 1 {
		t.Fatalf("want 1 row after the first sync, got %d", len(rows))
	}
	first := rows[0]

	// The operator tunes the row, then the ticker fires it once.
	vars := map[string]string{"mode": "incremental", "open_mr": "true"}
	if _, err := mem.Update(ctx, first.ID, cloudsched.SchedulePatch{Vars: &vars, UpdatedAt: now}); err != nil {
		t.Fatalf("operator patch: %v", err)
	}
	fired := now.Add(time.Hour)
	if won, err := mem.ClaimTick(ctx, first.ID, first.NextFireAt, fired.Add(24*time.Hour), fired); err != nil || !won {
		t.Fatalf("claim tick: won=%v err=%v", won, err)
	}

	// Re-provision with no explicit cron; the manifest meanwhile gained a
	// default for a key the operator already set and one brand-new key.
	inv["docs-refresh"][0].Schedule.DefaultVars = map[string]string{"mode": "full", "scope_notes": "weekly"}
	if err := o.syncSchedules(ctx, "t1", "ri-1", repo, inv, nil, "u1", nil); err != nil {
		t.Fatalf("re-sync: %v", err)
	}
	rows, _ = mem.ListByIntegration(ctx, "t1", "ri-1")
	if len(rows) != 1 {
		t.Fatalf("want 1 row after the re-sync, got %d", len(rows))
	}
	got := rows[0]
	if got.ID != first.ID {
		t.Errorf("re-provision must keep the row id (runs and audit point at it): %q -> %q", first.ID, got.ID)
	}
	want := map[string]string{"mode": "incremental", "open_mr": "true", "scope_notes": "weekly"}
	if len(got.Vars) != len(want) {
		t.Errorf("vars: want %v, got %v", want, got.Vars)
	}
	for k, v := range want {
		if got.Vars[k] != v {
			t.Errorf("vars[%q]: want %q, got %q (operator keys must win over manifest defaults, new defaults must land)", k, v, got.Vars[k])
		}
	}
	if got.LastFireAt == nil || !got.LastFireAt.Equal(fired) {
		t.Errorf("last fire must survive the re-provision: want %v, got %v", fired, got.LastFireAt)
	}
	if got.Cron != "0 4 * * 1" {
		t.Errorf("the operator's cron must survive a re-provision without an explicit cron: got %q", got.Cron)
	}
}

// A mode no lane honours (deliver until #3136) provisions nothing: no
// command route, no forge-event lane — never a launch by default.
func TestAModeNoLaneHonoursProvisionsNoRoute(t *testing.T) {
	m, err := buildCommandMap([]string{"parked-bot"}, map[string][]bundle.Invocation{
		"parked-bot": {cmdInv("parkly", "deliver", "", "")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if routes, ok := m["parkly"]; ok {
		t.Fatalf("a deliver command was routed: %+v", routes)
	}

	rules := buildBotRules([]string{"parked-bot"}, nil, map[string][]bundle.Invocation{
		"parked-bot": {{Kind: bundle.InvocationKindForge, Mode: bundle.ExecutionDeliver, Forge: &bundle.InvocationForge{Event: bundle.ForgeEventPullRequest}}},
	})
	for _, r := range rules {
		if r.MatchesEvent(bundle.ForgeEventPullRequest) {
			t.Fatalf("a deliver forge invocation claimed the event lane: %+v", r)
		}
	}
}
