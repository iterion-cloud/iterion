package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A run parked on a lost capacity place, by a runner that still named the
// capped key in the run's Error. Runs parked that way stay in the store, and
// come back with a restored backup: every view masks the key at read.
const (
	legacyParkKey   = "fp-team-capped"
	legacyParkError = "parked: the capacity place its admission reserved on " + legacyParkKey +
		" was taken while the queue redelivered it — the run resumes by itself once a slot frees (checked every 1m0s, up to the run's max_wait)"
	legacyParkUnnamed = "reserved on one of its capped credentials was taken"
)

// setRunError writes text as the Error of run runID in srv's store.
func setRunError(t *testing.T, srv *Server, runID, text string, mutate func(*store.Run)) {
	t.Helper()
	st, err := store.New(srv.cfg.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = store.RunStatusFailedResumable
	run.Error = text
	if mutate != nil {
		mutate(run)
	}
	if err := st.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
}

// wantUnnamed fails unless body carries the park's sentence without its key.
func wantUnnamed(t *testing.T, who string, body []byte) {
	t.Helper()
	if strings.Contains(string(body), legacyParkKey) {
		t.Fatalf("%s reads the capped key %q in a stored park error: %s", who, legacyParkKey, body)
	}
	if !strings.Contains(string(body), legacyParkUnnamed) {
		t.Fatalf("%s no longer reads the park's sentence: %s", who, body)
	}
}

// The run's snapshot and its events judge the key like the run's stamp: a
// team admin of a run its team's keys alone funded reads it, as a
// super-admin does; a viewer reads the sentence unnamed.
func TestCredentialDescriptors_LegacyParkErrorInTheRunViews(t *testing.T) {
	srv := newDescriptorRunServer(t)
	seedScopedRun(t, srv, "run-legacy-park", []string{legacyParkKey}, []string{store.CredentialTierBYOK}, store.Event{
		Type: store.EventRunFailed,
		Data: map[string]any{"code": string(store.FailureCredSlotWait), "error": legacyParkError},
	})
	setRunError(t, srv, "run-legacy-park", legacyParkError, nil)
	snapPath, eventsPath := "/api/runs/run-legacy-park", "/api/runs/run-legacy-park/events"
	for who, ctx := range map[string]context.Context{
		"the super-admin":   superRunCtx(),
		"the t1 team admin": runCallerCtx("teamadmin", identity.RoleAdmin),
	} {
		for _, body := range [][]byte{
			callAs(t, ctx, srv.handleGetRun, snapPath, "id", "run-legacy-park"),
			callAs(t, ctx, srv.handleGetRunEvents, eventsPath, "id", "run-legacy-park"),
		} {
			if !strings.Contains(string(body), legacyParkError) {
				t.Fatalf("%s, who administers the key, lost it in the park error: %s", who, body)
			}
		}
	}
	viewer := runCallerCtx("teamviewer", identity.RoleViewer)
	wantUnnamed(t, "the viewer's snapshot", callAs(t, viewer, srv.handleGetRun, snapPath, "id", "run-legacy-park"))
	wantUnnamed(t, "the viewer's events", callAs(t, viewer, srv.handleGetRunEvents, eventsPath, "id", "run-legacy-park"))
}

// A team admin of a run the platform co-funded is not shown the key either:
// the stamp does not say which fingerprint is the team's.
func TestCredentialDescriptors_LegacyParkErrorOfAPlatformFundedRun(t *testing.T) {
	srv := newDescriptorRunServer(t)
	seedScopedRun(t, srv, "run-legacy-platform", []string{legacyParkKey, "fp-team"}, []string{store.CredentialTierBYOK, store.CredentialTierPlatform})
	setRunError(t, srv, "run-legacy-platform", legacyParkError, nil)
	body := callAs(t, runCallerCtx("teamadmin", identity.RoleAdmin), srv.handleGetRun, "/api/runs/run-legacy-platform", "id", "run-legacy-platform")
	wantUnnamed(t, "the t1 team admin of a platform-funded run", body)
}

// A run listing carries no credential stamp: its rows read the park error
// unnamed, for every caller — the run list and a run's children alike.
func TestCredentialDescriptors_LegacyParkErrorInRunListings(t *testing.T) {
	srv := newDescriptorRunServer(t)
	seedScopedRun(t, srv, "run-legacy-parent", []string{"fp-team"}, []string{store.CredentialTierBYOK})
	seedScopedRun(t, srv, "run-legacy-child", []string{legacyParkKey}, []string{store.CredentialTierBYOK})
	setRunError(t, srv, "run-legacy-child", legacyParkError, func(r *store.Run) { r.ParentRunID = "run-legacy-parent" })
	for who, ctx := range map[string]context.Context{
		"the viewer":      runCallerCtx("teamviewer", identity.RoleViewer),
		"the super-admin": superRunCtx(),
	} {
		list := callAs(t, ctx, srv.handleListRuns, "/api/runs?team_id=t1")
		wantListed(t, who, list, "run-legacy-child")
		wantUnnamed(t, who+"'s run list", list)
		children := callAs(t, ctx, srv.handleListRunChildren, "/api/runs/run-legacy-parent/children", "id", "run-legacy-parent")
		wantListed(t, who, children, "run-legacy-child")
		wantUnnamed(t, who+"'s child runs", children)
	}
}

// A run socket's snapshot is redacted through the socket's verdict: the
// team's admin reads the key, its viewer reads the sentence unnamed.
func TestRunWS_LegacyParkErrorInTheSnapshot(t *testing.T) {
	srv, ts, guard := standingStack(t, store.RunStatusFailedResumable)
	tctx := store.WithTenant(context.Background(), "tenant-A")
	if err := guard.SetRunCredStamp(tctx, "run-1", store.RunCredStamp{Fingerprints: []string{legacyParkKey}, Tiers: []string{store.CredentialTierBYOK}}); err != nil {
		t.Fatal(err)
	}
	run, err := guard.LoadRun(tctx, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	run.Error = legacyParkError
	if err := guard.SaveRun(tctx, run); err != nil {
		t.Fatal(err)
	}
	snapshotAs := func(userID string) []byte {
		t.Helper()
		id := auth.Identity{UserID: userID, Email: userID + "@x", TeamID: "tenant-A",
			Credential: auth.CredentialAccessToken, SessionLineage: "lin-" + userID}
		conn := dialWithTicket(t, srv, ts, "/api/ws/runs/run-1", id)
		if err := conn.WriteJSON(runWSEnvelope{Type: wsTypeSubscribe, AckID: "s1"}); err != nil {
			t.Fatal(err)
		}
		return awaitEnvelope(t, conn, 10*time.Second, wsTypeSnapshot).Payload
	}
	if admin := snapshotAs("u-both"); !strings.Contains(string(admin), legacyParkError) {
		t.Fatalf("the team admin's socket lost the key in the park error: %s", admin)
	}
	wantUnnamed(t, "the viewer's socket", snapshotAs("u-viewer-a"))
}

// The retry sweeper's audit rows named a probe's credential window — a list
// of fingerprints across every tier that funded the run — before it stopped:
// a stored row's window is served to super-admins only.
func TestAuditTrail_LegacyCredentialWindow(t *testing.T) {
	s := newOrgTestServer(t)
	mem := audit.NewMemoryStore()
	s.auditStore = mem
	seedTeam(t, s, "t1", "acme")
	ctx := context.Background()
	if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: "u1", TeamID: "t1", Role: identity.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if err := mem.Insert(ctx, audit.Event{ID: "a1", Scope: audit.ScopeTenant, TenantID: "t1", ActorKind: "system",
		Action: "run.retry.probed", Target: "run", TargetID: "run-x", CreatedAt: time.Now().UTC(),
		Meta: map[string]any{"probe": "run-y", "credential_window": "fp-window-platform,fp-window-team"}}); err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context) string {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleTeamAudit(w, orgReq(ctx, http.MethodGet, "/api/teams/t1/audit", "", "t1"))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if body := read(superAdminCtx()); !strings.Contains(body, "fp-window-platform") {
		t.Fatalf("the super-admin lost the probe's credential window: %s", body)
	}
	admin := read(auth.WithIdentity(ctx, auth.Identity{UserID: "u1", TeamID: "t1", Role: identity.RoleAdmin}))
	if !strings.Contains(admin, "run.retry.probed") || !strings.Contains(admin, `"probe":"run-y"`) {
		t.Fatalf("the team admin no longer reads the probe row: %s", admin)
	}
	if strings.Contains(admin, "fp-window") {
		t.Fatalf("the team admin reads the probe's credential window: %s", admin)
	}
}
