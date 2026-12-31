package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// The first pod has already checked the proof and prepared its write.
// Commit a second operation on the other pod before entering the first
// transaction. Never pause while holding the memory coordinator.
type interleavedAct struct {
	credentialtx.Runner
	before func()
}

func (r *interleavedAct) Run(ctx context.Context, fn func(context.Context) error) error {
	if f := r.before; f != nil {
		r.before = nil
		f()
	}
	return r.Runner.Run(ctx, fn)
}

func betweenAdmissionAndWrite(t *testing.T, s *Service, other func()) {
	t.Helper()
	runner := &interleavedAct{Runner: s.records.acts.runner, before: other}
	s.records.acts.runner = runner
	t.Cleanup(func() {
		if runner.before != nil {
			t.Error("operation did not reach transaction boundary")
		}
	})
}

// steadyActBudget is the time the MongoDB pods give an act, its retries
// included. These tests judge what an act decides: no loaded machine gets
// there, so running out of time never reads as a verdict. One that judges the
// deadline sets its own.
const steadyActBudget = time.Minute

type atomicPods func(*testing.T) (*Service, *Service, Identity, identity.User)

func memoryActPods(t *testing.T) (*Service, *Service, Identity, identity.User) {
	a, b, admin, u := adminActServices(t)
	// Give each pod its own transaction runner while sharing all documents.
	acts := *a.records.acts
	a.records.acts = &acts
	resets := NewMemoryPasswordResetStore()
	a.resets, b.resets = resets, resets
	return a, b, admin, u
}

func mongoActPods(t *testing.T) (*Service, *Service, Identity, identity.User) {
	db := mongoDBForTest(t, "atomic")
	ctx := t.Context()
	ring, err := secrets.NewKeyRingSealer(testKeyRing(t, "active"), "active")
	checkRecord(t, err)
	signer := newTestService(t, SignupOpen).signer
	pod := func() *Service {
		users, sessions := identity.NewMongoStore(db), NewMongoSessionStore(db)
		factors, acts := mfa.NewMongoStore(db), NewMongoCredentialActs(db, ring, steadyActBudget, 0)
		resets := NewMongoPasswordResetStore(db)
		for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema, resets.EnsureSchema} {
			checkRecord(t, ensure(ctx))
		}
		rec, e := NewRecords(factors, ring, acts, Backfill{DB: db, Timeout: steadyActBudget}, mfa.Options{})
		checkRecord(t, e)
		s, e := NewService(Config{Store: users, Sessions: sessions, Signer: signer, SignupMode: SignupOpen, Records: rec, RefreshTTL: time.Hour})
		checkRecord(t, e)
		s.resets = resets
		return s
	}
	a, b := pod(), pod()

	adm, err := a.Register(ctx, "admission@example.org", challengeFixturePassword, "Admin", "", "ua", "ip")
	checkRecord(t, err)
	owner, err := a.store.GetUser(ctx, adm.User.ID)
	checkRecord(t, err)
	value := true
	owner.Provenance.SetPlatformRole(value, time.Now())
	owner, err = a.store.PatchUser(ctx, owner.ID, identity.UserPatch{IsSuperAdmin: &value, Provenance: owner.Provenance})
	checkRecord(t, err)
	admin := signInForAct(t, b, owner, challengeFixturePassword)
	member, err := b.Register(ctx, "subject@example.org", challengeFixturePassword, "Subject", "", "ua", "ip")
	checkRecord(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, s := range []*Service{a, b} {
		checkRecord(t, s.ArmRecords(ctx, now, map[string]bool{owner.ID: true}))
	}
	u, err := b.store.GetUser(ctx, member.User.ID)
	checkRecord(t, err)
	return a, b, admin, u
}

func TestMemoryAtomicConformance(t *testing.T) { atomicContract(t, memoryActPods) }
func TestMongoAtomicConformance(t *testing.T)  { atomicContract(t, mongoActPods) }

func signOutEverywhere(t *testing.T, s *Service, id Identity) {
	t.Helper()
	end, err := s.EndSessionsAndWhatTheyMinted(WithIdentity(t.Context(), id), id.UserID, nil)
	if err != nil || !end.Raised {
		t.Fatalf("sign out everywhere: %v", err)
	}
}

func heldEnrollment(t *testing.T, s *Service, u identity.User) (Identity, LoginResult, func() (FactorResult, error)) {
	t.Helper()
	ctx := t.Context()
	session, err := s.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
	checkRecord(t, err)
	id, err := s.signer.Verify(session.AccessToken)
	checkRecord(t, err)
	e, err := s.BeginTOTP(ctx, id, mfa.TransportClassical)
	checkRecord(t, err)
	fresh, err := s.store.GetUser(ctx, u.ID)
	checkRecord(t, err)
	ctx = WithAdmission(WithIdentity(ctx, id), fresh)
	return id, session, func() (FactorResult, error) {
		return s.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, time.Now()), mfa.TransportClassical, "ua", "ip")
	}
}

func factorCount(t *testing.T, s *Service, user string) int {
	t.Helper()
	factors, err := s.records.factors.Credentials(t.Context(), user)
	checkRecord(t, err)
	return len(factors)
}

func atomicContract(t *testing.T, pods atomicPods) {
	admissionContract(t, pods)
	concurrentMintContract(t, pods)
	retiredPresentationContract(t, pods)
	for _, test := range []struct {
		name, action string
		between      bool
	}{
		{"W2000", "everywhere", false}, {"W2001", "mail", false}, {"W2102", "everywhere", true},
		{"W2103", "admin", true}, {"W2301/held", "logout", false}, {"W2301/interleaved", "logout", true},
		{"W1911", "everywhere", true}, {"W2105", "reuse", true}, {"W2009/first", "expiry", true},
		{"W2203/erase", "erase", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, b, admin, u := pods(t)
			ctx := t.Context()
			id, session, finish := heldEnrollment(t, a, u)
			do := func() {
				switch test.action {
				case "everywhere":
					signOutEverywhere(t, b, id)
				case "mail":
					askReset(t, b, u)
					_, err := b.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
					checkRecord(t, err)
				case "admin":
					result, err := b.ResetAccount(ctx, admin, u)
					checkRecord(t, err)
					if !result.User.Provenance.Marked {
						t.Fatal("reset did not mark the member")
					}
				case "logout":
					checkRecord(t, b.Logout(ctx, session.RefreshToken))
				case "reuse":
					_, err := b.Refresh(ctx, session.RefreshToken, "ua", "ip")
					checkRecord(t, err)
					old, err := b.sessionByHash(ctx, HashRefreshToken(session.RefreshToken))
					checkRecord(t, err)
					if err = b.reuseDetected(ctx, old); !errors.Is(err, ErrSessionRevoked) {
						t.Fatal("failed to induce reuse")
					}
				case "erase":
					_, err := b.EraseUser(WithIdentity(ctx, admin), u.ID, EraseOptions{})
					checkRecord(t, err)
				case "expiry":
					a.now = func() time.Time { return id.ExpiresAt }
				}
			}
			if test.between {
				betweenAdmissionAndWrite(t, a, do)
			} else {
				do()
			}
			result, err := finish()
			if err == nil || result.Session != nil || len(result.Codes) > 0 || factorCount(t, b, u.ID) != 0 {
				t.Fatalf("held enrollment released a result or wrote a factor: %v", err)
			}
			if test.action == "everywhere" {
				signInForAct(t, b, u, challengeFixturePassword)
			}
			if test.action == "mail" {
				signInForAct(t, b, u, replacementPassword)
			}
			if test.action == "expiry" && !errors.Is(err, ErrTokenExpired) {
				t.Fatalf("wrong refusal %v", err)
			}
		})
	}

	for _, name := range []string{"W2002/before", "W2002/after", "W2009/reset", "W1904", "W1905", "W2204/disabled"} {
		t.Run(name, func(t *testing.T) {
			a, b, admin, u := pods(t)
			ctx := t.Context()
			_, enrolled := enrollChallengeFixture(t, b, u)
			before := factorCount(t, b, u.ID)
			if before == 0 {
				t.Fatal("not enrolled")
			}
			fresh, err := a.store.GetUser(ctx, u.ID)
			checkRecord(t, err)
			switch name {
			case "W2002/before":
				signOutEverywhere(t, b, admin)
			case "W2002/after":
				betweenAdmissionAndWrite(t, a, func() { signOutEverywhere(t, b, admin) })
			case "W2009/reset":
				betweenAdmissionAndWrite(t, a, func() { a.now = func() time.Time { return admin.ExpiresAt } })
			case "W1905":
				a.offline = true
			case "W2204/disabled":
				disabled := identity.UserStatusDisabled
				fresh, _, err = a.ChangeAccount(ctx, admin, fresh, identity.UserPatch{Status: &disabled})
				checkRecord(t, err)
			}
			var result ResetResult
			if a.offline {
				result, err = a.OfflineReset(ctx, u.Email)
			} else {
				result, err = a.ResetAccount(WithTarget(ctx, fresh), admin, fresh)
			}
			if name == "W1904" || name == "W1905" || name == "W2204/disabled" {
				checkRecord(t, err)
				actual, e := b.store.GetUser(ctx, u.ID)
				checkRecord(t, e)
				if result.Temporary == "" || !actual.Provenance.Marked || factorCount(t, b, u.ID) != 0 || actual.TokenFloor <= fresh.TokenFloor {
					t.Fatal("reset was not atomic")
				}
				if name == "W2204/disabled" && actual.Status != identity.UserStatusDisabled {
					t.Fatal("reset lifted quarantine")
				}
				old, e := b.signer.Verify(enrolled.Session.AccessToken)
				checkRecord(t, e)
				if _, e = b.CheckStanding(ctx, old); e == nil {
					t.Fatal("pre-reset lineage still live")
				}
				return
			}
			if err == nil || result.Temporary != "" || factorCount(t, b, u.ID) != before {
				t.Fatal("operator reset outlived authority")
			}
		})
	}

	for _, name := range []string{"W2006", "W2007", "W2009/remove", "W2009/second"} {
		t.Run(name, func(t *testing.T) {
			a, b, _, u := pods(t)
			ctx := t.Context()
			e, result := enrollChallengeFixture(t, b, u)
			id, err := a.signer.Verify(result.Session.AccessToken)
			checkRecord(t, err)
			before := factorCount(t, b, u.ID)
			remove := name == "W2007" || name == "W2009/remove"
			var next mfa.Enrollment
			if !remove {
				next, err = a.BeginTOTP(ctx, id, mfa.TransportClassical)
				checkRecord(t, err)
			}
			betweenAdmissionAndWrite(t, a, func() {
				if name == "W2006" || name == "W2007" {
					signOutEverywhere(t, b, id)
				} else {
					a.now = func() time.Time { return id.ExpiresAt }
				}
			})
			if remove {
				result, err = a.RemoveFactor(ctx, id, e.ID, "ua", "ip")
			} else {
				result, err = a.FinishTOTP(ctx, id, next.ID, next.Ticket, authenticatorCode(t, next.URI, time.Now()), mfa.TransportClassical, "ua", "ip")
			}
			if err == nil || result.Session != nil || factorCount(t, b, u.ID) != before {
				t.Fatal("factor changed despite expiry or revocation")
			}
		})
	}
	t.Run("W1907/first", func(t *testing.T) {
		a, b, _, u := pods(t)
		old := signInForAct(t, b, u, challengeFixturePassword)
		id, _, finish := heldEnrollment(t, a, u)
		result, err := finish()
		checkRecord(t, err)
		expectEnded(t, b, old)
		expectEnded(t, b, id)
		if result.Session == nil || factorCount(t, b, u.ID) == 0 {
			t.Fatal("first enrollment incomplete")
		}
		current, e := b.signer.Verify(result.Session.AccessToken)
		checkRecord(t, e)
		_, e = b.CheckStanding(t.Context(), current)
		checkRecord(t, e)
		fresh, e := b.store.GetUser(t.Context(), u.ID)
		checkRecord(t, e)
		if fresh.TokenFloor <= u.TokenFloor {
			t.Fatal("old token floor retained")
		}
	})
}
