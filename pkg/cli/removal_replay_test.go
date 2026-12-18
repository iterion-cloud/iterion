package cli_test

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/cli"
)

func TestSessionRemovalReplay(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		want         error
	}{
		{"acknowledged", "other", nil}, {"primary only", "other", cli.ErrRemovalNotDurable},
		{"restricted", "other", cli.ErrRestricted}, {"uncertain", "other", cli.ErrNotDurable},
		{"lost receipt", "other", cli.ErrNotDurable}, {"different receipt", "other", cli.ErrNotDurable}, {"invalid", "../other", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			var verified atomic.Bool
			var key atomic.Value
			c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "invalid" {
					t.Error("invalid target reached the server")
					return
				}
				switch r.URL.Path {
				case "/api/auth/login":
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, challengeBody)
				case "/api/auth/mfa/verify":
					verified.Store(true)
					fmt.Fprintf(w, `{"access_token":"synthetic","restricted":%t}`, tc.name == "restricted")
				case "/api/admin/users/other/sessions/revoke-all":
					if !verified.Load() || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer synthetic" {
						t.Error("expected a fresh session")
					}
					act := r.Header.Get("Idempotency-Key")
					if attempts.Add(1) == 1 {
						key.Store(act)
					} else if act != key.Load() {
						t.Error("retry changed the operation")
					}
					switch tc.name {
					case "primary only":
						fmt.Fprint(w, `{"applied":true,"durable":false}`)
					case "different receipt":
						other := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
						if act == other {
							other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
						}
						fmt.Fprintf(w, `{"done":true,"act_id":%q}`, other)
					case "lost receipt":
						fmt.Fprint(w, `{"done":true}`)
					case "uncertain":
						w.WriteHeader(503)
						fmt.Fprint(w, `{"error_code":"credential_not_durable"}`)
					default:
						fmt.Fprintf(w, `{"done":true,"act_id":%q}`, act)
					}
				default:
					t.Error("unexpected route")
				}
			})
			c.SetMFAResponder(func([]cli.MFAFactor) (int, string, error) { return 0, "example", nil })
			id, err := c.ReplaySessionRemoval(t.Context(), "operator@example.test", "test", tc.target)
			if tc.name == "invalid" {
				if err == nil || id != "" {
					t.Error("invalid target accepted")
				}
				return
			}
			if !errors.Is(err, tc.want) || !verified.Load() {
				t.Errorf("unexpected replay outcome (verified=%t, error=%v)", verified.Load(), err)
			}
			want := int32(1)
			if tc.name == "restricted" {
				want = 0
			}
			if tc.name == "uncertain" {
				want = 2
			}
			if attempts.Load() != want {
				t.Errorf("sent %d removals, want %d", attempts.Load(), want)
			}
			if (tc.want == nil && id != key.Load()) || (tc.want != nil && id != "") {
				t.Error("incorrect acknowledgement")
			}
		})
	}
}
