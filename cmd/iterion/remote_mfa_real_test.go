package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server"
)

func testAuthenticator(t *testing.T, uri string, at time.Time) string {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal("invalid provisioning URL")
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil {
		t.Fatal("invalid provisioning encoding")
	}
	defer clear(seed)
	h := hmac.New(sha512.New, seed)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(at.Unix()/30)))
	d := h.Sum(nil)
	code := binary.BigEndian.Uint32(d[d[len(d)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1000000)
}

// Wire the real server, auth gates, PAT writer and CLI client together. The
// terminal is the only substitute: answers never appear on argv or in logs.
func remoteMFAService(t *testing.T) (*auth.Service, *server.Server, time.Time, identity.Store, mfa.Store) {
	t.Helper()
	svc, s, now, users, store, _ := remoteMFAWithSessions(t)
	return svc, s, now, users, store
}

func remoteMFAWithSessions(t *testing.T) (*auth.Service, *server.Server, time.Time, identity.Store, mfa.Store, *auth.MemorySessionStore) {
	t.Helper()
	var k, j [32]byte
	rand.Read(k[:])
	rand.Read(j[:])
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"r": k[:]}, "r")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(j[:]), time.Minute*15)
	if err != nil {
		t.Fatal(err)
	}
	users, sessions, pats := identity.NewMemoryStore(), auth.NewMemorySessionStore(), pat.NewMemoryStore()
	now := time.Now().UTC().Truncate(time.Millisecond)
	store := mfa.NewMemoryStore()
	records, err := auth.NewRecords(store, ring, auth.NewMemoryCredentialActs(nil, ring, 0, 0), auth.Backfill{Sessions: sessions}, mfa.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Records: records, Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetPATReader(nil, pats)
	s := server.New(server.Config{WorkDir: t.TempDir(), Bind: "127.0.0.1", SkipProjectRegistration: true, AuthService: svc, AuthSigner: signer, PATs: pats}, iterlog.New(iterlog.LevelError, nil))
	return svc, s, now, users, store, sessions
}

func TestRemoteMFAEndToEnd(t *testing.T) {
	ctx := t.Context()
	svc, s, now, users, store := remoteMFAService(t)
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(hs.Close)
	client := cli.NewRemoteClientFor(cli.RemoteConfig{BaseURL: hs.URL})
	if status, _, _ := client.API(ctx, http.MethodGet, "/api/me/mfa", nil); status != http.StatusUnauthorized {
		t.Fatal("anonymous client could reach account MFA")
	}
	const email, password = "mfa-cli@example.test", "synthetic fixture only"
	if _, err := svc.Register(ctx, email, password, "Fixture", "", "test", "ip"); err != nil {
		t.Fatal(err)
	}
	if err := svc.ArmRecords(ctx, now, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	codes, err := client.EnrollTOTP(ctx, email, password, func(uri string) (string, error) { return testAuthenticator(t, uri, now), nil })
	if err != nil || len(codes) != 10 {
		t.Fatalf("enrollment: %v", err)
	}
	if _, _, err := client.LoginWithPassword(ctx, email, password, "test", ""); !errors.Is(err, cli.ErrMFARequired) {
		t.Fatal("non-interactive login did not refuse MFA")
	}
	respond := func(factors []cli.MFAFactor) (int, string, error) {
		for n, f := range factors {
			if f.Kind == "recovery" && len(codes) > 0 {
				code := codes[0]
				codes = codes[1:]
				return n, code, nil
			}
		}
		return 0, "", errors.New("missing recovery choice")
	}
	client.SetMFAResponder(respond)
	bearer, _, err := client.LoginWithPassword(ctx, email, password, "test", "")
	if err != nil || bearer == "" {
		t.Fatalf("login: %v", err)
	}
	client = cli.NewRemoteClientFor(cli.RemoteConfig{BaseURL: hs.URL, Token: bearer})
	client.SetMFAResponder(respond)
	if err := client.ChangePassword(ctx, password, "other synthetic fixture"); err != nil {
		t.Fatalf("change: %v", err)
	}
	if len(codes) != 8 {
		t.Fatal("password change skipped reauthentication")
	}
	// A second enrollment adds only an authenticator. It returns neither
	// the first batch of codes nor a new session, yet is a fresh success.
	extra, err := client.EnrollTOTP(ctx, email, "other synthetic fixture", func(uri string) (string, error) { return testAuthenticator(t, uri, now), nil })
	if err != nil || len(extra) != 0 {
		t.Fatalf("second enrollment failed or replaced codes: %v", err)
	}
	u, err := users.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := store.Factors(ctx, u.ID)
	if err != nil || len(enrolled) != 2 {
		t.Fatal("expected a second authenticator")
	}
}

func TestRemoteStepUpEndToEnd(t *testing.T) {
	ctx := t.Context()
	svc, srv, now, _, _, sessions := remoteMFAWithSessions(t)
	const email, password = "client@example.test", "synthetic fixture only"
	owner, err := svc.Register(ctx, email, password, "Fixture", "", "test", "ip")
	if err != nil || svc.ArmRecords(ctx, now, map[string]bool{}) != nil {
		t.Fatal("account fixture")
	}
	var calls, verifications atomic.Int32
	var confirmed atomic.Bool
	var original atomic.Value
	handler := srv.Handler()
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me/mfa/totp/begin":
			id := r.Header.Get("Idempotency-Key")
			if calls.Add(1) == 1 {
				original.Store(id)
				rows, err := sessions.ProofRecords(r.Context(), owner.User.ID)
				if err != nil || len(rows) == 0 {
					t.Error("no session records")
					return
				}
				for _, row := range rows {
					if row.Assurance == nil {
						continue
					}
					aged := row.Assurance.Clone()
					for n := range aged.Proofs {
						aged.Proofs[n].At = aged.Proofs[n].At.Add(-time.Hour)
					}
					if sessions.AnnotateProof(r.Context(), row, aged, row.ProofStamp) != nil {
						t.Error("proof history")
						return
					}
				}
			} else if !confirmed.Load() || id == "" || original.Load() != id {
				t.Error("unconfirmed or unrelated repetition")
			}
		case "/api/me/mfa/step-up/verify":
			verifications.Add(1)
			if original.Load() == r.Header.Get("Idempotency-Key") {
				t.Error("proof reused action id")
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	client := cli.NewRemoteClientFor(cli.RemoteConfig{BaseURL: hs.URL})
	if status, _, _ := client.API(ctx, http.MethodGet, "/api/me/mfa", nil); status != http.StatusUnauthorized {
		t.Fatal("anonymous client could reach account MFA")
	}
	client.SetMFAResponder(func(f []cli.MFAFactor) (int, string, error) {
		if len(f) != 1 || f[0].Kind != "password" {
			t.Fatal("missing primary method")
		}
		return 0, password, nil
	})
	client.SetStepUpConfirmation(func() error {
		if calls.Load() != 1 || verifications.Load() != 1 {
			t.Fatal("wrong confirmation order")
		}
		confirmed.Store(true)
		return nil
	})
	codes, err := client.EnrollTOTP(ctx, email, password, func(uri string) (string, error) { return testAuthenticator(t, uri, now), nil })
	if err != nil || len(codes) != 10 || !confirmed.Load() || calls.Load() != 2 || verifications.Load() != 1 {
		t.Fatalf("enrollment failed, requests=%d verifications=%d confirmed=%v", calls.Load(), verifications.Load(), confirmed.Load())
	}
}
