package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
)

// idpTrustClaims is stepUpClaims with mfa-idp-trust-armed claimed after it.
func idpTrustClaims(at time.Time) resetFixture {
	f := stepUpClaims(at.Add(-time.Hour))
	f.entries = append(f.entries, migrate.Entry{StepID: epoch.IdPTrustStepID, State: migrate.StateApplying,
		Apply:   &migrate.ApplyRecord{Capabilities: []string{epoch.IdPTrustCapability}, ClaimAcknowledgedAt: at.Add(time.Second)},
		History: []migrate.Event{{Kind: migrate.EventApplyStart, At: at}}})
	return f
}

// TestIdPTrustArming: a server opens what mfa-idp-trust-armed arms once its own
// poll read the step's acknowledged claim, and serves nothing while it cannot
// tell (ADR-191 W01's allowance, §9).
func TestIdPTrustArming(t *testing.T) {
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	ledger, dormant := idpTrustClaims(at), splitLedger{committed: &migrate.Entry{}}
	svc, s, _, users, _ := remoteMFAService(t)
	const email, password = "operator@example.test", "synthetic fixture only"
	login, err := svc.Register(ctx, email, password, "Operator", "", "test", "ip")
	if err != nil {
		t.Fatal(err)
	}
	operator, err := users.GetUser(ctx, login.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	operator.Provenance.SetPlatformRole(yes, time.Now())
	if _, err := users.PatchUser(ctx, operator.ID, identity.UserPatch{IsSuperAdmin: &yes, Provenance: operator.Provenance}); err != nil {
		t.Fatal(err)
	}
	arms := stepUpObservers(svc)
	poll := func(i int, l sealingLedger) {
		t.Helper()
		if err := arms[i].poll(ctx, l, iterlog.Nop(), true); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		poll(i, ledger)
	}
	call := func(method, body string) (int, map[string]any) {
		t.Helper()
		session, err := svc.Login(ctx, email, password, "test", "ip")
		if err != nil {
			return http.StatusServiceUnavailable, nil
		}
		r := httptest.NewRequestWithContext(ctx, method, "/api/admin/mfa/policy", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+session.AccessToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		answer := map[string]any{}
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
			t.Fatalf("%s answered %d %s", method, w.Code, w.Body.String())
		}
		return w.Code, answer
	}
	allow := func() (int, map[string]any) {
		t.Helper()
		code, view := call(http.MethodGet, "")
		if code != http.StatusOK {
			return code, view
		}
		return call(http.MethodPut, fmt.Sprintf(`{"revision":%v,"policy":{"grace_seconds":0,"roles":{"super_admin":{"required":false}},"methods":["totp","recovery","email_otp"]}}`, view["revision"]))
	}
	if svc.MFAAvailable() {
		t.Fatal("a server serves before its first read of the step")
	}
	if code, _ := allow(); code != http.StatusServiceUnavailable {
		t.Fatalf("an unread step answered %d", code)
	}
	poll(3, dormant)
	if code, body := allow(); code != http.StatusForbidden || body["error_code"] != "email_otp_not_armed" {
		t.Fatalf("before the claim: %d %v", code, body)
	}
	unacknowledged := ledger.entries[3].Clone()
	unacknowledged.Apply.ClaimAcknowledgedAt = time.Time{}
	poll(3, splitLedger{local: &unacknowledged})
	if code, body := allow(); svc.IdPTrustArmed() || code != http.StatusForbidden || body["error_code"] != "email_otp_not_armed" {
		t.Fatalf("on a claim no majority holds: %d %v", code, body)
	}
	poll(3, ledger)
	if code, body := allow(); !svc.IdPTrustArmed() || code != http.StatusOK {
		t.Fatalf("after the claim: %d %v", code, body)
	}
}

// TestOfflineReadsIdPTrust: the offline tools read the step as a server does,
// refuse what they cannot place, and open nothing it arms.
func TestOfflineReadsIdPTrust(t *testing.T) {
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Millisecond)
	ledger := idpTrustClaims(at)
	armed, err := checkResetPolicy(ctx, ledger, ledger, false, nil)
	if err != nil || !armed.idpTrustClaim.Equal(at) {
		t.Fatalf("the claim reads %v, %v", armed.idpTrustClaim, err)
	}
	svc, _ := offlineEditor(t, armed, mfa.PolicySpec{})
	if !svc.IdPTrustArmed() {
		t.Fatal("the offline service reads the step unarmed")
	}
	before := stepUpClaims(at.Add(-time.Hour))
	dormant, err := checkResetPolicy(ctx, before, before, false, nil)
	if err != nil || !dormant.idpTrustClaim.IsZero() {
		t.Fatalf("an unclaimed step reads %v, %v", dormant.idpTrustClaim, err)
	}
	if svc, _ := offlineEditor(t, dormant, mfa.PolicySpec{}); svc.IdPTrustArmed() {
		t.Fatal("the offline service reads an unclaimed step armed")
	}
	if err := dormant.recheck(ctx, ledger, ledger, nil); err == nil {
		t.Fatal("a claim landing while recovery was prepared went unseen")
	}
	for name, edit := range map[string]func(*resetFixture){
		"WithoutStepUp": func(f *resetFixture) { f.entries = append(f.entries[:2:2], f.entries[3]) },
		"NoClaimTime": func(f *resetFixture) {
			f.entries = append(f.entries[:3:3], f.entries[3].Clone())
			f.entries[3].History = nil
		},
		"NewerBinary": func(f *resetFixture) {
			f.entries = append(f.entries[:3:3], f.entries[3].Clone())
			f.entries[3].Apply.Capabilities = []string{"mfa-idp-trust-v2"}
		},
	} {
		f := idpTrustClaims(at)
		edit(&f)
		if _, err := checkResetPolicy(ctx, f, f, false, nil); err == nil {
			t.Errorf("%s: the offline tools went on", name)
		}
	}
}
