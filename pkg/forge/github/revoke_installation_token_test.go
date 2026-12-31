package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// revokeServer answers DELETE /installation/token with code and records the
// method, path and Authorization header of every request.
func revokeServer(t *testing.T, code int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// The revocation presents the token itself to DELETE /installation/token.
func TestRevokeInstallationToken_PresentsTheTokenToTheRevocationEndpoint(t *testing.T) {
	srv, seen := revokeServer(t, http.StatusNoContent)
	if err := RevokeInstallationToken(context.Background(), srv.Client(), srv.URL+"/api/v3", "ghs_run"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if got := seen(); len(got) != 1 || got[0] != "DELETE /api/v3/installation/token token ghs_run" {
		t.Fatalf("requests = %q, want one DELETE /installation/token presenting the token", got)
	}
}

// A token GitHub no longer accepts is already what the revocation wants.
func TestRevokeInstallationToken_AnAlreadyDeadTokenIsRevoked(t *testing.T) {
	srv, _ := revokeServer(t, http.StatusUnauthorized)
	if err := RevokeInstallationToken(context.Background(), srv.Client(), srv.URL, "ghs_dead"); err != nil {
		t.Fatalf("revoking an already dead token: %v, want nil (idempotent)", err)
	}
}

// Any other refusal is an error: the token stays live and the caller retries.
func TestRevokeInstallationToken_AFailedRevocationIsAnError(t *testing.T) {
	for _, code := range []int{http.StatusInternalServerError, http.StatusForbidden, http.StatusNotFound} {
		srv, _ := revokeServer(t, code)
		if err := RevokeInstallationToken(context.Background(), srv.Client(), srv.URL, "ghs_live"); err == nil {
			t.Errorf("revocation answered %d reported success: the token stays live in silence", code)
		}
	}
}
