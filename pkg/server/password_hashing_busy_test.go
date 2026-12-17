package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// testPasswordHasher is the hasher the route tests seed and check stored
// hashes with: no sealer and the default cost, what the services these
// tests build (no PasswordSealer, no PasswordHash) write and read.
func testPasswordHasher() (*auth.PasswordHasher, error) {
	return auth.NewPasswordHasher(auth.PasswordHasherOptions{})
}

// testHashPassword returns a stored hash of pw for those services.
func testHashPassword(pw string) (string, error) {
	h, err := testPasswordHasher()
	if err != nil {
		return "", err
	}
	return h.Hash(context.Background(), "", pw)
}

// testVerifyPassword reports whether stored is a hash of pw.
func testVerifyPassword(pw, stored string) (bool, error) {
	h, err := testPasswordHasher()
	if err != nil {
		return false, err
	}
	ok, _, err := h.Verify(context.Background(), "", pw, stored)
	return ok, err
}

// TestHandleLogin_PasswordHashingBusyIs503WithRetryAfter: a sign-in whose
// password could not be hashed in time (auth.ErrPasswordHashingBusy, the
// hashing memory budget full) is no refusal of the credential: 503
// password_hashing_busy with a Retry-After, no session, and the audit row
// says why.
func TestHandleLogin_PasswordHashingBusyIs503WithRetryAfter(t *testing.T) {
	t.Parallel()
	f := newAuthRouteFixture(t)
	f.ids.mu.Lock()
	f.ids.err = fmt.Errorf("verify the password of %s: %w", fixtureEmail, auth.ErrPasswordHashingBusy)
	f.ids.mu.Unlock()
	f.ids.fail("GetUserByEmail", 1)
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":%q}`, fixtureEmail, fixturePassword)))
	w := httptest.NewRecorder()
	f.s.handleLogin(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d (%s), want 503", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got == "" {
		t.Fatal("a busy answer carries no Retry-After")
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", w.Body.String(), err)
	}
	if body["error_code"] != "password_hashing_busy" {
		t.Fatalf("body = %v, want error_code password_hashing_busy", body)
	}
	assertNoSetCookie(t, w, "a busy sign-in")
	if got := loginFailureReason(fmt.Errorf("x: %w", auth.ErrPasswordHashingBusy)); got != "hashing_busy" {
		t.Fatalf("audit reason = %q, want hashing_busy", got)
	}
}

// A wrong password answered busy (its comparison failed, the rest of the
// work met a busy budget) is audited as the wrong guess it is,
// bad_password, with hashing_busy as the detail of the answer it got; a
// busy answer with no verdict stays hashing_busy with no detail.
func TestAuditLogin_AWrongPasswordAnsweredBusyIsABadPassword(t *testing.T) {
	busy := fmt.Errorf("auth: password proof failed: %w", auth.ErrPasswordHashingBusy)
	wrong := auth.RefusedForTest(busy, auth.ReasonBadPassword)
	if got := loginFailureReason(wrong); got != "bad_password" {
		t.Fatalf("reason = %q, want bad_password", got)
	}
	if got := loginFailureDetail(wrong); got != "hashing_busy" {
		t.Fatalf("detail = %q, want hashing_busy", got)
	}
	if got, detail := loginFailureReason(busy), loginFailureDetail(busy); got != "hashing_busy" || detail != "" {
		t.Fatalf("a busy answer with no verdict: reason %q, detail %q", got, detail)
	}
}

// The login limiter's per-address tier keys the address as the account
// store does: case and surrounding white space give no fresh bucket.
func TestLoginEmailLimitKeyIsTheAccountsAddress(t *testing.T) {
	key := func(email string) string {
		r := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"x"}`, email)))
		return loginEmailLimitKey(r)
	}
	want := key("alice@example.org")
	for _, variant := range []string{"Alice@Example.org", "  alice@example.org", "alice@example.org\t", " ALICE@EXAMPLE.ORG "} {
		if got := key(variant); got != want {
			t.Errorf("key(%q) = %q, want %q (the same account, the same bucket)", variant, got, want)
		}
	}
	if got := key("   "); got != "" {
		t.Errorf("a blank address keys %q, want the IP-only fallback", got)
	}
	// The field name as the handler decodes it: case-insensitive, the last
	// duplicate winning — a decoy under the exact key does not hide the
	// address the handler acts on.
	raw := func(body string) string {
		return loginEmailLimitKey(httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body)))
	}
	for _, body := range []string{
		`{"Email":"alice@example.org","password":"x"}`,
		`{"EMAIL":"alice@example.org","password":"x"}`,
		`{"eMail":"alice@example.org","password":"x"}`,
		`{"email":"decoy@example.org","EMAIL":"alice@example.org","password":"x"}`,
		`{"email":"decoy@example.org","email":"alice@example.org","password":"x"}`,
	} {
		if got := raw(body); got != want {
			t.Errorf("key(%s) = %q, want %q (the address the handler acts on)", body, got, want)
		}
		var decoded loginReq
		if err := json.Unmarshal([]byte(body), &decoded); err != nil || identity.NormalizeEmail(decoded.Email) != "alice@example.org" {
			t.Fatalf("the handler decodes %s as %q (%v): the fixture is not the handler's reading", body, decoded.Email, err)
		}
	}
}

// The address change's password proof is audited whenever the error names
// a refusal: a wrong password answered busy leaves a row too.
func TestEmailChangeProofRefusalsAreAudited(t *testing.T) {
	busyWrong := auth.RefusedForTest(fmt.Errorf("auth: password proof failed: %w", auth.ErrPasswordHashingBusy), auth.ReasonBadPassword)
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"a wrong password":                {auth.RefusedForTest(auth.ErrInvalidCredentials, auth.ReasonBadPassword), true},
		"a wrong password answered busy":  {busyWrong, true},
		"a busy answer with no verdict":   {fmt.Errorf("x: %w", auth.ErrPasswordHashingBusy), false},
		"an address refusal, not a proof": {auth.ErrEmailUnchanged, false},
	} {
		if got := emailChangeProofRefused(tc.err); got != tc.want {
			t.Errorf("%s: audited %v, want %v", name, got, tc.want)
		}
	}
}
