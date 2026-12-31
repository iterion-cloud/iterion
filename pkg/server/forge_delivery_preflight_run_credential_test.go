package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// runCredentialPreflight is one delivery preflight asked WITHOUT a credential
// digest: the question is about the run's own credential, the per-run token
// the server sealed for the run the grant is bound to.
type runCredentialPreflight struct {
	s     *Server
	runID string
}

const runCredentialToken = "ghs_per_run_token"

// newRunCredentialPreflight builds a server whose GitHub App connection's run
// holds a per-run token record with the given provider-answered permissions
// (nil: no record at all).
func newRunCredentialPreflight(t *testing.T, kind connection.Kind, perms map[string]string) runCredentialPreflight {
	t.Helper()
	s, _ := newForgePublishTestServer(t)
	s.sealer, _ = secrets.NewAESGCMSealer(make([]byte, 32))
	s.genericSecrets = secrets.NewMemoryGenericSecretStore()
	ctx := store.WithTenant(t.Context(), "team1")
	conn, err := s.forgeConnections.Get(ctx, "team1", "conn1")
	if err != nil {
		t.Fatal(err)
	}
	conn.Kind, conn.Status = kind, forge.StatusActive
	if err := s.forgeConnections.Update(ctx, conn); err != nil {
		t.Fatal(err)
	}
	registerPublishToken(t, s, "grant", ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "o/r"})
	runID := "run-grant"
	if perms != nil {
		sealed, err := secrets.SealGenericSecret(s.sealer, "per-run", []byte(runCredentialToken))
		if err != nil {
			t.Fatal(err)
		}
		rec := secrets.GenericSecret{
			ID: "per-run", TenantID: "team1", ScopeTeamID: secrets.RunCloneScopeTeam, Name: secrets.RunCloneTokenSecretName,
			SealedSecret:    sealed,
			ForgeTokenProof: secrets.NewTokenPermissionProof(runCredentialToken, perms, time.Now().Add(time.Hour)),
			RunClone:        &secrets.RunCloneToken{RunID: runID, ConnectionID: "conn1", Repository: "r", Permissions: perms, MintedAt: time.Now()},
		}
		if err := s.genericSecrets.Create(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	return runCredentialPreflight{s: s, runID: runID}
}

func (p runCredentialPreflight) ask(t *testing.T, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/forge/delivery-preflight", bytes.NewReader(raw))
	r.Header.Set("X-Iterion-Run", "grant")
	w := httptest.NewRecorder()
	p.s.handleForgeDeliveryPreflight(w, r)
	if strings.Contains(w.Body.String(), runCredentialToken) {
		t.Fatalf("the preflight answer carries the run's token: %s", w.Body)
	}
	return w
}

func verdictOf(t *testing.T, w *httptest.ResponseRecorder) forgeDeliveryVerdict {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, want a 200 verdict: %s", w.Code, w.Body)
	}
	var v forgeDeliveryVerdict
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("verdict: %v (%s)", err, w.Body)
	}
	return v
}

// A question naming no credential is answered on the run's own per-run
// token: its provider-answered permission map decides.
func TestForgeDeliveryPreflightAnswersOnTheRunsOwnCredential(t *testing.T) {
	p := newRunCredentialPreflight(t, forge.KindGitHubApp, map[string]string{"contents": "write", "workflows": "write", "metadata": "read"})
	v := verdictOf(t, p.ask(t, map[string]string{"pr_url": "https://github.com/o/r/pull/42"}))
	if !v.OK || v.Code != "" {
		t.Fatalf("verdict %+v, want the allow answered on the run's own token", v)
	}
}

// The per-run token the server mints holds contents and metadata only, so a
// delivery touching .github/workflows/ is answered typed: not pushable.
func TestForgeDeliveryPreflightRefusesTypedARunTokenWithoutWorkflows(t *testing.T) {
	p := newRunCredentialPreflight(t, forge.KindGitHubApp, map[string]string{"contents": "write", "metadata": "read"})
	v := verdictOf(t, p.ask(t, map[string]string{"pr_url": "https://github.com/o/r/pull/42"}))
	if v.OK || v.Code != "FORGE_PERMISSION_DENIED" || !strings.Contains(v.Reason, "workflows") {
		t.Fatalf("verdict %+v, want FORGE_PERMISSION_DENIED naming workflows", v)
	}
}

// A run the grant is not bound to is refused with a status, before any
// credential is read: its question is about nobody's credential.
func TestForgeDeliveryPreflightRefusesARunNotBoundToTheGrant(t *testing.T) {
	p := newRunCredentialPreflight(t, forge.KindGitHubApp, map[string]string{"contents": "write", "workflows": "write"})
	other := bindTestGrantRun(t, p.s, "other")
	w := p.ask(t, map[string]string{"pr_url": "https://github.com/o/r/pull/42", "run_id": other})
	if w.Code < 400 {
		t.Fatalf("a run not bound to the grant was answered %d: %s", w.Code, w.Body)
	}
}

// No per-run token recorded for the run: nothing is known about the
// credential, so the answer is a status, never a verdict.
func TestForgeDeliveryPreflightAnswersNoVerdictWithoutARunToken(t *testing.T) {
	p := newRunCredentialPreflight(t, forge.KindGitHubApp, nil)
	w := p.ask(t, map[string]string{"pr_url": "https://github.com/o/r/pull/42"})
	if w.Code < 400 {
		t.Fatalf("a run with no per-run token was answered %d: %s", w.Code, w.Body)
	}
}

// A run whose credential is not a GitHub App installation token is outside
// the restriction the preflight proves: the delivery proceeds and the push
// reports its own refusal.
func TestForgeDeliveryPreflightLetsANonAppRunCredentialDeliver(t *testing.T) {
	p := newRunCredentialPreflight(t, forge.KindPAT, nil)
	v := verdictOf(t, p.ask(t, map[string]string{"pr_url": "https://github.com/o/r/pull/42"}))
	if !v.OK {
		t.Fatalf("verdict %+v, want the restriction answered as not applying", v)
	}
}
