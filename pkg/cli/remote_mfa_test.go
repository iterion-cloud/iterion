package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cli"
)

const challengeBody = `{"error_code":"mfa_required","challenge":{"ticket":"private-test-ticket","expires_at":"2099-01-01T00:00:00Z","methods":["totp","recovery"],"factors":[{"id":"one","kind":"totp"},{"id":"two","kind":"recovery"}]}}`

func mfaClient(t *testing.T, handler http.HandlerFunc) *cli.RemoteClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/server/info" {
			fmt.Fprint(w, "{}")
			return
		}
		if r.Method != "GET" && len(r.Header.Get("Idempotency-Key")) != 32 {
			t.Error("missing act id")
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return cli.NewRemoteClientFor(cli.RemoteConfig{BaseURL: srv.URL, Token: "old-pat"})
}

func TestRemoteMFAChallengeBeforePAT(t *testing.T) {
	for _, tc := range []struct {
		name   string
		choice int
		want   error
	}{
		{"no interactive prompt", -1, cli.ErrMFARequired}, {"TOTP", 0, nil}, {"explicit recovery", 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var verified, minted atomic.Bool
			c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/me/tokens" && r.Header.Get("Authorization") != "" {
					t.Error("credential presented to an anonymous route")
				}
				switch r.URL.Path {
				case "/api/auth/login":
					w.WriteHeader(403)
					fmt.Fprint(w, challengeBody)
				case "/api/auth/mfa/verify":
					var b map[string]string
					if json.NewDecoder(r.Body).Decode(&b) != nil || b["ticket"] != "private-test-ticket" || b["code"] != "example" || b["factor_id"] != []string{"one", "two"}[tc.choice] || b["method"] != []string{"totp", "recovery"}[tc.choice] {
						t.Error("wrong challenge answer")
					}
					verified.Store(true)
					fmt.Fprint(w, `{"access_token":"fresh"}`)
				case "/api/me/tokens":
					if !verified.Load() || r.Header.Get("Authorization") != "Bearer fresh" {
						t.Error("mint before verification")
					}
					minted.Store(true)
					fmt.Fprint(w, `{"token":"new-pat"}`)
				default:
					t.Error("unexpected request")
				}
			})
			if tc.choice >= 0 {
				c.SetMFAResponder(func(f []cli.MFAFactor) (int, string, error) {
					if len(f) != 2 || f[1].Kind != "recovery" {
						t.Fatal("missing recovery choice")
					}
					f[1].ID = "other" // prompting must not mutate the actual choice
					return tc.choice, "example", nil
				})
			}
			pat, _, err := c.LoginWithPassword(t.Context(), "user@example.test", "example", "test", "")
			if !errors.Is(err, tc.want) || minted.Load() != (err == nil) || verified.Load() != (err == nil) || (err == nil && pat != "new-pat") {
				t.Error("challenge result incorrect")
			}
			if err != nil && strings.Contains(err.Error(), "private-test-ticket") {
				t.Error("ticket in diagnostic")
			}
		})
	}
}

func TestRemoteMFARestrictedEnrollment(t *testing.T) {
	c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/login" && r.Header.Get("Authorization") != "Bearer restricted" {
			t.Error("wrong session for enrolment")
		}
		switch r.URL.Path {
		case "/api/auth/login":
			fmt.Fprint(w, `{"restricted":true,"access_token":"restricted"}`)
		case "/api/me/mfa/totp/begin":
			fmt.Fprint(w, `{"id":"enroll","ticket":"pending","uri":"otpauth://totp/test"}`)
		case "/api/me/mfa/totp/finish":
			var b map[string]string
			if json.NewDecoder(r.Body).Decode(&b) != nil || b["id"] != "enroll" || b["ticket"] != "pending" || b["code"] != "example" {
				t.Error("missing enrollment confirmation")
			}
			fmt.Fprint(w, `{"codes":["sample"]}`)
		default:
			t.Error("restricted session used for another purpose")
		}
	})
	if _, _, err := c.LoginWithPassword(t.Context(), "u", "p", "cli", ""); !errors.Is(err, cli.ErrRestricted) {
		t.Error("restricted session could mint")
	}
	codes, err := c.EnrollTOTP(t.Context(), "u", "p", func(uri string) (string, error) {
		if uri != "otpauth://totp/test" {
			t.Error("URI missing from confirmation prompt")
		}
		return "example", nil
	})
	if err != nil || len(codes) != 1 {
		t.Error("enrollment failed")
	}
}

func TestRemoteMFAActRetry(t *testing.T) {
	for _, tc := range []struct {
		status   int
		answer   string
		want     error
		attempts int
	}{
		{503, `{"error_code":"credential_not_durable"}`, cli.ErrNotDurable, 2},
		{422, `{"error_code":"idempotency_key_mismatch"}`, cli.ErrActMismatch, 1},
		{403, `{"error_code":"step_up_required"}`, cli.ErrStepUp, 1},
		{200, `{"durable":false,"codes":["private"]}`, cli.ErrRemovalNotDurable, 1},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var count atomic.Int32
			var first atomic.Value
			c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
				id := r.Header.Get("Idempotency-Key")
				if count.Add(1) == 1 {
					first.Store(id)
				} else if first.Load() != id {
					t.Error("retry changed act id")
				}
				data, _ := io.ReadAll(r.Body)
				if string(data) != "{}" {
					t.Error("retry changed body")
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.answer)
			})
			_, body, err := c.API(context.Background(), "POST", "/api/me/sessions/revoke-all", []byte("{}"))
			if !errors.Is(err, tc.want) || len(body) > 0 || int(count.Load()) != tc.attempts {
				t.Error("wrong retry/error semantics")
			}
		})
	}
}

func TestRemoteMFAChangePasswordReauth(t *testing.T) {
	var prompts, changes atomic.Int32
	var act atomic.Value
	c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/me":
			fmt.Fprint(w, `{"user":{"email":"u@example.test"}}`)
		case "/api/auth/login":
			w.WriteHeader(403)
			fmt.Fprint(w, challengeBody)
		case "/api/auth/mfa/verify":
			fmt.Fprint(w, `{"access_token":"signed-in"}`)
		case "/api/me/password":
			if r.Header.Get("Authorization") != "Bearer signed-in" {
				t.Error("password change under PAT")
			}
			if changes.Add(1) == 1 {
				act.Store(r.Header.Get("Idempotency-Key"))
				w.WriteHeader(503)
				fmt.Fprint(w, `{"error_code":"password_hashing_busy"}`)
			} else {
				if act.Load() != r.Header.Get("Idempotency-Key") {
					t.Error("changed act id during retry")
				}
				fmt.Fprint(w, `{"done":true}`)
			}
		default:
			t.Error("unexpected request")
		}
	})
	c.SetMFAResponder(func([]cli.MFAFactor) (int, string, error) { prompts.Add(1); return 0, "000000", nil })
	if err := c.ChangePassword(t.Context(), "old", "new"); err != nil || changes.Load() != 2 || prompts.Load() != 1 {
		t.Error("password change did not complete under verified session")
	}
}
func TestRemoteMFAEndedLineageResumesExactPasswordChange(t *testing.T) {
	var count, logins atomic.Int32
	var firstID, firstBody atomic.Value
	c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/me":
			fmt.Fprint(w, `{"user":{"email":"user@example.test"}}`)
		case "/api/auth/login":
			if logins.Add(1) == 1 {
				fmt.Fprint(w, `{"access_token":"original"}`)
			} else {
				if firstID.Load() == r.Header.Get("Idempotency-Key") {
					t.Error("original act used for sign-in")
				}
				fmt.Fprint(w, `{"access_token":"replacement"}`)
			}
		case "/api/me/password":
			value, _ := io.ReadAll(r.Body)
			id := r.Header.Get("Idempotency-Key")
			switch count.Add(1) {
			case 1:
				firstID.Store(id)
				firstBody.Store(string(value))
				w.WriteHeader(503)
				fmt.Fprint(w, `{"error_code":"credential_not_durable"}`)
			case 2:
				w.WriteHeader(401)
			case 3:
				if id != firstID.Load() || string(value) != firstBody.Load() || r.Header.Get("Authorization") != "Bearer replacement" {
					t.Error("resumed different act")
				}
				fmt.Fprint(w, `{"done":true}`)
			default:
				t.Error("unbounded retry")
			}
		default:
			t.Error("unexpected request")
		}
	})
	c.SetReauthentication(func() (string, error) { return "fresh", nil })
	if err := c.ChangePassword(t.Context(), "prior", "replacement"); err != nil || count.Load() != 3 || logins.Load() != 2 {
		t.Error("fresh sign-in did not resume the act")
	}
}

func TestRemoteMFATransportWarnings(t *testing.T) {
	var printed strings.Builder
	c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login":
			fmt.Fprint(w, `{"access_token":"synthetic"}`)
		case "/api/me/mfa/totp/begin":
			fmt.Fprint(w, `{"id":"fixture","ticket":"synthetic","uri":"otpauth://totp/test","transport_warning":"synthetic"}`)
		case "/api/me/mfa/totp/finish", "/api/me/mfa/recovery":
			fmt.Fprint(w, `{"codes":["sample"],"transport_warning":"synthetic"}`)
		default:
			t.Error("unexpected request")
		}
	})
	c.SetMFAWarnings(&cli.Printer{W: &printed, Format: cli.OutputHuman})
	check := func(n int) {
		t.Helper()
		s := printed.String()
		if strings.Count(s, "classical TLS") != n || strings.Contains(s, "synthetic") || strings.Contains(s, "sample") {
			t.Errorf("expected %d fixed delivery warnings", n)
		}
	}
	_, err := c.EnrollTOTP(t.Context(), "u", "p", func(string) (string, error) { check(1); return "example", nil })
	if err != nil {
		t.Fatal("enrollment failed")
	}
	check(2)
	_, err = c.RegenerateRecoveryCodes(t.Context(), "u", "p")
	if err != nil {
		t.Fatal("regeneration failed")
	}
	check(3)
}

func TestRemoteMFALinkBeforePAT(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var next atomic.Value
	var exchanged atomic.Bool
	c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/me/tokens" && r.Header.Get("Authorization") != "" {
			t.Error("credential presented to an anonymous route")
		}
		switch r.URL.Path {
		case "/api/auth/login":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error_code":"mfa_required","challenge":{"ticket":"fictional","expires_at":"2099-01-01T00:00:00Z","methods":["link"],"factors":[{"id":"linked","kind":"link"}]}}`)
		case "/api/auth/mfa/verify":
			target := r.URL.Query().Get("next")
			if !strings.HasPrefix(target, "http://127.0.0.1:") {
				t.Error("missing loopback")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			next.Store(target)
			fmt.Fprint(w, `{"authorize_url":"https://idp.example/authorize"}`)
		case "/api/auth/desktop/exchange":
			var answer map[string]string
			if json.NewDecoder(r.Body).Decode(&answer) != nil || answer["ticket"] != "single-use" || exchanged.Swap(true) {
				t.Error("incorrect exchange")
			}
			fmt.Fprint(w, `{"access_token":"synthetic"}`)
		case "/api/me/tokens":
			if !exchanged.Load() || r.Header.Get("Authorization") != "Bearer synthetic" {
				t.Error("mint before confirmation")
			}
			fmt.Fprint(w, `{"token":"new-fixture"}`)
		default:
			t.Error("unexpected request")
		}
	})
	c.SetMFAResponder(func(f []cli.MFAFactor) (int, string, error) {
		if len(f) != 1 || f[0].Kind != "link" {
			t.Fatal("wrong choice")
		}
		return 0, "", nil
	})
	if _, _, err := c.LoginWithPassword(ctx, "user", "pass", "fixture", ""); !errors.Is(err, cli.ErrMFARequired) || exchanged.Load() {
		t.Fatal("missing browser opener did not stop verification")
	}
	c.SetMFALinkOpener(func(link string) error {
		if link != "https://idp.example/authorize" || next.Load() == nil {
			t.Fatal("missing authorize URL")
		}
		callback, err := http.NewRequestWithContext(ctx, http.MethodGet, next.Load().(string)+"?ticket=single-use", nil)
		if err != nil {
			t.Fatal("invalid local callback")
		}
		response, err := http.DefaultClient.Do(callback)
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Error("callback failed")
		}
		return nil
	})
	minted, _, err := c.LoginWithPassword(ctx, "user", "pass", "fixture", "")
	if err != nil || minted != "new-fixture" || !exchanged.Load() {
		t.Fatal("no credentials after native proof")
	}
}

// An enrolment refused at the account's cap of second factors and SSO links
// says so, at its begin and at its finish: signing in again does not lift
// the cap, so the CLI never advises it.
func TestRemoteMFAEnrolmentAtTheCredentialCap(t *testing.T) {
	const refusal = `{"error":"auth: the account holds the most second factors and SSO links it may; remove one before adding another","error_code":"credential_limit_reached"}`
	for _, at := range []string{"begin", "finish"} {
		t.Run(at, func(t *testing.T) {
			c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/auth/login":
					fmt.Fprint(w, `{"restricted":true,"access_token":"restricted"}`)
				case "/api/me/mfa/totp/" + at:
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, refusal)
				case "/api/me/mfa/totp/begin":
					fmt.Fprint(w, `{"id":"enroll","ticket":"pending","uri":"otpauth://totp/test"}`)
				default:
					t.Errorf("unexpected %s", r.URL.Path)
				}
			})
			_, err := c.EnrollTOTP(t.Context(), "u", "p", func(string) (string, error) { return "example", nil })
			if err == nil || !strings.Contains(err.Error(), "remove one before adding another") || strings.Contains(err.Error(), "sign in again") {
				t.Fatalf("the refusal at the cap reads %v", err)
			}
			t.Logf("%s: %v", at, err)
		})
	}
}

// A rate limit (429), another credential change in progress (409
// credential_change_busy) and the other coded 409s (mfa_ambiguous_code,
// mfa_last_code_cannot_continue) are not lifted by signing in again: at the
// enrolment's begin and finish, the recovery regeneration and the sign-in's
// verification, the CLI names the cause (the first two say to retry, the
// others carry the server's message and never read as busy), never to sign
// in again.
func TestRemoteMFARefusalsToRetryNameTheirCause(t *testing.T) {
	// The bodies are the real server's answers, captured byte for byte.
	refusals := []struct {
		name, cause, not, body string
		status                 int
	}{
		{"rate limit", "too many attempts, retry later", "", `{"error":"rate limit exceeded; retry in 12s"}`, http.StatusTooManyRequests},
		{"busy", "in progress, retry once it ends", "", `{"error":"auth: another credential change of this account is in progress: try again in a moment","error_code":"credential_change_busy"}`, http.StatusConflict},
		{"ambiguous code", "Enter a code from the next time step", "in progress", `{"error":"Enter a code from the next time step","error_code":"mfa_ambiguous_code"}`, http.StatusConflict},
		{"last code", "Your last recovery code cannot complete this sign-in; answer with another method", "in progress", `{"error":"Your last recovery code cannot complete this sign-in; answer with another method","error_code":"mfa_last_code_cannot_continue"}`, http.StatusConflict},
	}
	for _, refusal := range refusals {
		for _, at := range []string{"/api/me/mfa/totp/begin", "/api/me/mfa/totp/finish", "/api/me/mfa/recovery", "/api/auth/mfa/verify"} {
			t.Run(refusal.name+at, func(t *testing.T) {
				c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == at:
						if refusal.status == http.StatusTooManyRequests {
							w.Header().Set("Retry-After", "12")
						}
						w.WriteHeader(refusal.status)
						fmt.Fprint(w, refusal.body)
					case r.URL.Path == "/api/auth/login" && at == "/api/auth/mfa/verify":
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, challengeBody)
					case r.URL.Path == "/api/auth/login":
						fmt.Fprint(w, `{"access_token":"session"}`)
					case r.URL.Path == "/api/me/mfa/totp/begin":
						fmt.Fprint(w, `{"id":"enroll","ticket":"pending","uri":"otpauth://totp/test"}`)
					default:
						t.Errorf("unexpected %s", r.URL.Path)
					}
				})
				c.SetMFAResponder(func([]cli.MFAFactor) (int, string, error) { return 0, "example", nil })
				var err error
				if at == "/api/me/mfa/recovery" {
					_, err = c.RegenerateRecoveryCodes(t.Context(), "u", "p")
				} else {
					_, err = c.EnrollTOTP(t.Context(), "u", "p", func(string) (string, error) { return "example", nil })
				}
				if err == nil || !strings.Contains(err.Error(), refusal.cause) || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", refusal.status)) || strings.Contains(err.Error(), "sign in again") || refusal.not != "" && strings.Contains(err.Error(), refusal.not) {
					t.Fatalf("the %s refusal at %s reads %v", refusal.name, at, err)
				}
				t.Logf("%s at %s: %v", refusal.name, at, err)
			})
		}
	}
}

// A password sign-in the MFA policy asks a further proof of, where none of
// the account's methods can be offered (403 mfa_policy_not_met), names the
// refusal and the ways out instead of a bare "login failed".
func TestRemoteLoginRefusedPolicyNotMetNamesTheWayOut(t *testing.T) {
	c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/login" {
			t.Errorf("unexpected %s", r.URL.Path)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"act_id":"715a2346219c1c8f841ff66be03fe20a","error":"auth: MFA policy cannot be met","error_code":"mfa_policy_not_met"}`)
	})
	_, err := c.RegenerateRecoveryCodes(t.Context(), "u", "p")
	if err == nil || !strings.Contains(err.Error(), "login refused: the MFA policy asks this sign-in for a further proof") || !strings.Contains(err.Error(), "ask an administrator") ||
		!strings.Contains(err.Error(), "auth: MFA policy cannot be met") || !strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "login failed") {
		t.Fatalf("the refused sign-in reads %v", err)
	}
}
