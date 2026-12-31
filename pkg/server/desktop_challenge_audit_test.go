package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth/desktopsso"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
)

type desktopChallengeAudit struct {
	audit.Store
	events chan audit.Event
}

func (r *desktopChallengeAudit) Insert(ctx context.Context, e audit.Event) error {
	r.events <- e
	return nil
}
func TestDesktopChallengeAudit(t *testing.T) {
	a, b, id, _ := platformReplicas(t)
	ctx := t.Context()
	e := oidc.ExternalUser{Provider: "testsso", Subject: "synthetic", Email: fixtureEmail}
	shared := desktopsso.NewMemoryStore(time.Minute)
	for _, pod := range []*Server{a, b} {
		pod.desktopTickets = shared
		if err := pod.authSvc.ArmRecords(ctx, time.Now(), map[string]bool{id.UserID: true}); err != nil {
			t.Fatal("arm fixture")
		}
	}
	seed, err := a.authSvc.BeginTOTP(ctx, id, mfa.TransportPQ)
	if err != nil {
		t.Fatal("begin enrollment")
	}
	enrolled, err := a.authSvc.FinishTOTP(ctx, id, seed.ID, seed.Ticket, mfatest.Code(t, seed.URI, time.Now()), mfa.TransportPQ, "ua", "ip")
	if err != nil || enrolled.Session == nil {
		t.Fatal("finish enrollment")
	}
	id, err = a.signer.Verify(enrolled.Session.AccessToken)
	if err != nil {
		t.Fatal("missing replacement")
	}
	_, err = a.authSvc.ConnectExternal(ctx, e, id.UserID, id.SessionLineage, id.SessionGeneration)
	if err != nil {
		t.Fatal("connect fixture")
	}
	d, err := a.authSvc.LoginWithExternalDesktop(ctx, e, "ua", "ip")
	if err != nil {
		t.Fatal("desktop proof")
	}
	d.Provider = e.Provider
	exchange, err := shared.Mint(ctx, d)
	if err != nil {
		t.Fatal("defer session")
	}
	capture := &desktopChallengeAudit{Store: audit.NewMemoryStore(), events: make(chan audit.Event, 16)}
	b.auditStore = capture
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(desktopExchangeReq{Ticket: exchange})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/auth/desktop/exchange", bytes.NewReader(body))
	b.handleDesktopExchange(rec, req)
	var response struct {
		ErrorCode string     `json:"error_code"`
		Prompt    mfa.Prompt `json:"challenge"`
	}
	if rec.Code != 403 || json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.ErrorCode != "mfa_required" || response.Prompt.Ticket == "" {
		t.Fatalf("expected prompt, http %d", rec.Code)
	}
	select {
	case event := <-capture.events:
		if event.TargetID != id.UserID || event.Action != "mfa.challenge_issued" {
			t.Errorf("valid ongoing desktop challenge audited as %s", event.Action)
		}
	case <-time.After(time.Second):
		t.Error("no desktop challenge audit")
	}
	result, err := a.authSvc.VerifySecondFactor(ctx, response.Prompt.Ticket, mfa.KindRecovery, "", enrolled.Codes[0], "ua", "ip")
	if err != nil || result.AccessToken == "" || result.User.ID != id.UserID {
		t.Fatal("no session after expected recovery answer")
	}

}
