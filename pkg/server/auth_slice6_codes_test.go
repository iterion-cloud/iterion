package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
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
	} {
		for form, err := range map[string]error{"Bare": tc.err, "Wrapped": fmt.Errorf("auth: act: %w", tc.err)} {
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
					if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body.Code != tc.code || body.Error != tc.err.Error() {
						t.Fatalf("answered %d %s, want %d %s", w.Code, w.Body.String(), tc.status, tc.code)
					}
				})
			}
		}
	}
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"ResetPathRequired", auth.ErrResetPathRequired, "admin_reset_required"},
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
