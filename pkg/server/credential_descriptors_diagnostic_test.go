package server

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// legacyParkEvent is the run_failed event a runner that named the capped key
// in its park error wrote: the diagnostic carries its "error" as evidence.
func legacyParkEvent() store.Event {
	return store.Event{
		Type: store.EventRunFailed,
		Data: map[string]any{"code": string(store.FailureCredSlotWait), "error": legacyParkError},
	}
}

// wantDiagnosticUnnamed fails unless the diagnostic body reads the park
// sentence with its key unnamed, in its message AND in every evidence
// detail — two fields, each judged on its own.
func wantDiagnosticUnnamed(t *testing.T, who string, body []byte) {
	t.Helper()
	var d runview.DiagnosticProjection
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("%s: decode the diagnostic: %v (body %s)", who, err, body)
	}
	if strings.Contains(d.Message, legacyParkKey) || !strings.Contains(d.Message, legacyParkUnnamed) {
		t.Fatalf("%s reads the diagnostic message %q, want the park sentence with the capped key unnamed", who, d.Message)
	}
	details := 0
	for _, ev := range d.Evidence {
		for k, v := range ev.Details {
			if strings.Contains(v, legacyParkKey) {
				t.Fatalf("%s reads the capped key in the diagnostic evidence %s[%s] = %q", who, ev.Type, k, v)
			}
			if strings.Contains(v, legacyParkUnnamed) {
				details++
			}
		}
	}
	if details == 0 {
		t.Fatalf("%s reads no park sentence in the diagnostic evidence: the witness is gone (body %s)", who, body)
	}
}

// The run's diagnostic (GET /api/runs/{id}/diagnostic) judges the key like
// the snapshot that embeds the same projection: a super-admin and the
// team's admin of a run its own keys funded read it; a viewer reads the
// sentence unnamed, in the message and in the evidence.
func TestCredentialDescriptors_LegacyParkErrorInTheRunDiagnostic(t *testing.T) {
	srv := newDescriptorRunServer(t)
	seedScopedRun(t, srv, "run-legacy-park", []string{legacyParkKey}, []string{store.CredentialTierBYOK}, legacyParkEvent())
	setRunError(t, srv, "run-legacy-park", legacyParkError, nil)
	path := "/api/runs/run-legacy-park/diagnostic"
	for who, ctx := range map[string]context.Context{
		"the super-admin":   superRunCtx(),
		"the t1 team admin": runCallerCtx("teamadmin", identity.RoleAdmin),
	} {
		if body := callAs(t, ctx, srv.handleGetRunDiagnostic, path, "id", "run-legacy-park"); !strings.Contains(string(body), legacyParkError) {
			t.Fatalf("%s, who administers the key, lost it in the diagnostic: %s", who, body)
		}
	}
	viewer := runCallerCtx("teamviewer", identity.RoleViewer)
	wantDiagnosticUnnamed(t, "the viewer", callAs(t, viewer, srv.handleGetRunDiagnostic, path, "id", "run-legacy-park"))
}

// The cross-store branch (?store=, a local daemon reading another store)
// serves the diagnostic through the same verdict.
func TestCredentialDescriptors_LegacyParkErrorInTheCrossStoreDiagnostic(t *testing.T) {
	srv := newDescriptorRunServer(t)
	xs, dir := newCrossStore(t)
	ctx := context.Background()
	const runID = "run-x-legacy-park"
	if _, err := xs.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := xs.SetRunCredStamp(ctx, runID, store.RunCredStamp{Fingerprints: []string{legacyParkKey}, Tiers: []string{store.CredentialTierBYOK}}); err != nil {
		t.Fatal(err)
	}
	evt := legacyParkEvent()
	evt.RunID = runID
	if _, err := xs.AppendEvent(ctx, runID, evt); err != nil {
		t.Fatal(err)
	}
	run, err := xs.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	run.TenantID = "t1"
	run.Status = store.RunStatusFailedResumable
	run.Error = legacyParkError
	if err := xs.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	path := "/api/runs/" + runID + "/diagnostic?store=" + url.QueryEscape(dir)
	if body := callAs(t, superRunCtx(), srv.handleGetRunDiagnostic, path, "id", runID); !strings.Contains(string(body), legacyParkError) {
		t.Fatalf("the super-admin lost the key in the cross-store diagnostic: %s", body)
	}
	wantDiagnosticUnnamed(t, "the viewer of the cross-store diagnostic", callAs(t, runCallerCtx("teamviewer", identity.RoleViewer), srv.handleGetRunDiagnostic, path, "id", runID))
}
