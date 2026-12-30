package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// TestAuthErrorSlice6Codes: every refusal the provider trust adds (ADR-191
// §4, §6) answers its status and its published code, bare and wrapped, on
// each path that can reach it.
func TestAuthErrorSlice6Codes(t *testing.T) {
	s := newOrgTestServer(t)
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"ResetPathRequired", auth.ErrResetPathRequired, http.StatusForbidden, "admin_reset_required"},
		{"LinkProofRequired", auth.ErrLinkProofRequired, http.StatusForbidden, "link_proof_required"},
		{"IdPTrustNotArmed", auth.ErrIdPTrustNotArmed, http.StatusForbidden, "idp_trust_not_armed"},
		{"ProviderChanged", auth.ErrProviderChanged, http.StatusConflict, "provider_changed"},
		{"ProviderRebound", auth.ErrProviderRebound, http.StatusConflict, "provider_rebound"},
		{"FlagRefusedProvider", auth.ErrFlagRefusedProvider, http.StatusBadRequest, "flag_refused_provider"},
		{"FlagNeedsDiscovery", auth.ErrFlagNeedsDiscovery, http.StatusBadRequest, "flag_needs_discovery"},
		{"FlagNeedsJWKS", auth.ErrFlagNeedsJWKS, http.StatusBadRequest, "flag_needs_jwks"},
		{"FlagNeedsHTTPS", auth.ErrFlagNeedsHTTPS, http.StatusBadRequest, "flag_needs_https"},
		{"InvalidIssuerFamily", auth.ErrInvalidIssuerFamily, http.StatusBadRequest, "invalid_issuer_family"},
		{"ReopenRefusedProvider", mfa.ErrReopenRefusedProvider, http.StatusBadRequest, "reopen_refused_provider"},
	} {
		for form, err := range map[string]error{"Bare": tc.err, "Wrapped": fmt.Errorf("auth: act: %w", tc.err), "WithItsCause": fmt.Errorf("%w: %w", tc.err, errors.New("its cause"))} {
			for path, answer := range map[string]func(http.ResponseWriter, *http.Request, error){
				"AuthError": s.authError, "FactorFailure": s.factorFailure,
			} {
				t.Run(tc.name+"/"+path+"/"+form, func(t *testing.T) {
					w := httptest.NewRecorder()
					answer(w, httptest.NewRequest("POST", "/api/me/mfa/totp/begin", nil), err)
					var body struct {
						Code  string `json:"error_code"`
						Error string `json:"error"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body.Code != tc.code || !strings.Contains(body.Error, tc.err.Error()) {
						t.Fatalf("answered %d %s, want %d %s", w.Code, w.Body.String(), tc.status, tc.code)
					}
				})
			}
		}
	}
	t.Run("ReopenRefusedByThePolicy", func(t *testing.T) {
		// The policy write wraps it in its own refusal.
		w := httptest.NewRecorder()
		s.authError(w, httptest.NewRequest("PUT", "/api/admin/mfa/policy", nil), fmt.Errorf("%w: %w", auth.ErrPolicyInvalid, mfa.ErrReopenRefusedProvider))
		if !strings.Contains(w.Body.String(), "reopen_refused_provider") {
			t.Fatalf("answered %s", w.Body.String())
		}
	})
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"ResetPathRequired", auth.ErrResetPathRequired, "admin_reset_required"},
		{"LinkProofRequired", auth.ErrLinkProofRequired, "link_proof_required"},
	} {
		t.Run("LinkCallback/"+tc.name, func(t *testing.T) {
			for _, err := range []error{tc.err, fmt.Errorf("auth: link: %w", tc.err)} {
				if got := linkErrorCode(err); got != tc.code {
					t.Fatalf("the link callback's banner code is %q, want %q", got, tc.code)
				}
			}
		})
	}
}
