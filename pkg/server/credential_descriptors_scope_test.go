package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/credusage"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A credential's identity belongs to the scope that HOLDS the credential, not
// to the team that spent it: a team's views carry the fingerprints of org-tier
// keys, pool donors' credentials and the platform's own, and the deployment's
// ambient credential rides the delegate session labels. Each scenario asks the
// caller who administers the holding scope first, so a view that carries
// nothing at all cannot pass for a redaction.

// superRunCtx is a super-admin serving a run route of team t1.
func superRunCtx() context.Context {
	ctx := auth.WithIdentity(context.Background(), auth.Identity{UserID: "admin", TeamID: "t1", IsSuperAdmin: true, Role: identity.RoleOwner, Via: "super-admin"})
	return store.WithIdentity(ctx, "t1", "admin")
}

// seedScopedRun adds run runID of team t1 to srv's store, its latest
// resolution sealing stamp funded by tiers, and appends events.
func seedScopedRun(t *testing.T, srv *Server, runID string, stamp, tiers []string, events ...store.Event) {
	t.Helper()
	st, err := store.New(srv.cfg.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRunCredStamp(ctx, runID, store.RunCredStamp{Fingerprints: stamp, Tiers: tiers}); err != nil {
		t.Fatal(err)
	}
	run, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	run.TenantID = "t1"
	if err := st.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	for _, evt := range events {
		evt.RunID = runID
		if _, err := st.AppendEvent(ctx, runID, evt); err != nil {
			t.Fatal(err)
		}
	}
}

// runViews answers the snapshot's cred_fingerprints and the events'
// credential_fingerprint values runID shows the caller of ctx.
func runViews(t *testing.T, srv *Server, ctx context.Context, runID string) (stamp, events []string) {
	t.Helper()
	snap := callAs(t, ctx, srv.handleGetRun, "/api/runs/"+runID, "id", runID)
	evts := callAs(t, ctx, srv.handleGetRunEvents, "/api/runs/"+runID+"/events", "id", runID)
	return descriptorValues(t, snap, []string{"cred_fingerprints"}), descriptorValues(t, evts, []string{"credential_fingerprint"})
}

func spendEvent(node, fp string) store.Event {
	return store.Event{Type: store.EventNodeFinished, NodeID: node, Data: map[string]any{
		"credential_channel": "run slot", "credential_slot": "anthropic", "credential_fingerprint": fp,
	}}
}

// The team usage view lists, under the team, the spend of credentials the
// team does not hold: an org-tier key (its org's), the platform's, a pool
// donor's. Each row's fingerprint is served on its tier's verdict.
func TestCredentialDescriptors_TeamUsageRowsByTier(t *testing.T) {
	s := newDescriptorsTestServer(t)
	now := time.Now().UTC()
	seedCredUsage(t, s.credUsage, now, "fp-team-key", "anthropic", credusage.TierTeam, "t1", credusage.NatureMetered, "claw", 1)
	seedCredUsage(t, s.credUsage, now, "fp-org-key", "openai", credusage.TierOrg, "t1", credusage.NatureMetered, "claw", 1)
	seedCredUsage(t, s.credUsage, now, "fp-platform-key", "anthropic", credusage.TierPlatform, "t1", credusage.NatureMetered, "claw", 1)
	seedCredUsage(t, s.credUsage, now, "fp-pool-donor", "claude_code", credusage.TierPool, "t1", credusage.NatureEstimate, "claw", 1)
	path := "/api/teams/t1/credentials/usage"
	wantDescriptors(t, "the super-admin", callAs(t, superAdminCtx(), s.handleTeamCredentialUsage, path, "id", "t1"),
		"fp-team-key", "fp-org-key", "fp-platform-key", "fp-pool-donor")
	wantDescriptors(t, "the o1 org admin", callAs(t, orgAdminCtx(), s.handleTeamCredentialUsage, path, "id", "t1"),
		"fp-team-key", "fp-org-key")
	body := callAs(t, teamAdminCtx(), s.handleTeamCredentialUsage, path, "id", "t1")
	var view credentialUsageListView
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Credentials) != 4 {
		t.Fatalf("the team admin no longer reads every row the team spent: %s", body)
	}
	wantDescriptors(t, "the t1 team admin", body, "fp-team-key")
}

// A run funded by the platform beside the team's own key: the stamp does not
// say which fingerprint is whose, so a team admin reads none of them, in the
// header or the events; a super-admin reads all.
func TestCredentialDescriptors_RunFundedByThePlatform(t *testing.T) {
	srv := newDescriptorRunServer(t)
	stamp := []string{"fp-platform", "fp-team"}
	seedScopedRun(t, srv, "run-platform", stamp, []string{store.CredentialTierBYOK, store.CredentialTierPlatform}, spendEvent("n1", "fp-platform"))
	gotStamp, gotEvents := runViews(t, srv, superRunCtx(), "run-platform")
	if !slices.Equal(gotStamp, stamp) || !slices.Equal(gotEvents, []string{"fp-platform"}) {
		t.Fatalf("the super-admin reads stamp %q events %q, want %q and [fp-platform]", gotStamp, gotEvents, stamp)
	}
	gotStamp, gotEvents = runViews(t, srv, runCallerCtx("teamadmin", identity.RoleAdmin), "run-platform")
	if len(gotStamp) != 0 || len(gotEvents) != 0 {
		t.Fatalf("the t1 team admin reads stamp %q events %q of a run the platform funded", gotStamp, gotEvents)
	}
}

// A run funded by its org's shared key: shown to the org's admins, not to a
// team admin who does not administer the org.
func TestCredentialDescriptors_RunFundedByTheOrgTier(t *testing.T) {
	srv := newDescriptorRunServer(t)
	stamp := []string{"fp-org", "fp-team"}
	seedScopedRun(t, srv, "run-org", stamp, []string{store.CredentialTierBYOK, store.CredentialTierOrg}, spendEvent("n1", "fp-org"))
	gotStamp, gotEvents := runViews(t, srv, runCallerCtx("orgadmin", identity.RoleAdmin), "run-org")
	if !slices.Equal(gotStamp, stamp) || !slices.Equal(gotEvents, []string{"fp-org"}) {
		t.Fatalf("the o1 org admin reads stamp %q events %q, want %q and [fp-org]", gotStamp, gotEvents, stamp)
	}
	gotStamp, gotEvents = runViews(t, srv, runCallerCtx("teamadmin", identity.RoleAdmin), "run-org")
	if len(gotStamp) != 0 || len(gotEvents) != 0 {
		t.Fatalf("the t1 team admin reads stamp %q events %q of a run its org's key funded", gotStamp, gotEvents)
	}
}

// A run whose funding tiers were never recorded shows its stamp to
// super-admins only: nothing says the fingerprints are the team's.
func TestCredentialDescriptors_RunWithUnknownTiers(t *testing.T) {
	srv := newDescriptorRunServer(t)
	seedScopedRun(t, srv, "run-untiered", []string{"fp-unknown"}, nil, spendEvent("n1", "fp-unknown"))
	if gotStamp, _ := runViews(t, srv, superRunCtx(), "run-untiered"); !slices.Equal(gotStamp, []string{"fp-unknown"}) {
		t.Fatalf("the super-admin reads stamp %q, want [fp-unknown]", gotStamp)
	}
	if gotStamp, gotEvents := runViews(t, srv, runCallerCtx("teamadmin", identity.RoleAdmin), "run-untiered"); len(gotStamp) != 0 || len(gotEvents) != 0 {
		t.Fatalf("the t1 team admin reads stamp %q events %q of a run with no recorded tiers", gotStamp, gotEvents)
	}
}

// A run funded by the team's own keys now, whose events carry a fingerprint
// outside the stamp (an earlier attempt's credential, the pod's ambient one):
// the team admin reads the stamp's, never the other.
func TestCredentialDescriptors_EventFingerprintOutsideTheStamp(t *testing.T) {
	srv := newDescriptorRunServer(t)
	seedScopedRun(t, srv, "run-restamped", []string{"fp-team"}, []string{store.CredentialTierBYOK},
		spendEvent("n1", "fp-earlier-platform"), spendEvent("n2", "fp-team"))
	if _, gotEvents := runViews(t, srv, superRunCtx(), "run-restamped"); !slices.Equal(gotEvents, []string{"fp-earlier-platform", "fp-team"}) {
		t.Fatalf("the super-admin reads events %q, want both", gotEvents)
	}
	_, gotEvents := runViews(t, srv, runCallerCtx("teamadmin", identity.RoleAdmin), "run-restamped")
	if !slices.Equal(gotEvents, []string{"fp-team"}) {
		t.Fatalf("the t1 team admin reads events %q, want [fp-team] alone", gotEvents)
	}
}

// A capacity park written by a runner that predates the key named the lost
// key under run_retry_scheduled.data.subject: judged like a credential
// fingerprint.
func TestCredentialDescriptors_LegacyCapacityParkSubject(t *testing.T) {
	srv := newDescriptorRunServer(t)
	seedScopedRun(t, srv, "run-parked", []string{"fp-team"}, []string{store.CredentialTierBYOK}, store.Event{
		Type: store.EventRunRetryScheduled,
		Data: map[string]any{"code": string(store.FailureCredSlotWait), "reason": store.RetryReasonCredSlot, "subject": "fp-capped-platform"},
	})
	path := "/api/runs/run-parked/events"
	if body := callAs(t, superRunCtx(), srv.handleGetRunEvents, path, "id", "run-parked"); !strings.Contains(string(body), `"subject":"fp-capped-platform"`) {
		t.Fatalf("the super-admin lost the park's subject: %s", body)
	}
	body := callAs(t, runCallerCtx("teamviewer", identity.RoleViewer), srv.handleGetRunEvents, path, "id", "run-parked")
	wantListed(t, "the viewer", body, string(store.FailureCredSlotWait))
	if strings.Contains(string(body), "fp-capped-platform") {
		t.Fatalf("the viewer reads the capped key's fingerprint in the park's subject: %s", body)
	}
}

// The delegate session label of the ambient family carries the digest of the
// deployment's inherited credential ("anthropic-env:<fingerprint>[:<base>]")
// in the events' `fingerprint`, a node output's `_session_fingerprint`, the
// header's nodes_served and the checkpoint. Below super-admin every one is
// reduced to its family.
func TestCredentialDescriptors_AmbientSessionLabels(t *testing.T) {
	fp := secrets.FingerprintSHA256("sk-ant-ambient-descriptor-test")
	label := "anthropic-env:" + fp
	labelWithBase := label + ":https://gw.example"
	srv := newDescriptorRunServer(t)
	seedScopedRun(t, srv, "run-ambient", []string{"fp-team"}, []string{store.CredentialTierBYOK},
		store.Event{Type: store.EventDelegateFinished, NodeID: "n1", Data: map[string]any{
			"backend": "claude_code", "fingerprint": labelWithBase,
			"nodes_served": []any{map[string]any{"node": "n1", "fingerprint": label}},
		}},
		store.Event{Type: store.EventNodeFinished, NodeID: "n1", Data: map[string]any{
			"output": map[string]any{"_session_fingerprint": label, "text": "done"},
		}},
	)
	st, err := store.New(srv.cfg.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.LoadRun(context.Background(), "run-ambient")
	if err != nil {
		t.Fatal(err)
	}
	run.NodesServed = map[string]store.NodeServed{"n1": {Backend: "claude_code", Fingerprint: label}}
	run.Checkpoint = &store.Checkpoint{NodeID: "n1", BackendSessionFingerprint: label,
		Outputs: map[string]map[string]any{"n1": {"_session_fingerprint": labelWithBase}}}
	if err := st.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}

	snapPath, eventsPath := "/api/runs/run-ambient", "/api/runs/run-ambient/events"
	superSnap := callAs(t, superRunCtx(), srv.handleGetRun, snapPath, "id", "run-ambient")
	superEvents := callAs(t, superRunCtx(), srv.handleGetRunEvents, eventsPath, "id", "run-ambient")
	for name, body := range map[string][]byte{"snapshot": superSnap, "events": superEvents} {
		if !strings.Contains(string(body), fp) {
			t.Fatalf("the super-admin's %s lost the ambient label: %s", name, body)
		}
	}
	for _, who := range []struct {
		name string
		ctx  context.Context
	}{
		{"the t1 team admin", runCallerCtx("teamadmin", identity.RoleAdmin)},
		{"the t1 viewer", runCallerCtx("teamviewer", identity.RoleViewer)},
	} {
		snap := callAs(t, who.ctx, srv.handleGetRun, snapPath, "id", "run-ambient")
		events := callAs(t, who.ctx, srv.handleGetRunEvents, eventsPath, "id", "run-ambient")
		for name, body := range map[string][]byte{"snapshot": snap, "events": events} {
			if strings.Contains(string(body), fp) {
				t.Errorf("%s's %s carries the ambient credential's digest: %s", who.name, name, body)
			}
		}
		if !strings.Contains(string(snap), `"backend_session_fingerprint":"anthropic-env"`) ||
			!strings.Contains(string(events), `"fingerprint":"anthropic-env:https://gw.example"`) {
			t.Errorf("%s no longer reads the session's family: snapshot %s events %s", who.name, snap, events)
		}
	}
}

// The provider-verified email of a team forfait names the account as surely
// as its fingerprint: a viewer reads neither, nor a label that only repeats
// the email. same_account_ranks stays — the studio groups the chain on it,
// and it names no account.
func TestCredentialDescriptors_OAuthAccountEmail(t *testing.T) {
	s := newDescriptorsTestServer(t)
	acct := "account:anthropic:" + strings.Repeat("ab", 32)
	for rank, rec := range []struct{ id, label string }{{"oauth-r0", "subscriber@example.org"}, {"oauth-r1", "team-sub"}} {
		if err := s.oauthStore.Upsert(context.Background(), secrets.OAuthRecord{
			ID: rec.id, UserID: secrets.OrgOwnerKey("t1"), Kind: secrets.OAuthKindClaudeCode, Rank: rank,
			Fingerprint: acct, AccountLabel: rec.label, AccountEmail: "subscriber@example.org",
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	path := "/api/teams/t1/oauth/connections"
	admin := callAs(t, teamAdminCtx(), s.handleTeamListOAuth, path, "id", "t1")
	if n := strings.Count(string(admin), `"account_email":"subscriber@example.org"`); n != 2 {
		t.Fatalf("the team admin reads the account email %d times, want 2: %s", n, admin)
	}
	body := callAs(t, teamViewerCtx(), s.handleTeamListOAuth, path, "id", "t1")
	var view oauthConnectionsView
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Connections) != 2 {
		t.Fatalf("the viewer no longer lists the chain: %s", body)
	}
	if strings.Contains(string(body), "subscriber@example.org") {
		t.Fatalf("the viewer reads the account's email: %s", body)
	}
	if view.Connections[1].AccountLabel != "team-sub" {
		t.Fatalf("the viewer lost a label that is not the email: %s", body)
	}
	if !slices.Equal(view.Connections[0].SameAccountRanks, []int{1}) {
		t.Fatalf("the viewer lost same_account_ranks: %s", body)
	}
}

// The credential probe's audit rows: a window's key lists the fingerprints of
// the credentials its runs met the wall on, and the team's audit trail is
// read by team admins who do not administer those credentials.
func TestCredentialProbe_TheAuditTrailNamesNoCredential(t *testing.T) {
	w := newCredWorld(t)
	mem := audit.NewMemoryStore()
	w.s.auditStore = mem
	wall := w.start.Add(4 * 24 * time.Hour)
	for i, id := range []string{"run-a", "run-b"} {
		w.f.park(id, []string{"fp-zai-weekly"}, w.start.Add(-time.Duration(40-i)*time.Minute), wall)
	}
	w.onResume = func(id string) { w.later(runnerAnswers, func() { w.f.getsThrough(t, id) }) }
	w.run(0, runnerAnswers+time.Minute)
	if len(w.f.pullsAt(w.start.Add(runnerAnswers+time.Minute))) == 0 {
		t.Fatalf("fixture: no release after the canary's answer: %v", w.f.pulled)
	}
	for _, action := range []string{"run.retry.probed", "run.retry.released"} {
		var rows []audit.Event
		deadline := time.Now().Add(5 * time.Second)
		for {
			rows, _ = mem.ListByTenant(context.Background(), "team-1", audit.Page{Action: action})
			if len(rows) > 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if len(rows) == 0 {
			t.Fatalf("fixture: no %s audit row", action)
		}
		for _, row := range rows {
			raw, err := json.Marshal(row.Meta)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "fp-zai-weekly") {
				t.Errorf("%s audit meta names the window's credential: %s", action, raw)
			}
		}
	}
}

// An open run socket re-takes its credential verdict on every standing tick:
// a team admin demoted to viewer stops receiving credential fingerprints on
// the socket they opened as admin, without reconnecting.
func TestRunWS_ADemotedAdminsSocketLosesTheFingerprints(t *testing.T) {
	t.Setenv("ITERION_RUN_WS_STANDING_TICK", "50ms")
	srv, ts, guard := standingStack(t, store.RunStatusRunning)
	ctx := context.Background()
	tctx := store.WithTenant(ctx, "tenant-A")
	if err := guard.SetRunCredStamp(tctx, "run-1", store.RunCredStamp{Fingerprints: []string{"fp-ws"}, Tiers: []string{store.CredentialTierBYOK}}); err != nil {
		t.Fatal(err)
	}
	id := auth.Identity{UserID: "u-both", Email: "u-both@x", TeamID: "tenant-A",
		Credential: auth.CredentialAccessToken, SessionLineage: "lin-both"}
	conn := dialWithTicket(t, srv, ts, "/api/ws/runs/run-1", id)
	if err := conn.WriteJSON(runWSEnvelope{Type: wsTypeSubscribe, AckID: "s1"}); err != nil {
		t.Fatal(err)
	}
	awaitEnvelope(t, conn, 10*time.Second, wsTypeSnapshot)
	awaitBrokerSubscriber(t, srv, "run-1")

	seq := 0
	// liveFrame publishes one spend event on fp-ws and answers the frame
	// that carries it.
	liveFrame := func() string {
		t.Helper()
		seq++
		node := "n-live-" + time.Now().Format("150405.000000000")
		persisted, err := guard.AppendEvent(tctx, "run-1", store.Event{Type: store.EventNodeFinished, RunID: "run-1", NodeID: node,
			Data: map[string]any{"credential_channel": "run slot", "credential_fingerprint": "fp-ws"}})
		if err != nil {
			t.Fatal(err)
		}
		srv.runs.Broker().Publish(*persisted)
		for {
			env := awaitEnvelope(t, conn, 10*time.Second, wsTypeEvent, wsTypeEventBatch)
			if strings.Contains(string(env.Payload), node) {
				return string(env.Payload)
			}
		}
	}
	if frame := liveFrame(); !strings.Contains(frame, "fp-ws") {
		t.Fatalf("the team admin's socket does not carry the fingerprint before the demotion: %s", frame)
	}
	if err := srv.authStore().UpsertMembership(ctx, identity.Membership{UserID: "u-both", TeamID: "tenant-A", Role: identity.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	// The verdict moves on the next standing tick: poll on frames, never on
	// a sleep that guesses the tick.
	deadline := time.Now().Add(10 * time.Second)
	for {
		frame := liveFrame()
		if !strings.Contains(frame, "fp-ws") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the demoted (now viewer) socket still receives credential_fingerprint after %d frames: %s", seq, frame)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
