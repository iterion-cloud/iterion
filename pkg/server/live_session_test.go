package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// withLiveSession gives a test identity a REAL account and session: it
// seeds the account in the identity store of s's auth service when the test
// did not (active, super-admin as the identity claims), writes the root of a
// new lineage of it in the service's session store and names it on the
// identity, as a login does. The identity middleware asks every access
// token about its account and session (accessTokenStanding), so a token
// minted from an identity whose account does not exist, that names no
// session, or names a lineage no row holds is refused before any route runs.
func withLiveSession(t testing.TB, s *Server, id auth.Identity) auth.Identity {
	t.Helper()
	if s.authSvc == nil {
		t.Fatalf("withLiveSession(%s): the server has no auth service to open a session in", id.UserID)
	}
	ctx := context.Background()
	st := s.authSvc.Store()
	if _, err := st.GetUser(ctx, id.UserID); errors.Is(err, identity.ErrNotFound) {
		email := id.Email
		if email == "" {
			email = id.UserID + "@live-session.test"
		}
		if _, err := st.CreateUser(ctx, identity.User{ID: id.UserID, Email: email, Status: identity.UserStatusActive, IsSuperAdmin: id.IsSuperAdmin}); err != nil {
			t.Fatalf("withLiveSession(%s): seed the account: %v", id.UserID, err)
		}
	} else if err != nil {
		t.Fatalf("withLiveSession(%s): read the account: %v", id.UserID, err)
	}
	root, err := s.authSvc.OpenSessionForTest(ctx, id.UserID)
	if err != nil {
		t.Fatalf("withLiveSession(%s): open a session: %v", id.UserID, err)
	}
	id.Credential = auth.CredentialAccessToken
	id.SessionLineage, id.SessionGeneration = root.ID, root.Generation
	return id
}

// issueLive is s.signer.IssueAccess for id on a live account and session
// (withLiveSession).
func issueLive(t testing.TB, s *Server, id auth.Identity) (string, time.Time, error) {
	t.Helper()
	return s.signer.IssueAccess(withLiveSession(t, s, id))
}

// liveBearer is the access token of id on a live account and session of s
// (withLiveSession).
func liveBearer(t testing.TB, s *Server, id auth.Identity) string {
	t.Helper()
	tok, _, err := issueLive(t, s, id)
	if err != nil {
		t.Fatalf("liveBearer(%s): issue the access token: %v", id.UserID, err)
	}
	return tok
}

// liveSuperAdminCtx is superAdminCtx on a live session of s: the super-admin
// "admin" newOrgTestServer seeds, its access token naming a session s's auth
// service holds (withLiveSession). A route that asks the derivation
// chokepoint (auth.Service.CheckDerivation) refuses superAdminCtx's token,
// which names no session; a handler-direct call to such a route presents
// this identity instead.
func liveSuperAdminCtx(t testing.TB, s *Server) context.Context {
	t.Helper()
	return auth.WithIdentity(context.Background(), withLiveSession(t, s, auth.Identity{UserID: "admin", IsSuperAdmin: true}))
}
