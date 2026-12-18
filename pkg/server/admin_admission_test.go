package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

func adminActTarget(t *testing.T, s *Server, admin auth.Identity) (context.Context, identity.User) {
	t.Helper()
	login, err := s.authSvc.Register(t.Context(), "pending@example.test", fixturePassword, "Target", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := auth.WithActID(auth.WithIdentity(t.Context(), admin), "")
	if err != nil {
		t.Fatal(err)
	}
	return ctx, login.User
}

func TestAdminHandlersKeepTheAdmittedTarget(t *testing.T) {
	for _, tc := range []struct {
		name, method, suffix, body string
		handle                     func(*Server, http.ResponseWriter, *http.Request)
	}{
		{"status", http.MethodPatch, "", `{"status":"active"}`, (*Server).handleAdminUpdateUser},
		{"reset", http.MethodPost, "/reset-password", "", (*Server).handleAdminResetUserPassword},
		{"revoke", http.MethodPost, "/sessions/revoke-all", "", (*Server).handleAdminEndSessions},
		{"erase", http.MethodPost, "/erase", "", (*Server).handleAdminEraseUser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, admin, _ := platformReplicas(t)
			ctx, target := adminActTarget(t, b, admin)
			req := httptest.NewRequestWithContext(ctx, tc.method, "/api/admin/users/"+target.ID+tc.suffix, strings.NewReader(tc.body))
			req.Pattern = tc.method + " /api/admin/users/{id}" + tc.suffix
			req.SetPathValue("id", target.ID)
			w := httptest.NewRecorder()
			admitted, ok := a.targetAdmission(w, req, admin)
			if !ok || admitted == req {
				t.Fatal("the route did not capture the target")
			}
			// A second pod changes the target between the route's admission
			// and the handler's own read of the same account.
			pending := identity.UserStatusPendingPasswordChange
			before, _, err := b.authSvc.ChangeAccount(t.Context(), admin, target, identity.UserPatch{Status: &pending})
			if err != nil || before.Status != pending {
				t.Fatalf("interleaved update failed: %v", err)
			}
			tc.handle(a, w, admitted)
			after, err := b.authStore().GetUser(ctx, target.ID)
			if err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusConflict || after.Status != before.Status || after.CredentialVersion != before.CredentialVersion || after.StandingStamp != before.StandingStamp || after.TokenRevocationFloor != before.TokenRevocationFloor {
				t.Fatalf("expected a conflict with no further write, status = %d", w.Code)
			}
		})
	}
}

func TestAdminEraseActMismatchWritesOneError(t *testing.T) {
	a, b, admin, _ := platformReplicas(t)
	ctx, target := adminActTarget(t, b, admin)
	if _, err := a.platformMutation(ctx, "test.stage", nil, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/admin/users/"+target.ID+"/erase", nil)
	req.SetPathValue("id", target.ID)
	w := httptest.NewRecorder()
	a.handleAdminEraseUser(w, req)
	if w.Code != http.StatusUnprocessableEntity || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("expected one JSON error with status 422, status = %d", w.Code)
	}
	live, err := b.authStore().GetUser(ctx, target.ID)
	if err != nil || live.Status != target.Status {
		t.Fatal("a mismatched act changed the target")
	}
}

// A prior revocation is visible on the primary alone. No write is needed.
type primaryOnlyRevocation struct{ auth.PATRemover }

func (primaryOnlyRevocation) AccessEnded(_ context.Context, _, _ string, _, majority bool) (bool, error) {
	return !majority, nil
}

func TestAuthErrorReportsRemovalConfirmedOnlyOnPrimary(t *testing.T) {
	s, _, admin, _ := platformReplicas(t)
	ctx, err := auth.WithActID(auth.WithIdentity(t.Context(), admin), "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.authSvc.RemovePAT(ctx, primaryOnlyRevocation{}, admin, admin.UserID, "retired", false)
	if !auth.RemovalApplied(err) {
		t.Fatalf("missing primary confirmation: %v", err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	s.authError(w, req, err)
	var out struct {
		Applied bool
		Durable *bool
		ActID   string `json:"act_id"`
	}
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &out) != nil || !out.Applied || out.Durable == nil || *out.Durable || out.ActID != auth.ActID(ctx) {
		t.Fatalf("expected an applied, non-durable receipt, status = %d", w.Code)
	}
}

func TestAdminErasureClearsProofsOnRetainedPATs(t *testing.T) {
	a, b, admin, _ := platformReplicas(t)
	ctx, target := adminActTarget(t, b, admin)
	holdings := &Server{authSvc: a.authSvc, pats: pat.NewMemoryStore()}
	proof := mfa.LegacyAssurance(mfa.Anchors{"holder"})
	for _, id := range []string{"active", "retired"} {
		row := pat.Token{ID: id, UserID: target.ID, Assurance: &proof, ProofStamp: &identity.ProvenanceStamp{}}
		if id == "retired" {
			row.RevokedAt = &target.CreatedAt
		}
		if err := holdings.pats.Create(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	var out adminEraseUserResponse
	res, err := a.authSvc.EraseUser(ctx, target.ID, auth.EraseOptions{
		BeforeAnonymize: func(ctx context.Context, u identity.User) error {
			return holdings.eraseAccountHoldings(ctx, u, &out)
		},
	})
	if err != nil || !identity.IsErasedEmail(res.User.Email) || out.PersonalAccessTokensRevoked != 1 {
		t.Fatalf("expected anonymization and one new revocation, revoked=%d err=%v", out.PersonalAccessTokensRevoked, err)
	}
	for _, id := range []string{"active", "retired"} {
		row, err := holdings.pats.Get(ctx, id)
		if err != nil || row.RevokedAt == nil || row.Assurance != nil || row.ProofStamp != nil {
			t.Errorf("%s: expected a retained, revoked row without personal proofs", id)
		}
	}
}
