package auth

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
)

const googleIssuer = "https://accounts.google.com"

// TestVoidKeepsProtection: a void of a provider's flag, by a boot, a
// discovery or an older binary's edit, keeps the protection of every
// account it took a flagged link from, and of no other (ADR-191 §2 Rule 3,
// §6).
func TestVoidKeepsProtection(t *testing.T)      { voidKeepsProtection(t, memoryActPods) }
func TestMongoVoidKeepsProtection(t *testing.T) { voidKeepsProtection(t, mongoActPods) }

func voidKeepsProtection(t *testing.T, pods atomicPods) {
	t.Run("W92/BootClientRotated", func(t *testing.T) {
		w, _, _ := flaggedMember(t, pods)
		w.voided(w.rotate("sso", "rotated", w.b))
		w.keepsMail("after a boot under another client")
	})
	t.Run("W207/FailedVoidWrite", func(t *testing.T) {
		w, _, _ := flaggedMember(t, pods)
		w.move("sso", observeIssuer, "rotated")
		w.bootVoidFails("sso", w.a)
		w.keepsMail("after a boot whose void write failed")
	})
	t.Run("W207/Rename", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		p := w.orgProvider("p", observeIssuer)
		w.link(p)
		w.flag(p)
		w.oldBinaryEdits(p, func(r *orgsso.OrgSSOProvider) { r.DisplayName = "Renamed" })
		if _, a := w.facts(w.a); len(a.FlaggedSources()) != 1 {
			t.Fatal("a rename ended the provider's flag")
		}
		w.protected(true, "after an older binary's rename")
		w.resetPath(false, "after an older binary's rename")
		w.oldBinaryRepoints(p, "https://moved.example")
		w.keepsMail("after an older binary's edit of the issuer")
	})
	t.Run("W235/DecisionTwoSetAnyway", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		p := w.orgProvider("p", googleIssuer)
		w.link(p)
		if rec := w.flag(p); !rec.Enabled {
			t.Fatal("the flag was not set anyway")
		}
		w.protected(false, "with a flag set anyway at Google's issuer")
		w.oldBinaryRepoints(p, "https://moved.example")
		w.protected(false, "once that provider moved")
		w.commits(w.b, challengeFixturePassword)
		if rec, p := w.record(p), w.stored(); rec.Voids != 0 || p.Sticky || p.FlagKept != nil {
			t.Fatalf("a flag that never stood was voided %d times, sticky %v, obligation %+v", rec.Voids, p.Sticky, p.FlagKept)
		}
	})
	t.Run("W259/BootThenDiscovery", func(t *testing.T) {
		for name, void := range map[string]func(w *flaggedWorld) TrustObservation{
			"Boot":      func(w *flaggedWorld) TrustObservation { return w.rotate("sso", "rotated", w.b) },
			"Discovery": func(w *flaggedWorld) TrustObservation { return w.discover("sso", "https://keys.example/moved", w.b) },
		} {
			t.Run(name, func(t *testing.T) {
				w, _, _ := flaggedMember(t, pods)
				w.voided(void(w))
				w.protected(true, "after the void")
				w.refusesEnrolment(challengeFixturePassword, "after the void")
				w.flag("sso")
				w.protected(true, "once the provider is flagged again")
				w.resetPath(false, "once the provider is flagged again")
			})
		}
		w, _, _ := flaggedMember(t, pods)
		w.voided(w.rotate("sso", "rotated", w.b))
		if got := w.discover("sso", "https://keys.example/moved", w.a); got.Outcome.Kind == mfa.OutcomeVoid {
			t.Fatalf("a discovery voided a flag already voided: %+v", got.Outcome)
		}
		w.protected(true, "after both")
		w.refusesEnrolment(challengeFixturePassword, "after both")
	})

	// clocks checks a void's order against a link's, whatever their dates.
	t.Run("LinkBeforeVoid", func(t *testing.T) {
		for name, store := range map[string]time.Duration{"PodAheadOfDatabase": -5 * time.Minute, "EqualMillisecond": 0} {
			t.Run(name, func(t *testing.T) {
				w := newFlaggedWorld(t, pods)
				w.arm()
				w.storeClock(func() time.Time { return w.now.Add(store) })
				w.flag("sso")
				w.link("sso")
				w.protected(true, "before the void")
				w.voided(w.rotate("sso", "rotated", w.b))
				entry, rec := w.stored().Links[0], w.record("sso")
				if !rec.LastVoided.Equal(entry.WrittenAt.Add(store)) || rec.VoidSeq <= entry.TrustFrom {
					t.Fatalf("premise: void at %v (sequence %d), link at %v (from %d)", rec.LastVoided, rec.VoidSeq, entry.WrittenAt, entry.TrustFrom)
				}
				w.protected(true, "after the void of a flag the link stood under")
				w.refusesEnrolment(challengeFixturePassword, "after the void")
			})
		}
	})
	t.Run("LinkAfterVoid", func(t *testing.T) {
		untaken := func(w *flaggedWorld) {
			w.Helper()
			w.protected(false, "with a link born after the void")
			w.resetPath(false, "with a link born after the void")
			if p := w.stored(); p.Sticky || p.FlagKept != nil {
				w.Fatalf("the void took a link born after it: sticky %v, obligation %+v", p.Sticky, p.FlagKept)
			}
		}
		for name, store := range map[string]time.Duration{"EqualMillisecond": 0, "DatabaseAheadOfPod": 5 * time.Minute} {
			voided := func(t *testing.T) *flaggedWorld {
				t.Helper()
				w := newFlaggedWorld(t, pods)
				w.arm()
				w.storeClock(func() time.Time { return w.now.Add(store) })
				w.flag("sso")
				w.voided(w.rotate("sso", "rotated", w.b))
				if at := w.record("sso").LastVoided; !at.Equal(w.now.Add(store)) {
					t.Fatalf("premise: void at %v, pods at %v", at, *w.now)
				}
				return w
			}
			t.Run(name+"/FirstSignInCreates", func(t *testing.T) {
				w := voided(t)
				ext := oidc.ExternalUser{Provider: "sso", Subject: "newcomer", Email: "newcomer@example.org"}
				if _, err := w.a.LoginWithExternal(t.Context(), ext, "ua", "ip"); err != nil {
					t.Fatalf("the first sign-in: %v", err)
				}
				u, err := w.a.store.GetUserByEmail(t.Context(), ext.Email)
				checkRecord(t, err)
				w.u = u
				untaken(w)
			})
			t.Run(name+"/SessionLink", func(t *testing.T) {
				w := voided(t)
				w.link("sso")
				untaken(w)
				w.commits(w.b, challengeFixturePassword)
				untaken(w)
				if err := w.enrol(w.a, challengeFixturePassword); err != nil {
					t.Fatalf("the member's first enrolment: %v", err)
				}
			})
		}
		t.Run("MaterializedInLinkTx", func(t *testing.T) {
			w := newFlaggedWorld(t, pods)
			w.arm()
			w.flag("sso")
			w.move("sso", observeIssuer, "rotated")
			w.link("sso")
			rec, entry := w.record("sso"), w.stored().Links[0]
			if rec.Voids != 1 || rec.VoidSeq != entry.TrustFrom {
				t.Fatalf("the link was born at %d, the void at %d (%d voids): want the void committed with the link, before it", entry.TrustFrom, rec.VoidSeq, rec.Voids)
			}
			if n := len(w.audit.rows); n != 1 || !w.audit.rows[0].ByWriter || !w.audit.inTx[0] {
				t.Fatalf("audit %+v, want the writer's void alone, in its transaction", w.audit.rows)
			}
			untaken(w)
		})
	})
	t.Run("SecondVoidOnly", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.flag("sso")
		w.voided(w.rotate("sso", "rotated", w.b))
		w.link("sso")
		first := w.record("sso").VoidSeq
		w.flag("sso")
		w.off("sso")
		if rec := w.record("sso"); rec.VoidSeq != first {
			t.Fatalf("a flag act moved the last void from %d to %d", first, rec.VoidSeq)
		}
		w.protected(false, "with one void before the link, and the flag back off")
		w.flag("sso")
		w.voided(w.rotate("sso", "rotated-again", w.a))
		w.protected(true, "after the void of a flag the link stood under")
		w.refusesEnrolment(challengeFixturePassword, "after the second void")
	})
	t.Run("VoidAfterProtectionEnded", func(t *testing.T) {
		for name, step := range map[string]time.Duration{"StoreClock": 0, "StoreClockStepsBack": -time.Hour} {
			t.Run(name, func(t *testing.T) {
				w, _, _ := flaggedMember(t, pods)
				w.voided(w.rotate("sso", "rotated", w.b))
				w.commits(w.a, challengeFixturePassword)
				w.protected(false, "once a step-up ended the kept protection")
				ended, before := w.stored().ProtectionEndedSeq, w.record("sso").LastVoided
				if ended == 0 {
					t.Fatal("the step-up left no end cursor")
				}
				if step != 0 {
					w.storeClock(func() time.Time { return time.Now().Add(step) })
				}
				w.flag("sso")
				w.voided(w.rotate("sso", "rotated-again", w.a))
				rec := w.record("sso")
				if step != 0 && !rec.LastVoided.Before(before) || rec.VoidSeq <= ended {
					t.Fatalf("premise: void at %v (sequence %d), after one at %v and an end at %d", rec.LastVoided, rec.VoidSeq, before, ended)
				}
				w.protected(true, "after a void later than the end")
				w.refusesEnrolment(challengeFixturePassword, "after a void later than the end")
			})
		}
	})
	t.Run("NeverOnRecordMismatch", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.link("sso")
		w.move("sso", observeIssuer, "rotated")
		w.protected(false, "with a record that was never on")
		w.commits(w.a, challengeFixturePassword)
		w.boot("sso", w.b)
		w.protected(false, "after the boot of a provider that was never on")
		if rec, p := w.record("sso"), w.stored(); rec.Voids != 0 || p.Sticky || p.FlagKept != nil || p.TrustSeen != nil {
			t.Fatalf("a record never on left %d voids, sticky %v, obligation %+v, marks %+v", rec.Voids, p.Sticky, p.FlagKept, p.TrustSeen)
		}
	})
	t.Run("ReadOnlyNoWrite", func(t *testing.T) {
		w, _, _ := flaggedMember(t, pods)
		w.move("sso", observeIssuer, "rotated")
		unwritten(w, "a read outside any transaction", func() { w.protected(true, "with a void pending") })
	})
	t.Run("PolicySnapshotNoWrite", func(t *testing.T) {
		w, _, _ := flaggedMember(t, pods)
		w.move("sso", observeIssuer, "rotated")
		unwritten(w, "a policy snapshot", func() {
			checkRecord(t, w.a.policyRead(t.Context(), func(tx context.Context) error {
				_, a, err := w.a.facts(tx, w.u)
				if err == nil && (!a.Protected() || !a.ResetPath()) {
					err = errors.New("the snapshot did not read the pending void")
				}
				return err
			}))
		})
	})
}

// unwritten checks that read writes neither the member's account nor sso's
// trust record.
func unwritten(w *flaggedWorld, what string, read func()) {
	w.Helper()
	before, err := w.a.store.GetUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	rec := w.record("sso")
	read()
	after, err := w.a.store.GetUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	if !reflect.DeepEqual(before, after) {
		w.Fatalf("%s wrote the account: %+v, then %+v", what, before.Provenance, after.Provenance)
	}
	if now := w.record("sso"); !reflect.DeepEqual(rec, now) {
		w.Fatalf("%s wrote the trust record: %+v, then %+v", what, rec, now)
	}
}

// onlyRecoveryCodes enrols the member in session id, then removes its TOTP:
// its recovery codes are the only second factor left.
func onlyRecoveryCodes(w *flaggedWorld, id Identity) []string {
	w.Helper()
	ctx := w.Context()
	*w.now = w.now.Add(time.Minute)
	w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
	offer, err := w.a.BeginTOTP(ctx, id, mfa.TransportPQ)
	checkRecord(w.T, err)
	res, err := w.a.FinishTOTP(ctx, id, offer.ID, offer.Ticket, authenticatorCode(w.T, offer.URI, *w.now), mfa.TransportPQ, "ua", "ip")
	checkRecord(w.T, err)
	owner, err := w.a.signer.Verify(res.Session.AccessToken)
	checkRecord(w.T, err)
	w.removes(w.provenByTOTP(owner, offer.URI), mfa.KindTOTP)
	return res.Codes
}

// recovers signs the member in on the password and one recovery code.
func (w *flaggedWorld) recovers(s *Service, code string) Identity {
	w.Helper()
	res, err := s.Login(w.Context(), w.u.Email, challengeFixturePassword, "ua", "ip")
	p := mustChallengeOnly(w.T, res, err, mfa.KindRecovery)
	res, err = s.VerifySecondFactor(w.Context(), p.Ticket, mfa.KindRecovery, "", code, "ua", "ip")
	if err != nil {
		w.Fatalf("a sign-in on a recovery code: %v", err)
	}
	id, err := s.signer.Verify(res.AccessToken)
	checkRecord(w.T, err)
	return id
}
