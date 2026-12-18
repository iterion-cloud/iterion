package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

func patPods(t *testing.T, armed bool) (a, b *Server, id auth.Identity) {
	t.Helper()
	a, b, id, _ = platformReplicas(t)
	rows := pat.NewMemoryStore()
	for _, s := range []*Server{a, b} {
		s.pats = rows
		s.wirePATState()
	}
	if armed {
		if err := a.authSvc.ArmRecords(t.Context(), time.Now(), map[string]bool{id.UserID: true}); err != nil {
			t.Fatal(err)
		}
	}
	return a, b, id
}

func fixtureMint(t *testing.T, s *Server, actor auth.Identity, replace string, want bool) (string, pat.Token) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(dispatchContext(t, actor), "POST", "/api/me/tokens", nil)
	key, row, ok := s.mintPATRow(w, req, actor, pat.Token{Name: "test", CreatedAt: time.Now().UTC()}, replace, "")
	if ok != want || ok != (key != "") {
		t.Fatalf("mint status %d, accepted %v", w.Code, ok)
	}
	if ok && (row.Assurance == nil || len(row.Assurance.Proofs) == 0 || row.TeamID != "" || row.ProofStamp == nil) {
		t.Fatal("missing proof or unexpected pin")
	}
	return key, row
}

func patUsable(t *testing.T, s *Server, key string, want bool) {
	t.Helper()
	_, err := s.identityFromPAT(t.Context(), key)
	if (err == nil) != want {
		t.Fatalf("personal credential usability %v, want %v", err == nil, want)
	}
}

func fixtureEnable(t *testing.T, s *Server, id auth.Identity, row pat.Token, want int) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(dispatchContext(t, id), "POST", "/api/me/tokens/"+row.ID+"/enable", nil)
	r.SetPathValue("token_id", row.ID)
	s.handleEnablePAT(w, r)
	if w.Code != want {
		t.Fatalf("enable status %d, want %d", w.Code, want)
	}
}

func activateAuthenticator(t *testing.T, s *Server, id auth.Identity) auth.Identity {
	t.Helper()
	ctx := t.Context()
	e, err := s.authSvc.BeginTOTP(ctx, id, mfa.TransportClassical)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.authSvc.FinishTOTP(ctx, id, e.ID, e.Ticket, mfatest.Code(t, e.URI, time.Now()), mfa.TransportClassical, "ua", "ip")
	if err != nil || result.Session == nil {
		t.Fatalf("enrollment: %v", err)
	}
	next, err := s.signer.Verify(result.Session.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func TestPATFloorWitnesses(t *testing.T) {
	for _, name := range []string{"W137", "W160", "W215", "W243", "W1907", "W2202", "W2207"} {
		t.Run(name, func(t *testing.T) {
			a, b, id := patPods(t, true)
			key, row := fixtureMint(t, a, id, "", true)
			patUsable(t, b, key, true)
			before := row.Assurance.Clone()
			owner := activateAuthenticator(t, a, id)
			if _, err := b.authSvc.CheckStanding(t.Context(), id); err == nil {
				t.Fatal("old session survived")
			}
			if name == "W215" {
				if err := b.pats.Enable(t.Context(), row.ID); err != nil {
					t.Fatal(err)
				}
			}
			patUsable(t, a, key, false)
			patUsable(t, b, key, false)
			if name == "W2202" {
				fixtureMint(t, b, id, "", false)
			}
			fixtureMint(t, a, owner, row.ID, false)
			fixtureEnable(t, a, owner, row, http.StatusOK)
			patUsable(t, b, key, true)
			enabled, err := b.pats.Get(t.Context(), row.ID)
			if err != nil || enabled.TokenFloor <= row.TokenFloor || enabled.Assurance == nil || !reflect.DeepEqual(before, *enabled.Assurance) {
				t.Fatal("re-enable altered frozen proof or failed to record new floor")
			}
			if name == "W160" {
				_, err := a.authSvc.RemovePAT(t.Context(), a.pats, owner, row.UserID, row.ID, true)
				if err != nil {
					t.Fatal(err)
				}
				patUsable(t, b, key, false)
			}
			if name == "W243" {
				replacement, after := fixtureMint(t, a, owner, row.ID, true)
				if len(after.Assurance.Proofs) <= len(before.Proofs) {
					t.Fatal("regeneration did not take new proof")
				}
				patUsable(t, b, key, false)
				patUsable(t, b, replacement, true)
			}
		})
	}
}

func TestPATResetWitnesses(t *testing.T) {
	for _, name := range []string{"W249", "W1707", "W1912"} {
		t.Run(name, func(t *testing.T) {
			armed := name != "W249"
			a, b, id := patPods(t, armed)
			if armed {
				id = activateAuthenticator(t, a, id)
			}
			key, row := fixtureMint(t, a, id, "", true)
			patUsable(t, b, key, true)
			ctx := t.Context()
			target, err := a.authStore().GetUser(ctx, id.UserID)
			if err != nil {
				t.Fatal(err)
			}
			reset, err := a.authSvc.ResetAccount(ctx, id, target)
			if err != nil {
				t.Fatal(err)
			}
			changed, err := a.authSvc.ChangePasswordPending(ctx, target.Email, reset.Temporary, "another-test-password", "ua", "ip")
			if err != nil || changed.Restricted || changed.AccessToken == "" {
				t.Fatalf("rotation: %v, restricted %v", err, changed.Restricted)
			}
			patUsable(t, b, key, !armed)
			fresh, err := a.authStore().GetUser(ctx, id.UserID)
			if err != nil || fresh.Provenance.Marked != armed || row.StandsFor(fresh) == armed {
				t.Fatal("wrong reset boundary")
			}
		})
	}
}

func TestPATDisableAndRevoke_W3001(t *testing.T) {
	a, b, id := patPods(t, true)
	ctx := t.Context()
	for _, revoke := range []bool{false, true} {
		key, row := fixtureMint(t, a, id, "", true)
		if _, err := a.authSvc.RemovePAT(ctx, a.pats, id, row.UserID, row.ID, true); err != nil {
			t.Fatal(err)
		}
		if revoke {
			if _, err := b.authSvc.RemovePAT(ctx, b.pats, id, row.UserID, row.ID, false); err != nil {
				t.Fatal(err)
			}
			fixtureEnable(t, a, id, row, http.StatusConflict)
		}
		prior, err := b.pats.Get(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, disable := range []bool{!revoke, true} {
			if _, err := a.authSvc.RemovePAT(ctx, a.pats, id, row.UserID, row.ID, disable); err != nil && (!revoke || !disable || !errors.Is(err, pat.ErrRevoked)) {
				t.Fatal(err)
			}
			after, err := b.pats.Get(ctx, row.ID)
			if err != nil || !reflect.DeepEqual(prior, after) {
				t.Fatal("already ended personal credential rewritten")
			}
			patUsable(t, b, key, false)
		}
	}
}
