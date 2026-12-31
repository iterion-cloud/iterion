package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

func TestPATFloorDisplayAndRegeneration(t *testing.T) {
	a, b, id := patPods(t, true)
	key, row := fixtureMint(t, a, id, "", true)
	display := func(owner auth.Identity, suspended bool) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(dispatchContext(t, owner), http.MethodGet, "/api/me/tokens", nil)
		a.handleListPATs(w, r)
		var body struct {
			Tokens []struct {
				ID         string     `json:"id"`
				ByFloor    bool       `json:"disabled_by_floor"`
				DisabledAt *time.Time `json:"disabled_at"`
				RevokedAt  *time.Time `json:"revoked_at"`
			} `json:"tokens"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Tokens) != 1 || body.Tokens[0].ID != row.ID {
			t.Fatalf("unexpected PAT list, status %d", w.Code)
		}
		got := body.Tokens[0]
		if got.ByFloor != suspended || got.DisabledAt != nil || got.RevokedAt != nil {
			t.Errorf("floor suspension %v, want %v with no explicit disable or revocation", got.ByFloor, suspended)
		}
	}
	refused := func(owner auth.Identity, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(dispatchContext(t, owner), http.MethodPost, "/api/me/tokens/"+row.ID+"/regenerate", nil)
		r.SetPathValue("token_id", row.ID)
		a.handleRegeneratePAT(w, r)
		var reply struct {
			Code string `json:"error_code"`
		}
		if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Code != want {
			t.Errorf("regeneration status %d, want 409 with %s", w.Code, want)
		}
	}
	patUsable(t, b, key, true)
	display(id, false)
	owner := activateAuthenticator(t, a, id)
	patUsable(t, b, key, false)
	display(owner, true)
	refused(owner, "pat_disabled")
	fixtureEnable(t, a, owner, row, http.StatusOK)
	patUsable(t, b, key, true)
	display(owner, false)
	if _, err := b.authSvc.RemovePAT(t.Context(), b.pats, owner, row.UserID, row.ID, false); err != nil {
		t.Fatal(err)
	}
	refused(owner, "pat_revoked")
}

func TestPasswordChangeSessionNamesGeneratedAct(t *testing.T) {
	a, _, _, _ := platformReplicas(t)
	login, err := a.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(changeMyPasswordReq{CurrentPassword: fixturePassword, NewPassword: "other synthetic fixture"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/me/password", bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+login.AccessToken)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.authMiddleware(a.mux).ServeHTTP(w, r)
	var reply struct {
		ID string `json:"act_id"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
		t.Fatalf("password change status %d", w.Code)
	}
	if reply.ID == "" || reply.ID != w.Header().Get("Idempotency-Key") {
		t.Error("session response did not name the generated act")
	}
}

// W1803. The second replica sees the administrator declaration after the
// account already exists. It arms records without a declared password.
func TestPATOnDeclaredAdministratorMark_W1803(t *testing.T) {
	rows := pat.NewMemoryStore()
	a, b, id, _ := platformReplicasWithDeclaration(t, fixtureEmail, rows)
	for _, s := range []*Server{a, b} {
		s.pats = rows
		s.wirePATState()
	}
	// A row from a pre-records binary carries no proof or proof stamp.
	old, hash, last, fp, err := pat.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := rows.Create(ctx, pat.Token{
		ID: "before-records", Name: "legacy", UserID: id.UserID, CreatedAt: time.Now().UTC(),
		TokenHash: hash, TokenLast4: last, Fingerprint: fp,
	}); err != nil {
		t.Fatal(err)
	}
	current, _ := fixtureMint(t, a, id, "", true)
	patUsable(t, b, old, true)
	patUsable(t, b, current, true)
	legacy, err := rows.Get(ctx, "before-records")
	if err != nil || legacy.Assurance == nil || len(legacy.Assurance.Proofs) != 1 || legacy.Assurance.Proofs[0].Method != mfa.KindStandIn {
		t.Fatal("missing legacy stand-in before records arm")
	}
	claim := time.Now().UTC()
	for _, s := range []*Server{b, a} {
		if err := s.authSvc.ArmRecords(ctx, claim, map[string]bool{id.UserID: true}); err != nil {
			t.Fatal(err)
		}
		u, err := s.authStore().GetUser(ctx, id.UserID)
		if err != nil || u.Provenance == nil || !u.Provenance.Marked || !u.Provenance.Password.Designated {
			t.Fatal("arming did not mark the administrator and designate the installed password")
		}
		// The mark changes the proof required of the PAT and leaves the row live.
		if _, err := s.verifyPAT(ctx, old); err != nil || !legacy.StandsFor(u) {
			t.Fatal("administrator marking invalidated the PAT row or moved its floor")
		}
		patUsable(t, s, old, false)
		patUsable(t, s, current, true)
	}
}

// W2004. The route has read the live account when its derivation gate
// dispatches. Put the second replica's mint on either side of the raise.
func TestPATSignOutEverywhere_W2004(t *testing.T) {
	for _, order := range []string{"before", "after"} {
		t.Run(order, func(t *testing.T) {
			a, b, admin := patPods(t, false)
			ctx := t.Context()
			claim := time.Now().UTC()
			for _, s := range []*Server{a, b} {
				if err := s.authSvc.ArmRecords(ctx, claim, map[string]bool{admin.UserID: true}); err != nil {
					t.Fatal(err)
				}
			}
			login, err := a.authSvc.Register(ctx, "member@example.test", fixturePassword, "Member", "", "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			member, err := a.signer.Verify(login.AccessToken)
			if err != nil || member.IsSuperAdmin || member.TeamID == "" {
				t.Fatal("expected a member's session")
			}
			owner := activateAuthenticator(t, a, member)
			mint := func(want bool) string {
				t.Helper()
				w := httptest.NewRecorder()
				r := httptest.NewRequestWithContext(dispatchContext(t, owner), http.MethodPost, "/api/me/tokens", nil)
				key, row, ok := b.mintPATRow(w, r, owner, pat.Token{Name: "member", TeamID: owner.TeamID, CreatedAt: time.Now().UTC()}, "", "")
				if ok != want || (key != "") != want || (!ok && w.Code != http.StatusUnauthorized) {
					t.Fatalf("mint status %d, accepted %v, want %v", w.Code, ok, want)
				}
				if ok {
					if row.TeamID != owner.TeamID || row.Assurance == nil || len(row.Assurance.Proofs) < 2 {
						t.Fatal("member proof or pin missing")
					}
					patUsable(t, a, key, true)
				}
				return key
			}
			first := mint(true)
			var second string
			gated := a.gateDerivation(auth.ChangeCredential, func(w http.ResponseWriter, r *http.Request) {
				if order == "before" {
					second = mint(true)
				}
				a.handleRevokeAllSessions(w, r)
			})
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(dispatchContext(t, owner), http.MethodPost, "/api/me/sessions/revoke-all", nil)
			gated.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent {
				t.Fatalf("sign out status %d", w.Code)
			}
			if order == "after" {
				mint(false)
			}
			for _, s := range []*Server{a, b} {
				patUsable(t, s, first, false)
				if order == "before" {
					patUsable(t, s, second, false)
				}
			}
		})
	}
}
