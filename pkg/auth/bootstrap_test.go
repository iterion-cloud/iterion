package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func bootService(t *testing.T, declared string, armed bool) *Service {
	t.Helper()
	ring, err := secrets.NewKeyRingSealer(testKeyRing(t, "k1"), "k1")
	if err != nil {
		t.Fatal(err)
	}
	s := newTestService(t, SignupOpen)
	s.bootstrapAdminEmail = "admin@example.org"
	s.bootstrapAdminPassword = declared
	s.passwords = newArmedHasher(t, PasswordHasherOptions{Sealer: ring})
	s.now = func() time.Time { return time.Unix(1770000000, 0).UTC() }
	s.records, err = NewRecords(mfa.NewMemoryStore(), ring, NewMemoryCredentialActs(nil, ring, 0, 0), Backfill{
		Sessions: s.sessions.(*MemorySessionStore), Now: s.now, Evidence: &MemoryEvidence{},
	}, mfa.Options{Now: s.now})
	if err != nil {
		t.Fatal(err)
	}
	if armed {
		armBoot(t, s)
	}
	return s
}

func armBoot(t *testing.T, s *Service) {
	t.Helper()
	if err := s.ArmRecords(t.Context(), s.now().Add(-time.Hour), map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	if !s.records.Armed() {
		t.Fatal("mark committed without arming")
	}
}

func boot(t *testing.T, s *Service) BootstrapResult {
	t.Helper()
	r, err := s.ReconcileBootstrap(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func bootUser(t *testing.T, s *Service) identity.User {
	t.Helper()
	user, err := s.store.GetUserByEmail(t.Context(), s.bootstrapAdminEmail)
	if err != nil {
		t.Fatal(err)
	}
	return user
}

func installBootPassword(t *testing.T, s *Service, pw string, mail bool) {
	t.Helper()
	u := bootUser(t, s)
	hash, err := s.passwords.Hash(t.Context(), u.ID, pw)
	if err != nil {
		t.Fatal(err)
	}
	p := u.Provenance.Clone()
	c := bootstrapPassword(p.Password.Version+1, false)
	if mail {
		c.Anchors = mfa.Anchors{mfa.Mail}
	}
	p.SetPassword(hash, c, s.now())
	if _, err = s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{PasswordHash: &hash, Provenance: p}); err != nil {
		t.Fatal(err)
	}
}

// Produce a confirmation entirely in memory for the fresh synthetic
// enrollment. Never display the URI, code, seed or recovery batch.
func confirmBootEnrollment(t *testing.T, uri string, now time.Time) string {
	t.Helper()
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal("bad provisioning URI")
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(parsed.Query().Get("secret"))
	if err != nil {
		t.Fatal("bad enrollment encoding")
	}
	defer clear(seed)
	var step [8]byte
	binary.BigEndian.PutUint64(step[:], uint64(now.Unix()/30))
	mac := hmac.New(sha512.New, seed)
	mac.Write(step[:])
	digest := mac.Sum(nil)
	offset := digest[len(digest)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(digest[offset:])&0x7fffffff)%1000000)
}

func enrollBoot(t *testing.T, s *Service) {
	t.Helper()
	ctx := t.Context()
	u, a, err := s.facts(ctx, bootUser(t, s))
	if err != nil {
		t.Fatal(err)
	}
	primary := u.Provenance.Password.Proof(s.now())
	req := mfa.Request{AccountID: u.ID, Account: a, Root: "session", Use: mfa.Open, Scope: mfa.AccountScope(),
		Verified: []mfa.Proof{primary}, Now: s.now(), RecordsArmed: true}
	opened := mfa.Evaluate(req)
	req.Carried = opened.Verdict.Assurance()
	req.Use = mfa.Enroll
	req.Verified = nil
	v := mfa.Evaluate(req).Verdict
	if !v.Authority().Met {
		t.Fatal("enrollment was not authorized")
	}
	b := mfa.Binding{UserID: u.ID, Root: req.Root, Use: req.Use, Scope: req.Scope, Primary: primary, Category: mfa.AccountSecurity}
	var e mfa.Enrollment
	err = s.records.acts.runner.Run(ctx, func(tx context.Context) error {
		var err error
		e, err = s.records.factors.BeginEnroll(tx, b, mfa.TransportPQ, v)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := s.records.factors.PrepareEnroll(ctx, e.Ticket, confirmBootEnrollment(t, e.URI, s.now()), mfa.Anchors{}, mfa.TransportPQ, true)
	if err != nil {
		t.Fatal(err)
	}
	err = s.records.acts.runner.Run(ctx, func(tx context.Context) error {
		if err := prepared.Commit(tx, b, v); err != nil {
			return err
		}
		p := u.Provenance.Clone()
		p.Marked = false
		p.Password.Designated = false
		_, err = s.store.PatchUser(tx, u.ID, identity.UserPatch{Provenance: p, IfProvenance: &u.Provenance})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func checkBootFactors(t *testing.T, s *Service, want int) {
	t.Helper()
	facts, err := s.records.factors.Credentials(t.Context(), bootUser(t, s).ID)
	if err != nil || len(facts) != want {
		t.Fatalf("held credential count = %d, want %d, error %v", len(facts), want, err)
	}
	for _, c := range facts {
		if c.Unusable {
			t.Fatal("credential no longer usable")
		}
	}
}

func bootstrapWitnesses(t *testing.T) {
	t.Run("W28/Admin", func(t *testing.T) {
		s := bootService(t, "first", true)
		boot(t, s)
		u := bootUser(t, s)
		if u.PasswordHash == u.Provenance.BootstrapVerifier {
			t.Fatal("verifier reused login hash")
		}
		enrollBoot(t, s)
		installBootPassword(t, s, "drift", true)
		result := boot(t, s)
		if result.Rotated || !result.Installed {
			t.Fatal("drift misclassified")
		}
		checkBootFactors(t, s, 2)
		before := bootUser(t, s)
		if len(before.Provenance.Password.Anchors) != 0 {
			t.Fatal("mail remained")
		}
		result = boot(t, s)
		if result.Installed || !reflect.DeepEqual(before, bootUser(t, s)) {
			t.Fatal("aligned boot changed credentials")
		}
	})
	t.Run("W283/Admin", func(t *testing.T) {
		s := bootService(t, "first", false)
		boot(t, s)
		installBootPassword(t, s, "drift", false)
		boot(t, s)
		if bootUser(t, s).Provenance.Marked {
			t.Fatal("marked before records claim")
		}
	})
	t.Run("W284/Admin", func(t *testing.T) {
		s := bootService(t, "", false)
		if r := boot(t, s); !r.Created || !r.Temporary {
			t.Fatal("missing initial issuance event")
		}
		before := bootUser(t, s)
		if boot(t, s).Temporary || bootUser(t, s).PasswordHash != before.PasswordHash {
			t.Fatal("reissue without committed absence")
		}
		s.NoRecordsClaim()
		if !boot(t, s).Temporary || bootUser(t, s).PasswordHash == before.PasswordHash {
			t.Fatal("missing reissue")
		}
		armBoot(t, s)
		current := bootUser(t, s)
		if boot(t, s).Temporary || !current.Provenance.Marked || !current.Provenance.Password.Designated || bootUser(t, s).PasswordHash != current.PasswordHash {
			t.Fatal("armed temporary password replaced")
		}
	})
	for _, test := range []struct {
		id    string
		armed bool
	}{{"W280", true}, {"W286", false}} {
		t.Run(test.id+"/Admin", func(t *testing.T) {
			s := bootService(t, "first", test.armed)
			boot(t, s)
			if !test.armed {
				armBoot(t, s)
			}
			row, a, err := s.facts(t.Context(), bootUser(t, s))
			if err != nil {
				t.Fatal(err)
			}
			if !row.Provenance.Password.Designated || !a.MailedPassword("password", 2).Anchors.Contains(mfa.Mail) {
				t.Fatal("declaration not protected")
			}
			installBootPassword(t, s, "drift", true)
			if !boot(t, s).Installed {
				t.Fatal("missing replacement")
			}
			enrollBoot(t, s)
		})
	}
	t.Run("W288/Admin", func(t *testing.T) {
		s := bootService(t, "first", true)
		boot(t, s)
		s.bootstrapAdminPassword = "next"
		if !boot(t, s).Rotated {
			t.Fatal("rotation not recognized")
		}
		s.bootstrapAdminPassword = "first"
		for i := range 2 {
			if i > 0 {
				enrollBoot(t, s)
			}
			before := bootUser(t, s)
			_, err := s.ReconcileBootstrap(t.Context())
			if !errors.Is(err, ErrBootstrapReplaced) || !reflect.DeepEqual(before, bootUser(t, s)) {
				t.Fatal("rollback accepted")
			}
			checkBootFactors(t, s, i*2)
		}
	})
	t.Run("W289/Admin", func(t *testing.T) {
		s := bootService(t, "first", true)
		boot(t, s)
		enrollBoot(t, s)
		disabled, no := identity.UserStatusDisabled, false
		for _, patch := range []identity.UserPatch{{Status: &disabled}, {IsSuperAdmin: &no}} {
			u := bootUser(t, s)
			if _, err := s.store.PatchUser(t.Context(), u.ID, patch); err != nil {
				t.Fatal(err)
			}
			if boot(t, s).Rotated {
				t.Fatal("privilege restoration rotated a confirmed declaration")
			}
			u = bootUser(t, s)
			if !u.IsSuperAdmin || u.Status != identity.UserStatusActive {
				t.Fatal("privilege not restored")
			}
			checkBootFactors(t, s, 2)
		}
	})
	t.Run("W294/Admin", func(t *testing.T) {
		s := bootService(t, "first", true)
		boot(t, s)
		enrollBoot(t, s)
		installBootPassword(t, s, "next", false)
		s.bootstrapAdminPassword = "next"
		if !boot(t, s).Rotated {
			t.Fatal("aligned rotation treated as restart")
		}
		checkBootFactors(t, s, 0)
		enrollBoot(t, s)
		installBootPassword(t, s, "next", true)
		if r := boot(t, s); r.Rotated || !r.Installed {
			t.Fatal("mailed password treated as aligned")
		}
		checkBootFactors(t, s, 2)
	})
	t.Run("W295/Admin", func(t *testing.T) {
		s := bootService(t, "first", false)
		boot(t, s)
		installBootPassword(t, s, "drift", false)
		h := s.records.acts.history
		s.records.acts.history = &testHistory{actHistory: h, failRead: true}
		if err := s.ArmRecords(t.Context(), s.now(), map[string]bool{}); err == nil || s.records.Armed() {
			t.Fatal("armed before successful marking")
		}
		s.records.acts.history = h
		armBoot(t, s)
		p := bootUser(t, s).Provenance
		if !p.Marked || p.Password.Designated {
			t.Fatal("designated a different password")
		}
	})
	t.Run("W403/Admin", func(t *testing.T) {
		s := bootService(t, "first", true)
		boot(t, s)
		s.bootstrapAdminPassword = "next"
		boot(t, s)
		enrollBoot(t, s)
		installBootPassword(t, s, "first", false)
		s.bootstrapAdminPassword = "first"
		if _, err := s.ReconcileBootstrap(t.Context()); !errors.Is(err, ErrBootstrapReplaced) {
			t.Fatal("aligned rollback accepted")
		}
		checkBootFactors(t, s, 2)
	})
	t.Run("W405/Admin", func(t *testing.T) {
		s := bootService(t, "first", true)
		boot(t, s)
		u := bootUser(t, s)
		mark := "legacy-grant"
		if _, err := s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{GrantRevocationPending: &mark}); err != nil {
			t.Fatal(err)
		}
		boot(t, s)
		current := bootUser(t, s)
		if current.GrantRevocationPending != "" || current.TokenRevocationFloor != u.TokenRevocationFloor+1 || current.TokenFloor != u.TokenFloor {
			t.Fatal("pending revocation incomplete")
		}
		installBootPassword(t, s, "other", true)
		boot(t, s)
		if bootUser(t, s).TokenRevocationFloor != current.TokenRevocationFloor+1 {
			t.Fatal("install did not revoke prior tokens")
		}
	})
	t.Run("W1003/Admin", func(t *testing.T) {
		s := bootService(t, "", false)
		boot(t, s)
		u := bootUser(t, s)
		hash, err := s.passwords.Hash(t.Context(), u.ID, "other")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{PasswordHash: &hash}); err != nil {
			t.Fatal(err)
		}
		armBoot(t, s)
		p := bootUser(t, s).Provenance
		if !p.Marked || p.Password.Designated || !p.Password.Anchors.Contains(mfa.Mail) {
			t.Fatal("mismatched hash designated")
		}
	})
	t.Run("W1901/Admin", func(t *testing.T) {
		s := bootService(t, "first", false)
		boot(t, s)
		s.bootstrapAdminPassword = "next"
		boot(t, s)
		installBootPassword(t, s, "first", false)
		s.bootstrapAdminPassword = "first"
		armBoot(t, s)
		if bootUser(t, s).Provenance.Password.Designated {
			t.Fatal("replaced declaration designated during arming")
		}
	})
	t.Run("W2100/Admin", func(t *testing.T) {
		s := bootService(t, "first", false)
		boot(t, s)
		installBootPassword(t, s, "other", false)
		armBoot(t, s)
		if bootUser(t, s).Provenance.Password.Designated {
			t.Fatal("drift designated")
		}
		installBootPassword(t, s, "first", false)
		s.bootstrapAdminPassword = ""
		boot(t, s)
		if bootUser(t, s).Provenance.Password.Designated {
			t.Fatal("empty designation not preserved")
		}
		s.bootstrapAdminPassword = "first"
		boot(t, s)
		enrollBoot(t, s)
	})
}
