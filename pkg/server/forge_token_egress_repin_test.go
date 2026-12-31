package server

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/forge"
)

// setManagedLock writes a stored egress lock that does not name the forge,
// the shape of a record pinned before the forge's hosts were listed.
func setManagedLock(t *testing.T, s *Server, secretID string, hosts ...string) {
	t.Helper()
	gs, err := s.genericSecrets.Get(context.Background(), secretID)
	if err != nil {
		t.Fatal(err)
	}
	gs.AllowedHosts = hosts
	if err := s.genericSecrets.Update(context.Background(), gs); err != nil {
		t.Fatal(err)
	}
}

func assertManagedLockHolds(t *testing.T, s *Server, secretID string, want ...string) {
	t.Helper()
	gs, err := s.genericSecrets.Get(context.Background(), secretID)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) < 2 {
		t.Fatalf("the expected lock %v names no forge host", want)
	}
	for _, h := range want {
		if !slices.Contains(gs.AllowedHosts, h) {
			t.Errorf("after the token write the lock is %v, want it to hold %s", gs.AllowedHosts, h)
		}
	}
}

// A PAT replacement rewrites the managed secret and re-pins its egress lock
// to the connection's forge hosts, keeping the operator's own pin.
func TestForgeConnectionReplaceTokenRepinsTheEgressLock(t *testing.T) {
	gl := &patRotateGitLab{users: map[string]map[string]any{
		"glpat-old": {"id": 7, "username": "botuser"},
		"glpat-new": {"id": 7, "username": "botuser"},
	}}
	srv := gl.server()
	defer srv.Close()
	s := newForgeTestServer(t)
	s.auditStore = audit.NewMemoryStore()
	conn := seedPATConnectionWithRepo(t, s, srv.URL, "glpat-old")
	setManagedLock(t, s, conn.ManagedSecretID, "mirror.example.org")

	if w := patchConnection(t, s, conn.ID, `{"pat":"glpat-new"}`); w.Code != http.StatusOK {
		t.Fatalf("patch: code=%d body=%s", w.Code, w.Body.String())
	}
	assertManagedLockHolds(t, s, conn.ManagedSecretID, append(forge.ForgeTokenEgressHosts(&conn), "mirror.example.org")...)
}

// An OAuth re-authorise rewrites the managed secret and re-pins its egress
// lock to the connection's forge hosts, keeping the operator's own pin.
func TestForgeReauthorizeRepinsTheEgressLock(t *testing.T) {
	s, _, conn := seedReauthWorld(t)
	setManagedLock(t, s, conn.ManagedSecretID, "mirror.example.org")

	w := reauthorize(t, s, superAdminCtx(), conn.ID, `{"next":"/integrations"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("reauthorize: code=%d body=%s", w.Code, w.Body.String())
	}
	if cb := driveOAuthCallback(t, s, w); cb.Code != http.StatusFound {
		t.Fatalf("callback: code=%d body=%s", cb.Code, cb.Body.String())
	}
	assertManagedLockHolds(t, s, conn.ManagedSecretID, append(forge.ForgeTokenEgressHosts(&conn), "mirror.example.org")...)
}
