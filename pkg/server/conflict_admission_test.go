package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// conflictRouteRequests are the three routes that list a run's merge
// conflicts and encode them.
var conflictRouteRequests = []struct{ method, path, body string }{
	{http.MethodGet, "/api/runs/run-1/merge/conflicts", ""},
	{http.MethodPost, "/api/runs/run-1/merge/conflicts/resolve", `{"path":"a.txt","content":"x\n"}`},
	{http.MethodPost, "/api/runs/run-1/merge/conflicts/resolve-with-agent", `{}`},
}

// serveConflictRoute serves one conflict route request against the
// server's mux.
func serveConflictRoute(t *testing.T, srv *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

// Every route that lists a run's merge conflicts takes its weight of the
// server-wide admission ceiling the DSL readings share: while the ceiling
// is held, each is refused 503 + Retry-After with its stable code, never
// listed on top of the listings and readings already running.
func TestConflictListingAdmission_RefusesPastTheCeiling(t *testing.T) {
	t.Setenv(EnvReadAdmissionMaxBytes, "8") // a listing clamps to the whole ceiling
	t.Setenv(EnvReadAdmissionWait, "50ms")
	srv := newAdmissionTestServer(t)
	if srv.readAdmission == nil {
		t.Fatal("the gate is nil — the env ceiling did not resolve")
	}
	if err := srv.readAdmission.sem.Acquire(context.Background(), 8); err != nil {
		t.Fatalf("occupy the gate: %v", err)
	}
	defer srv.readAdmission.sem.Release(8)
	for _, rq := range conflictRouteRequests {
		rec := serveConflictRoute(t, srv, rq.method, rq.path, rq.body)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s past the aggregate bound = %d %s, want 503", rq.method, rq.path, rec.Code, rec.Body.String())
			continue
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s %s: the 503 carries no Retry-After", rq.method, rq.path)
		}
		if !strings.Contains(rec.Body.String(), conflictListingCode) {
			t.Errorf("%s %s: the refusal body = %q, want the stable %s code", rq.method, rq.path, rec.Body.String(), conflictListingCode)
		}
	}
}

// The twin: on an unheld gate the same requests go through to the run
// (unknown here), never refused by the bound.
func TestConflictListingAdmission_ServesUnderTheCeiling(t *testing.T) {
	t.Setenv(EnvReadAdmissionMaxBytes, "8")
	t.Setenv(EnvReadAdmissionWait, "50ms")
	srv := newAdmissionTestServer(t)
	for _, rq := range conflictRouteRequests {
		rec := serveConflictRoute(t, srv, rq.method, rq.path, rq.body)
		if rec.Code == http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), conflictListingCode) {
			t.Errorf("%s %s on an unheld gate = %d %s, want it served", rq.method, rq.path, rec.Code, rec.Body.String())
		}
	}
}

// A conflict bound that is no whole number of MiB answers 500 with its
// stable code, before any listing — the weight it sets cannot be computed —
// and the server log names the variable.
func TestConflictListingAdmission_MalformedBoundNamesItsVariable(t *testing.T) {
	t.Setenv(runtime.EnvConflictMaxTotalMB, "lots")
	var logged bytes.Buffer
	workDir := t.TempDir()
	srv := New(Config{
		WorkDir:                 workDir,
		StoreDir:                workDir + "/.iterion",
		SkipProjectRegistration: true,
	}, iterlog.New(iterlog.LevelError, &logged))
	for _, rq := range conflictRouteRequests {
		logged.Reset()
		rec := serveConflictRoute(t, srv, rq.method, rq.path, rq.body)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), conflictBoundsCode) {
			t.Errorf("%s %s with a malformed bound = %d %s, want 500 with %s", rq.method, rq.path, rec.Code, rec.Body.String(), conflictBoundsCode)
		}
		if !strings.Contains(logged.String(), runtime.EnvConflictMaxTotalMB) {
			t.Errorf("%s %s: the server log %q does not name %s", rq.method, rq.path, logged.String(), runtime.EnvConflictMaxTotalMB)
		}
	}
}
